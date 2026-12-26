package relay

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"bytes"

	"fcns/internal/delta"
	"fcns/internal/mc"
	"fcns/internal/transport"
	"fcns/internal/wire"
	"fcns/internal/zl"
)

// Origin runs at home: it accepts tunnel connections from the gateway and
// relays each to the Minecraft server, replacing cacheable chunk frames the
// gateway already holds with references.
type Origin struct {
	Target   string        // Minecraft server (Paper), e.g. 127.0.0.1:25565
	PSK      []byte        // pre-shared key (at least 16 bytes)
	Known    *Known        // objects the gateway confirmed it cached
	MaxConns int           // concurrent tunnel connections (default 64)
	HoldMax  int           // bytes of referenced frames kept per connection until acknowledged (default 4 MiB)
	MinChunk int           // smallest frame worth caching (default 256)
	Idle     time.Duration // close a connection silent for this long (default 90 s)
	// Handshake bounds the tunnel handshake and the wait for the client's
	// first frame (default 10 s).
	Handshake time.Duration
	Logger    *slog.Logger
	// LineageBytes is the memory (L2) for the latest packet of each chunk,
	// the base of deltas (default 32 MiB; negative turns deltas off).
	LineageBytes int64
	// DeltaMaxPercent: a delta is sent only if it is at most this share of the
	// full packet (default 85).
	DeltaMaxPercent int
	// MaxVersion caps the tunnel version offered (0: the newest); for tests
	// and for pinning a rollout.
	MaxVersion int
	// AltListener, if set, is a second listener for sessions (QUIC next to TCP).
	// ControlListener accepts the control streams of sessions whose connection
	// wants one (transport.ControlWanter): their Keep Alives bypass the queued bulk.
	AltListener, ControlListener net.Listener
	sending                      inFlight
	prio                         sync.Map // token [16]byte -> chan net.Conn

	Lineage *Lineage

	packetChecks   atomic.Uint64 // packet-level deltas made so far (verification schedule)
	packetOffUntil atomic.Int64  // unix ns: no packet-level deltas until then (a check failed)

	Stats OriginStats

	mu     sync.Mutex
	ln     net.Listener
	conns  map[net.Conn]struct{}
	wg     sync.WaitGroup
	closed bool
}

// OriginStats are cumulative counters.
type OriginStats struct {
	Wire                           [wire.TypeCount]atomic.Uint64 // tunnel bytes sent, per message type
	Conns, Rejected, Errors        atomic.Uint64
	RawBytes                       atomic.Uint64 // application bytes sent as RAW (both directions' server side: to gateway)
	Refs, RefBytes                 atomic.Uint64 // references sent and the bytes they stood for
	Datas, DataBytes               atomic.Uint64 // cacheable frames sent in full
	Wants, WantBytes               atomic.Uint64 // references the gateway could not resolve
	WireOut                        atomic.Uint64 // bytes written to tunnels
	PassthroughConns, TrackedConns atomic.Uint64
	// fallback diagnostics: why bytes went out as RAW instead of cacheable
	RawOffBytes   atomic.Uint64 // RAW after the tracker was off (passthrough conns and mid-stream fallbacks)
	RawNonChunk   atomic.Uint64 // RAW of tracked frames that are not Chunk Data
	RawSmallChunk atomic.Uint64 // Chunk Data below MinChunk
	HoldLimited   atomic.Uint64 // known chunks sent as DATA because HoldMax was reached
	MidOffs       atomic.Uint64 // tracked streams that turned off mid-stream
	// tiers (tunnel v3)
	Deltas, DeltaFrameBytes, DeltaWireBytes atomic.Uint64 // chunk packets sent as a delta: count, bytes they stood for, bytes sent
	DeltaSkipped                            atomic.Uint64 // a base existed but the delta was not small enough
	PrioFrames                              atomic.Uint64 // keep alives tagged so the gateway may deliver them first
	PacketDeltas                            atomic.Uint64 // deltas made on the uncompressed packet (the rest on the frame bytes)
	ShortRefs, ShortRefBytes                atomic.Uint64 // L1 hits
	DeltaWants                              atomic.Uint64 // deltas the gateway could not apply
	// Proc is the time the origin spends on a server frame (hash, lookups,
	// delta, handing it to the tunnel), not including the network or waiting
	// for the server.
	Proc LatHist
	// by what the frame turned into
	ProcRef, ProcData, ProcDelta, ProcRaw LatHist
	reasonMu                              sync.Mutex
	reasons                               map[string]uint64
}

// CountReason records why a stream is (or went) passthrough.
func (s *OriginStats) CountReason(r string) {
	s.reasonMu.Lock()
	if s.reasons == nil {
		s.reasons = map[string]uint64{}
	}
	s.reasons[r]++
	s.reasonMu.Unlock()
}

// Reasons returns a copy of the per-reason counts.
func (s *OriginStats) Reasons() map[string]uint64 {
	s.reasonMu.Lock()
	defer s.reasonMu.Unlock()
	m := make(map[string]uint64, len(s.reasons))
	for k, v := range s.reasons {
		m[k] = v
	}
	return m
}

func (o *Origin) defaults() {
	if o.MaxConns <= 0 {
		o.MaxConns = 64
	}
	if o.HoldMax <= 0 {
		o.HoldMax = 4 << 20
	}
	if o.MinChunk <= 0 {
		o.MinChunk = 256
	}
	if o.Idle <= 0 {
		o.Idle = 90 * time.Second
	}
	if o.Handshake <= 0 {
		o.Handshake = wire.HandshakeTimeout
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if o.Known == nil {
		o.Known = LoadKnown("", 1<<20)
	}
	if o.DeltaMaxPercent <= 0 {
		o.DeltaMaxPercent = 85
	}
	if o.MaxVersion <= 0 || o.MaxVersion > wire.Version {
		o.MaxVersion = wire.Version
	}
	if o.Lineage == nil && o.LineageBytes >= 0 {
		if o.LineageBytes == 0 {
			o.LineageBytes = 32 << 20
		}
		o.Lineage = NewLineage(o.LineageBytes)
	}
}

// Serve accepts tunnel connections until Close.
func (o *Origin) Serve(ln net.Listener) error {
	o.defaults()
	if len(o.PSK) < 16 {
		return errors.New("relay: pre-shared key must be at least 16 bytes")
	}
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return errClosed
	}
	o.ln, o.conns = ln, make(map[net.Conn]struct{})
	o.mu.Unlock()
	sem := make(chan struct{}, o.MaxConns)
	if o.ControlListener != nil {
		go o.acceptPrio(o.ControlListener)
	}
	if o.AltListener != nil {
		go o.accept(o.AltListener, sem)
	}
	return o.accept(ln, sem)
}

func (o *Origin) accept(ln net.Listener, sem chan struct{}) error {
	for {
		c, err := ln.Accept()
		if err != nil {
			o.mu.Lock()
			closed := o.closed
			o.mu.Unlock()
			if closed {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		select {
		case sem <- struct{}{}:
		default:
			o.Stats.Rejected.Add(1)
			o.Logger.Warn("tunnel refused: connection limit", "max", o.MaxConns)
			c.Close()
			continue
		}
		if !o.track(c) {
			<-sem
			c.Close()
			continue
		}
		o.wg.Add(1)
		go func() {
			defer o.wg.Done()
			defer func() { <-sem }()
			defer o.untrack(c)
			o.handle(c)
		}()
	}
}

func (o *Origin) track(c net.Conn) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return false
	}
	o.conns[c] = struct{}{}
	return true
}

func (o *Origin) untrack(c net.Conn) {
	o.mu.Lock()
	delete(o.conns, c)
	o.mu.Unlock()
	c.Close()
}

// Close stops accepting, waits up to grace for connections to end, then
// closes the rest and saves the known set.
func (o *Origin) Close(grace time.Duration) error {
	o.mu.Lock()
	o.closed = true
	if o.ln != nil {
		o.ln.Close()
	}
	if o.AltListener != nil {
		o.AltListener.Close()
	}
	o.mu.Unlock()
	done := make(chan struct{})
	go func() { o.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(grace):
		o.mu.Lock()
		for c := range o.conns {
			c.Close()
		}
		o.mu.Unlock()
		<-done
	}
	var err error
	if o.Known != nil {
		err = o.Known.Save()
	}
	if o.Lineage != nil {
		if e := o.Lineage.Close(); err == nil {
			err = e
		}
	}
	return err
}

type countWriter struct {
	w io.Writer
	n *atomic.Uint64
}

func (c countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n.Add(uint64(n))
	return n, err
}

// handle serves one tunnel connection.
func (o *Origin) handle(tc net.Conn) {
	o.Stats.Conns.Add(1)
	keys, epoch, err := wire.ServerHandshakeV(tc, o.PSK, o.Handshake, o.MaxVersion)
	if err != nil {
		o.Stats.Errors.Add(1)
		o.Logger.Warn("tunnel handshake failed", "err", err)
		return
	}
	o.Known.Epoch(epoch)
	cw, control := tc.(transport.ControlWanter)
	control = control && o.ControlListener != nil && cw.WantsControl()
	w := wire.NewWriter(countWriter{tc, &o.Stats.WireOut}, macKey(tc, keys.Send))
	w.Count = &o.Stats.Wire
	r := wire.NewReader(tc, macKey(tc, keys.Recv))
	srv, err := net.DialTimeout("tcp", o.Target, 5*time.Second)
	if err != nil {
		o.Stats.Errors.Add(1)
		o.Logger.Warn("server unreachable", "target", o.Target, "err", err)
		w.Send(wire.TClose)
		return
	}
	defer srv.Close()
	if t, ok := srv.(*net.TCPConn); ok {
		t.SetNoDelay(true)
	}

	ver := keys.Version
	var slots *slotTable // L1 (v3)
	if ver >= 3 {
		slots = newSlotTable(true)
	}
	prio := &originPrio{}
	var (
		pmu      sync.Mutex
		pending  = map[uint64]pendingFrame{} // REFs and deltas not yet acknowledged
		held     int
		trackerC = make(chan *mc.Tracker, 1)
		failOnce sync.Once
		failErr  error
	)
	fail := func(err error) {
		failOnce.Do(func() {
			failErr = err
			tc.Close()
			srv.Close()
		})
	}
	if control {
		defer o.openPrio(w, prio, func() { tc.Close(); srv.Close() })()
	}

	// tunnel -> server, plus control messages from the gateway
	upDone := make(chan struct{})
	go func() {
		defer close(upDone)
		var hs []byte // the client's first bytes until the handshake frame is complete
		sentTracker := false
		for {
			tc.SetReadDeadline(time.Now().Add(o.Idle))
			typ, p, err := r.Next()
			if err != nil {
				if !sentTracker {
					trackerC <- mc.NewTracker(nil)
				}
				fail(err)
				return
			}
			switch typ {
			case wire.TRaw:
				if !sentTracker {
					hs = append(hs, p...)
					if f, ok := firstFrame(hs); ok || len(hs) > 4096 {
						trackerC <- mc.NewTracker(f)
						sentTracker = true
						hs = nil
					}
				}
				if _, err := srv.Write(p); err != nil {
					fail(err)
					return
				}
			case wire.TAck:
				seq, err := wire.ParseSeq(p)
				if err != nil {
					fail(err)
					return
				}
				pmu.Lock()
				for s, f := range pending {
					if s <= seq {
						held -= len(f.frame)
						delete(pending, s)
					}
				}
				pmu.Unlock()
			case wire.TWant:
				seq, err := wire.ParseSeq(p)
				if err != nil {
					fail(err)
					return
				}
				pmu.Lock()
				f, ok := pending[seq]
				pmu.Unlock()
				if !ok {
					fail(wire.ErrProtocol)
					return
				}
				o.Stats.Wants.Add(1)
				o.Stats.WantBytes.Add(uint64(len(f.frame)))
				o.Known.Forget(f.key)
				o.sending.remove(f.key)
				if f.hasBase { // the base may be what the gateway lacked
					o.Known.Forget(f.base)
					o.Stats.DeltaWants.Add(1)
				}
				o.Stats.Datas.Add(1)
				o.Stats.DataBytes.Add(uint64(len(f.frame)))
				if err := w.Send(wire.TData, wire.DataHeader(seq, f.key), f.frame); err != nil {
					fail(err)
					return
				}
			case wire.TStored: // one or more keys
				if len(p) == 0 || len(p)%32 != 0 {
					fail(wire.ErrProtocol)
					return
				}
				for ; len(p) > 0; p = p[32:] {
					var k [32]byte
					copy(k[:], p)
					o.Known.Add(k)
					o.sending.remove(k)
				}
			case wire.TClose:
				if !sentTracker { // the client never completed a handshake
					f, _ := firstFrame(hs)
					trackerC <- mc.NewTracker(f)
					sentTracker, hs = true, nil
				}
				if t, ok := srv.(*net.TCPConn); ok {
					t.CloseWrite()
				}
			default:
				fail(wire.ErrProtocol)
				return
			}
		}
	}()

	// server -> tunnel; without a client handshake in time, relay unparsed
	var tr *mc.Tracker
	select {
	case tr = <-trackerC:
	case <-time.After(o.Handshake):
		tr = mc.NewTracker(nil)
	}
	if tr.Off() {
		o.Stats.PassthroughConns.Add(1)
		o.Stats.CountReason("start:" + tr.Reason)
	} else {
		o.Stats.TrackedConns.Add(1)
	}
	br := bufio.NewReaderSize(srv, 256<<10)
	// batch: application bytes and REFs in stream order (wire.TBatch),
	// sent whenever the server has nothing more buffered, so batching adds
	// no waiting
	// a batch without REFs goes out as plain RAW (rawOnly), saving the
	// batch header on the cold path, where every chunk is a DATA
	var batch, rawOnly []byte
	var batchRefs, batchRefBytes, batchPrio int
	var seq uint64
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		var err error
		if batchRefs == 0 && batchPrio == 0 {
			err = w.Send(wire.TRaw, rawOnly)
		} else {
			err = w.Send(wire.TBatch, batch)
		}
		batch, rawOnly, batchRefs, batchRefBytes, batchPrio = batch[:0], rawOnly[:0], 0, 0, 0
		return err
	}
	start := func() {
		if len(batch) == 0 { // the batch's REFs number from the next seq
			batch = binary.BigEndian.AppendUint64(batch, seq+1)
		}
	}
	addRaw := func(b []byte) {
		if len(b) == 0 {
			return
		}
		start()
		o.Stats.RawBytes.Add(uint64(len(b)))
		batch = wire.AppendRawItem(batch, b)
		rawOnly = append(rawOnly, b...)
	}
	var err2 error
	// a server frame at a time; with a control stream, reading runs ahead of the tunnel
	// so that a Keep Alive behind bulk is seen (and sent) at once
	sr := &srvReader{o: o, br: br, tr: tr, prio: prio, offCounted: tr.Off()} // start-off streams are already counted
	share := transport.Secured(tc)                                           // see share.go
	next, more := sr.next, func() bool { return br.Buffered() > 0 }
	if control {
		q := newFrameQueue()
		defer q.stop()
		next, more = q.next, q.more
		go func() {
			for {
				it, err := sr.next()
				it.pkt = nil // the tracker reuses it
				if !q.put(it, err) || err != nil {
					return
				}
			}
		}()
	}
	for err2 == nil {
		it, err := next()
		t0 := time.Now()
		if it.sync > 0 { // the priority frames must land before this one
			if err2 = flush(); err2 == nil {
				err2 = w.Send(wire.TPrioEnd, binary.BigEndian.AppendUint64(nil, it.sync))
			}
			if err2 != nil {
				continue
			}
		}
		if it.raw {
			if err2 = flush(); err2 != nil {
				continue
			}
			if len(it.frame) > 0 {
				o.Stats.RawBytes.Add(uint64(len(it.frame)))
				o.Stats.RawOffBytes.Add(uint64(len(it.frame)))
				err2 = w.Send(wire.TRaw, it.frame)
			}
			if err2 == nil {
				err2 = err
			}
			continue
		}
		frame := it.frame
		if err != nil {
			addRaw(frame) // bytes read before the stream ended
			err2 = err
			break
		}
		isRef := false
		if it.cacheable && len(frame) >= o.MinChunk {
			key := sha256.Sum256(frame)
			cpos, hasPos := it.pos, it.hasPos
			known := o.Known.Has(key) || share && o.sending.has(key)
			pmu.Lock()
			useRef := known && held+len(frame) <= o.HoldMax
			if !useRef && known {
				o.Stats.HoldLimited.Add(1)
			}
			if useRef {
				start() // before seq++: the header names this REF's seq
				seq++
				pending[seq] = pendingFrame{key: key, frame: frame}
				held += len(frame)
			}
			pmu.Unlock()
			var dbuf []byte // the delta to send, if any
			var dbase [32]byte
			var dmode byte
			if !useRef && ver >= 3 && hasPos && o.Lineage != nil {
				if bk, bf, ok := o.Lineage.Get(cpos); ok && bk != key && o.Known.Has(bk) {
					d, mode := o.encodeChunkDelta(bf, frame, it.pkt)
					if len(d)+wire.Overhead+74 <= len(frame)*o.DeltaMaxPercent/100 {
						pmu.Lock()
						if held+len(frame) <= o.HoldMax {
							seq++
							pending[seq] = pendingFrame{key: key, frame: frame, base: bk, hasBase: true}
							held += len(frame)
							dbuf, dbase, dmode = d, bk, mode
						}
						pmu.Unlock()
					} else {
						o.Stats.DeltaSkipped.Add(1)
					}
				}
			}
			if hasPos && o.Lineage != nil {
				o.Lineage.Put(cpos, key, frame)
			}
			if share && !useRef {
				o.sending.add(key)
			}
			switch {
			case useRef:
				isRef = true
				o.Stats.Refs.Add(1)
				o.Stats.RefBytes.Add(uint64(len(frame)))
				if slot, ok := lookupSlot(slots, key); ok {
					o.Stats.ShortRefs.Add(1)
					o.Stats.ShortRefBytes.Add(uint64(len(frame)))
					batch = wire.AppendShortRefItem(batch, slot, [4]byte(key[:4]))
				} else {
					batch = wire.AppendRefItem(batch, key, len(frame))
					if slots != nil {
						slots.add(key, len(frame))
					}
				}
				batchRefs++
				batchRefBytes += len(frame)
			case dbuf != nil:
				if err := flush(); err != nil { // the delta takes this seq
					err2 = err
					continue
				}
				o.Stats.Deltas.Add(1)
				if dmode == wire.DeltaPacket {
					o.Stats.PacketDeltas.Add(1)
				}
				o.Stats.DeltaFrameBytes.Add(uint64(len(frame)))
				o.Stats.DeltaWireBytes.Add(uint64(len(dbuf)))
				slots.add(key, len(frame))
				err2 = w.Send(wire.TDelta, wire.DeltaHeader(seq, key, dbase, dmode), dbuf)
				o.Stats.Proc.Observe(time.Since(t0))
				o.Stats.ProcDelta.Observe(time.Since(t0))
				continue
			default:
				if err := flush(); err != nil { // DATA takes the next seq
					err2 = err
					continue
				}
				seq++
				o.Stats.Datas.Add(1)
				o.Stats.DataBytes.Add(uint64(len(frame)))
				if slots != nil {
					slots.add(key, len(frame))
				}
				err2 = w.Send(wire.TData, wire.DataHeader(seq, key), frame)
				o.Stats.Proc.Observe(time.Since(t0))
				o.Stats.ProcData.Observe(time.Since(t0))
				continue
			}
		} else {
			if it.isChunk {
				o.Stats.RawSmallChunk.Add(uint64(len(frame)))
			} else {
				o.Stats.RawNonChunk.Add(uint64(len(frame)))
			}
			if ver >= 3 && it.keepAlive {
				o.Stats.PrioFrames.Add(1)
				start()
				o.Stats.RawBytes.Add(uint64(len(frame)))
				batch = wire.AppendPrioItem(batch, frame)
				batchPrio++
			} else {
				addRaw(frame)
			}
		}
		if ver >= 3 && it.probe != nil { // the gateway may now measure the player's line
			if err := flush(); err != nil {
				err2 = err
				continue
			}
			if err := w.Send(wire.TProbe, it.probe); err != nil {
				err2 = err
				continue
			}
		}
		o.Stats.Proc.Observe(time.Since(t0))
		if isRef {
			o.Stats.ProcRef.Observe(time.Since(t0))
		} else {
			o.Stats.ProcRaw.Observe(time.Since(t0))
		}
		// send at least every 64 KiB of referenced data, so the gateway can
		// start writing to the player while the server is still sending
		if len(batch) >= 32<<10 || batchRefBytes >= 64<<10 || !more() {
			err2 = flush()
		}
	}
	if err := flush(); err != nil && err2 == io.EOF {
		err2 = err
	}
	if errors.Is(err2, io.EOF) {
		// the server closed: tell the gateway, keep answering its WANTs
		// until it closes or the grace time passes
		w.Send(wire.TClose)
		select {
		case <-upDone:
		case <-time.After(10 * time.Second):
		}
	}
	fail(err2)
	<-upDone
	if failErr != nil && !isClosedErr(failErr) {
		o.Logger.Debug("tunnel ended", "err", failErr)
	}
}

// srvItem is one frame from the server with what the tracker found out about it, or
// (raw) bytes of a stream that is not tracked (any more).
type srvItem struct {
	frame     []byte
	raw       bool
	sync      uint64 // see originPrio.sync
	cacheable bool
	isChunk   bool
	keepAlive bool
	probe     []byte // TProbe payload, if the play state began with this frame
	hasPos    bool
	pos       chunkPos
	pkt       []byte // the uncompressed packet, valid until the next frame is read; may be nil
}

// srvReader reads the server's stream; Keep Alives that can use the control stream leave
// on it from here.
type srvReader struct {
	o          *Origin
	br         *bufio.Reader
	tr         *mc.Tracker
	prio       *originPrio
	offCounted bool
}

// next returns the next frame; with an error, the bytes read before it.
func (r *srvReader) next() (srvItem, error) {
	o, tr := r.o, r.tr
	for {
		if tr.Off() {
			if !r.offCounted {
				r.offCounted = true
				o.Stats.MidOffs.Add(1)
				o.Stats.CountReason("mid:" + tr.Reason)
			}
			buf := make([]byte, 32<<10)
			n, err := r.br.Read(buf)
			return srvItem{frame: buf[:n], raw: true, sync: r.prio.sync()}, err
		}
		frame, err := readFrameKeep(r.br, tr)
		if err != nil {
			return srvItem{frame: frame, sync: r.prio.sync()}, err
		}
		if frame == nil { // tracker turned off before consuming anything
			continue
		}
		it := srvItem{frame: frame, cacheable: tr.Frame(frame), isChunk: tr.Frame2IsChunk(), keepAlive: tr.IsKeepAlive()}
		if sent, err := r.prio.send(tr.InPlay() && it.keepAlive, frame); err != nil {
			return srvItem{}, err
		} else if sent {
			o.Stats.PrioFrames.Add(1)
			continue
		}
		if !tr.InPlay() {
			it.sync = r.prio.sync()
		}
		r.prio.off += uint64(len(frame))
		if it.keepAlive { // later ones on the control stream must not overtake this one
			r.prio.barrier = r.prio.off
		}
		if tr.EnteredPlay() {
			r.prio.barrier = r.prio.off
			if ping, pong, th, ok := tr.Probe(); ok {
				it.probe = wire.ProbePayload(ping, pong, th)
			}
		}
		if it.cacheable {
			x, z, ok := tr.ChunkPos()
			it.pos, it.hasPos, it.pkt = chunkPos{x, z}, ok, tr.Packet()
		}
		return it, nil
	}
}

type pendingFrame struct {
	key     [32]byte
	frame   []byte
	base    [32]byte // the delta's base (hasBase)
	hasBase bool
}

// firstFrame returns the first complete frame of b, if any.
func firstFrame(b []byte) ([]byte, bool) {
	l, n := 0, 0
	for i := 0; i < len(b) && i < 3; i++ {
		l |= int(b[i]&0x7f) << (7 * i)
		n = i + 1
		if b[i]&0x80 == 0 {
			if l == 0 || n+l > len(b) {
				return nil, false
			}
			return b[:n+l], true
		}
	}
	return nil, false
}

// readFrameKeep reads one frame without losing bytes: if the next bytes are
// not a valid frame header, the tracker is switched off and nothing is
// consumed (the caller continues in passthrough).
func readFrameKeep(br *bufio.Reader, tr *mc.Tracker) ([]byte, error) {
	if _, err := br.Peek(1); err != nil {
		return nil, err
	}
	l, n := 0, 0
	for i := 0; i < 3; i++ {
		b, err := br.Peek(i + 1)
		if err != nil {
			if errors.Is(err, io.EOF) && len(b) > 0 {
				tr.Frame(nil) // incomplete header at EOF: give up tracking
				return nil, nil
			}
			return nil, err
		}
		l |= int(b[i]&0x7f) << (7 * i)
		n = i + 1
		if b[i]&0x80 == 0 {
			break
		}
		if i == 2 {
			tr.Frame(nil) // longer than Minecraft allows
			return nil, nil
		}
	}
	if l == 0 || n+l > mc.MaxFrame {
		tr.Frame(nil)
		return nil, nil
	}
	f := make([]byte, n+l)
	if k, err := io.ReadFull(br, f); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			err = io.EOF // the server closed mid-frame: forward what came, then end
		}
		return f[:k], err
	}
	return f, nil
}

func isClosedErr(err error) bool {
	return errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF)
}

func lookupSlot(t *slotTable, key [32]byte) (uint64, bool) {
	if t == nil {
		return 0, false
	}
	return t.lookup(key)
}

// encodeChunkDelta returns the smallest delta that rebuilds frame from base.
// When both are zlib frames and compressing the uncompressed packet again
// (libdeflate level 6, as Paper does) gives exactly frame, the delta is made on
// the uncompressed packets, where a changed chunk differs in a few bytes even
// though its compressed bytes differ throughout. Otherwise it is made on the
// frame bytes.
func (o *Origin) encodeChunkDelta(base, frame, tpkt []byte) ([]byte, byte) {
	if zl.Available() && time.Now().UnixNano() >= o.packetOffUntil.Load() {
		if bp, ok := mc.Unpack(base); ok {
			tp, ok := tpkt, tpkt != nil // already inflated by the tracker
			if !ok {
				tp, ok = mc.Unpack(frame)
			}
			if ok {
				// Compressing again to check that this really is libdeflate level 6
				// costs more than everything else; once it has held many times only
				// every 16th delta is checked (the gateway checks every result anyway,
				// and asks for the full packet if one is wrong).
				n := o.packetChecks.Add(1)
				if n <= 32 || n%16 == 0 {
					again, err := mc.Pack(tp)
					if err != nil || !bytes.Equal(again, frame) {
						o.packetOffUntil.Store(time.Now().Add(time.Minute).UnixNano())
						o.packetChecks.Store(0)
						return delta.Encode(base, frame), wire.DeltaFrame
					}
				}
				return delta.Encode(bp, tp), wire.DeltaPacket
			}
		}
	}
	return delta.Encode(base, frame), wire.DeltaFrame
}
