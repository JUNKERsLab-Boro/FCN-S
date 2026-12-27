package relay

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"encoding/binary"

	"fcns/internal/delta"
	"fcns/internal/mc"
	"fcns/internal/store"
	"fcns/internal/transport"
	"fcns/internal/wire"
)

// Gateway runs on the VPS: it accepts connections from the proxy (Velocity),
// opens one tunnel connection to the origin for each, and rebuilds the
// server's byte stream from RAW bytes, its persistent cache (REF) and
// full frames (DATA, which it caches).
type Gateway struct {
	OriginAddr string
	PSK        []byte
	Store      store.Store
	arrived    arrivals
	Epoch      [16]byte      // identifies Store's contents; see LoadEpoch
	MaxConns   int           // concurrent connections (default 64)
	QueueMax   int           // bytes buffered while waiting for a missing object (default 8 MiB)
	Idle       time.Duration // close a connection silent for this long (default 90 s)
	Handshake  time.Duration // tunnel handshake limit (default 10 s)
	Logger     *slog.Logger
	// Dialer opens the sessions' connections to the origin (default: TCP to OriginAddr).
	Dialer     transport.Dialer
	MaxVersion int // cap on the tunnel version offered (0: the newest); for tests and rollouts
	// DownlinkRate, if above 0, paces what is written to each player's connection
	// to that many bytes per second and lets Keep Alives overtake queued bulk
	// (see Pacer). 0 (default): off, bytes are written as they arrive.
	DownlinkRate int64
	// DownlinkQueue bounds the bytes queued per player when pacing (default 16 MiB: the
	// gateway should pull the join burst out of the tunnel at once, so that a Keep Alive
	// arriving behind it is not stuck in the tunnel's buffers but can overtake in this queue).
	DownlinkQueue int
	// DownlinkAuto paces each player to what its line sustains: the gateway sends Ping
	// packets to the player, measures the round trips from the Pong answers and
	// adapts the rate (DownlinkRate, if set, is the starting rate). DownlinkMin and
	// DownlinkMax bound it (defaults 20 KiB/s and 64 MiB/s; at the maximum pacing
	// switches off). DownlinkTotal, if set, is shared equally among the players that
	// have bulk queued.
	DownlinkAuto bool
	// PacedListener, if set, is a second listener whose connections are always paced
	// with DownlinkAuto (starting at DownlinkRate, default 100 KiB/s), whatever
	// DownlinkAuto says for the main listener. Point only the lines that need it at it.
	PacedListener            net.Listener
	DownlinkMin, DownlinkMax int64
	DownlinkTotal            int64
	// DownlinkMaxWait: queued data is worked off in about this long even when the
	// controller's rate is lower (0, the default: no such floor; it trades queue depth for speed).
	DownlinkMaxWait time.Duration
	governor        *Governor

	Stats GatewayStats

	mu     sync.Mutex
	ln     net.Listener
	pln    net.Listener
	conns  map[net.Conn]struct{}
	wg     sync.WaitGroup
	closed bool
}

// GatewayStats are cumulative counters.
type GatewayStats struct {
	Wire                     [wire.TypeCount]atomic.Uint64 // tunnel bytes sent, per message type
	Conns, Rejected, Errors  atomic.Uint64
	RefHits, RefHitBytes     atomic.Uint64 // references answered from the cache
	RefMisses                atomic.Uint64 // references that needed a WANT
	SharedRefs               atomic.Uint64 // references that waited for another session's DATA
	Datas, DataBytes, Stored atomic.Uint64
	StoreErrors, Corrupt     atomic.Uint64
	ToClient, FromClient     atomic.Uint64
	// tiers (tunnel v3)
	Deltas, DeltaBytes, DeltaFails atomic.Uint64 // deltas applied (and the bytes rebuilt) / not applicable
	PacketDeltas                   atomic.Uint64 // of those, rebuilt from the uncompressed packet
	ShortHits, ShortMisses         atomic.Uint64 // L1 references answered / not resolvable
	PrioWrites                     atomic.Uint64 // keep alives written ahead of queued bulk
	Probes, ProbeReplies           atomic.Uint64 // line probes sent / answered
	RateDecreases, RateIncreases   atomic.Uint64
	ProbeRTT                       LatHist // probe round trips
	// Proc is the time from a tunnel message being read to its bytes having
	// been written to the player's connection (store lookup, delta rebuild).
	Proc LatHist
	// per-tier answers to references and their time (store lookup + write to the player)
	L2Hits, L3Hits                    atomic.Uint64
	ProcL1, ProcL2, ProcL3, ProcDelta LatHist
}

// LoadEpoch returns the epoch stored in dir (the cache directory), creating
// one for a new cache.
func LoadEpoch(dir string) ([16]byte, error) {
	var e [16]byte
	p := filepath.Join(dir, "gateway.epoch")
	if b, err := os.ReadFile(p); err == nil && len(b) == 16 {
		copy(e[:], b)
		return e, nil
	}
	rand.Read(e[:])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return e, err
	}
	return e, os.WriteFile(p, e[:], 0o600)
}

func (g *Gateway) defaults() {
	if g.MaxConns <= 0 {
		g.MaxConns = 64
	}
	if g.QueueMax <= 0 {
		g.QueueMax = 8 << 20
	}
	if g.Idle <= 0 {
		g.Idle = 90 * time.Second
	}
	if g.Handshake <= 0 {
		g.Handshake = wire.HandshakeTimeout
	}
	if g.MaxVersion <= 0 || g.MaxVersion > wire.Version {
		g.MaxVersion = wire.Version
	}
	if (g.DownlinkAuto || g.PacedListener != nil) && g.DownlinkRate <= 0 {
		g.DownlinkRate = 100 << 10
	}
	if g.DownlinkMin <= 0 {
		g.DownlinkMin = 20 << 10
	}
	if g.DownlinkMax <= 0 {
		g.DownlinkMax = 64 << 20
	}
	if g.DownlinkTotal > 0 && g.governor == nil {
		g.governor = &Governor{Total: float64(g.DownlinkTotal)}
	}
	if g.DownlinkQueue <= 0 {
		g.DownlinkQueue = 16 << 20
	}
	if g.Dialer == nil {
		g.Dialer = &transport.TCP{Addr: g.OriginAddr}
	}
	if g.Logger == nil {
		g.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
}

// Serve accepts proxy connections until Close.
func (g *Gateway) Serve(ln net.Listener) error {
	g.defaults()
	if len(g.PSK) < 16 {
		return errors.New("relay: pre-shared key must be at least 16 bytes")
	}
	if g.Store == nil {
		return errors.New("relay: gateway needs a store")
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return errClosed
	}
	g.ln, g.conns = ln, make(map[net.Conn]struct{})
	g.pln = g.PacedListener
	g.mu.Unlock()
	sem := make(chan struct{}, g.MaxConns)
	if g.PacedListener != nil {
		go g.accept(g.PacedListener, true, sem)
	}
	return g.accept(ln, false, sem)
}

func (g *Gateway) accept(ln net.Listener, paced bool, sem chan struct{}) error {
	for {
		c, err := ln.Accept()
		if err != nil {
			g.mu.Lock()
			closed := g.closed
			g.mu.Unlock()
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
			g.Stats.Rejected.Add(1)
			g.Logger.Warn("connection refused: limit", "max", g.MaxConns)
			c.Close()
			continue
		}
		if !g.track(c) {
			<-sem
			c.Close()
			continue
		}
		g.wg.Add(1)
		go func() {
			defer g.wg.Done()
			defer func() { <-sem }()
			defer g.untrack(c)
			g.handle(c, paced)
		}()
	}
}

func (g *Gateway) track(c net.Conn) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.conns[c] = struct{}{}
	return true
}

func (g *Gateway) untrack(c net.Conn) {
	g.mu.Lock()
	delete(g.conns, c)
	g.mu.Unlock()
	c.Close()
}

// Close stops accepting, waits up to grace for connections, then closes the
// rest. The caller closes the store afterwards.
func (g *Gateway) Close(grace time.Duration) {
	g.mu.Lock()
	g.closed = true
	if g.ln != nil {
		g.ln.Close()
	}
	if g.pln != nil {
		g.pln.Close()
	}
	g.mu.Unlock()
	done := make(chan struct{})
	go func() { g.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(grace):
		g.mu.Lock()
		for c := range g.conns {
			c.Close()
		}
		g.mu.Unlock()
		<-done
	}
}

// tShortRef is the gateway's internal message type for an L1 reference taken
// from a batch: seq u64 | slot u64 | tag [4].
const tShortRef = 0xF1

// tPrio is the internal message type for a priority frame (a Keep Alive).
const tPrio = 0xF2

type queued struct {
	typ byte
	p   []byte
}

// joinConn counts what passes a player's connection, for the join timeline.
type joinConn struct {
	net.Conn
	t0                 time.Time
	up, down           atomic.Uint64
	firstUp, firstDown atomic.Int64 // ns since t0, 0: none yet
}

func (c *joinConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 {
		c.up.Add(uint64(n))
		c.firstUp.CompareAndSwap(0, int64(time.Since(c.t0))+1)
	}
	return n, err
}

func (c *joinConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if n > 0 {
		c.down.Add(uint64(n))
		c.firstDown.CompareAndSwap(0, int64(time.Since(c.t0))+1)
	}
	return n, err
}

func (g *Gateway) handle(cc0 net.Conn, paced bool) {
	g.Stats.Conns.Add(1)
	jc := &joinConn{Conn: cc0, t0: time.Now()}
	var cc net.Conn = jc
	var hsAt time.Duration
	jsamp := make([]uint64, 0, 24) // bytes sent to the player every 500 ms for the first 12 s
	var jmu sync.Mutex
	jdone := make(chan struct{})
	go func() {
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		for i := 0; i < 24; i++ {
			select {
			case <-jdone:
				return
			case <-t.C:
				jmu.Lock()
				jsamp = append(jsamp, jc.down.Load())
				jmu.Unlock()
			}
		}
	}()
	defer func() {
		close(jdone)
		at := func(i int) uint64 {
			jmu.Lock()
			defer jmu.Unlock()
			if i < len(jsamp) {
				return jsamp[i]
			}
			return 0
		}
		g.Logger.Debug("join trace",
			"hsMs", hsAt.Milliseconds(),
			"firstUpMs", time.Duration(jc.firstUp.Load()).Milliseconds(), "firstDownMs", time.Duration(jc.firstDown.Load()).Milliseconds(),
			"down1s", at(1), "down2s", at(3), "down5s", at(9), "down10s", at(19), "downTotal", jc.down.Load(), "upTotal", jc.up.Load())
	}()
	var keys wire.Keys
	tc, err := g.Dialer.Dial(func(c net.Conn) (err error) {
		keys, err = wire.ClientHandshakeV(c, g.PSK, g.Epoch, g.Handshake, g.MaxVersion)
		return err
	})
	if err != nil {
		g.Stats.Errors.Add(1)
		g.Logger.Warn("no session with the origin", "err", err)
		return
	}
	defer tc.Close()
	ctlOpener, hasCtl := tc.(transport.ControlOpener)
	hsAt = time.Since(jc.t0)
	ver := keys.Version
	var slots *slotTable // L1 (v3)
	if ver >= 3 {
		slots = newSlotTable(false)
	}
	failSlot, failKey := int64(-1), [32]byte{} // slot of the last delta that could not be applied
	w := wire.NewWriter(tc, macKey(tc, keys.Send))
	w.Count = &g.Stats.Wire
	r := wire.NewReader(tc, macKey(tc, keys.Recv))
	var once sync.Once
	var stopPacer func()
	stop := func() {
		once.Do(func() {
			if stopPacer != nil {
				stopPacer()
			}
			tc.Close()
			cc.Close()
		})
	}

	var pacer *Pacer
	auto := g.DownlinkAuto || paced
	if g.DownlinkRate > 0 {
		pacer = NewPacer(cc, float64(g.DownlinkRate), g.DownlinkQueue)
		stopPacer = pacer.Abort
		if g.DownlinkMaxWait > 0 {
			pacer.SetMaxWait(g.DownlinkMaxWait)
		}
		if g.governor != nil {
			pacer.SetGovernor(g.governor)
		}
	}
	if hasCtl && pacer == nil { // whole frames must be queued for one to be inserted between them
		pacer = NewPacer(cc, 0, g.QueueMax)
		stopPacer = pacer.Abort
	}
	prio := newGatewayPrio()
	defer prio.close()
	var filter *serverFilter
	var ctl *rateControl
	if pacer != nil && auto && ver >= 3 {
		filter = &serverFilter{}
		ctl = newRateControl(float64(g.DownlinkRate), float64(g.DownlinkMin), float64(g.DownlinkMax))
	}
	// one sample a second of what the controller and queue are doing, logged when the connection ends
	type paceSample struct {
		t             time.Duration
		rate          float64
		backlog       int
		written, recv uint64
	}
	var (
		traceMu sync.Mutex
		trace   []paceSample
		traceT0 = time.Now()
	)
	if ctl != nil {
		defer func() {
			pt := pacer.Trace()
			traceMu.Lock()
			tr := trace
			traceMu.Unlock()
			var b strings.Builder
			rmin, rsum := math.MaxFloat64, 0.0
			for i, x := range tr {
				rmin = math.Min(rmin, x.rate)
				rsum += x.rate
				if i%2 == 0 && b.Len() < 4000 {
					fmt.Fprintf(&b, "%d:%.0f/%d/%d ", int(x.t.Seconds()), x.rate/1024, x.backlog>>10, x.written>>10)
				}
			}
			mean := 0.0
			if len(tr) > 0 {
				mean = rsum / float64(len(tr))
			} else {
				rmin = 0
			}
			g.Logger.Info("pace trace",
				"secs", int(time.Since(traceT0).Seconds()), "written", pacer.Written(),
				"maxBacklog", pt.MaxBacklog, "dwellMeanMs", pt.DwellMean.Milliseconds(), "dwellMaxMs", pt.DwellMax.Milliseconds(),
				"rateMinKiB", int(rmin/1024), "rateMeanKiB", int(mean/1024),
				"decreases", ctl.Decreases, "tickDecreases", ctl.TickDecreases, "undone", ctl.Undone, "increases", ctl.Increases,
				"series", b.String())
		}()
	}
	var probeSent sync.Map // probe number -> time
	var probeN atomic.Uint32
	probeStop := make(chan struct{})
	defer close(probeStop)
	startProbes := func(ping, pong, threshold int) {
		if filter == nil || threshold == 0 { // threshold 0 would need compressed Pings
			return
		}
		filter.arm(pong, threshold)
		go func() {
			t := time.NewTicker(250 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-probeStop:
					return
				case <-t.C:
				}
				n := probeN.Add(1)
				probeSent.Store(n&0xFFFFF, probeRec{time.Now(), pacer.Written()})
				g.Stats.Probes.Add(1)
				var oldest time.Duration
				probeSent.Range(func(_, v any) bool {
					if a := time.Since(v.(probeRec).at); a > oldest {
						oldest = a
					}
					return true
				})
				r := ctl.Tick(time.Now(), oldest, pacer.Written())
				pacer.SetRate(r)
				if n%4 == 0 {
					traceMu.Lock()
					if len(trace) < 600 {
						trace = append(trace, paceSample{time.Since(traceT0), r, pacer.Backlog(), pacer.Written(), 0})
					}
					traceMu.Unlock()
				}
				if pacer.WritePrio(pingFrame(ping, threshold, n)) != nil {
					return
				}
			}
		}()
	}
	onPong := func(id uint32) {
		v, ok := probeSent.LoadAndDelete(id & 0xFFFFF)
		if !ok {
			return
		}
		rec := v.(probeRec)
		rtt := time.Since(rec.at)
		g.Stats.ProbeReplies.Add(1)
		g.Stats.ProbeRTT.Observe(rtt)
		before := ctl.Rate()
		after := ctl.Sample(time.Now(), rtt, pacer.Written(), rec.written)
		pacer.SetRate(after)
		if after != 0 && (before == 0 || after < before) {
			g.Stats.RateDecreases.Add(1)
		} else if after == 0 || after > before {
			g.Stats.RateIncreases.Add(1)
		}
	}
	// client -> tunnel
	upDone := make(chan struct{})
	go func() {
		defer close(upDone)
		buf := make([]byte, 32<<10)
		for {
			n, err := cc.Read(buf)
			if n > 0 {
				g.Stats.FromClient.Add(uint64(n))
				out := buf[:n]
				if filter != nil {
					out = filter.Filter(out, onPong)
				}
				if len(out) > 0 && w.Send(wire.TRaw, out) != nil {
					stop()
					return
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					w.Send(wire.TClose)
					return
				}
				stop()
				return
			}
		}
	}()

	// tunnel -> client: messages in order; a missing object stalls this
	// connection only, until the origin's DATA for it arrives
	var (
		queue     []queued
		queueSize int
		waiting   bool
		waitSeq   uint64
	)
	// ACK and STORED are deferred and sent together when the tunnel has
	// nothing more buffered (or enough is pending), not once per object
	var (
		ackSeq   uint64
		ackN     int
		ackBytes int
		stored   []byte
	)
	flushCtl := func() error {
		if len(stored) > 0 {
			if err := w.Send(wire.TStored, stored); err != nil {
				return err
			}
			stored = stored[:0]
		}
		if ackN > 0 {
			ackN, ackBytes = 0, 0
			return w.Send(wire.TAck, wire.SeqPayload(ackSeq))
		}
		return nil
	}
	ack := func(seq uint64, n int) {
		ackSeq = seq
		ackN++
		ackBytes += n
	}
	write := func(b []byte) error {
		g.Stats.ToClient.Add(uint64(len(b)))
		if pacer != nil {
			return pacer.Write(b)
		}
		_, err := cc.Write(b)
		return err
	}
	writePrio := func(b []byte) error {
		g.Stats.ToClient.Add(uint64(len(b)))
		// a pacer made only for the priority connection keeps the tunnel's own order
		if pacer != nil && g.DownlinkRate > 0 {
			g.Stats.PrioWrites.Add(1)
			return pacer.WritePrio(b)
		}
		if pacer != nil {
			return pacer.Write(b)
		}
		_, err := cc.Write(b)
		return err
	}
	// process handles one message; done reports a clean end (CLOSE)
	// fix: this DATA answers our WANT; its object already has its slot
	// lookup reads an object and says which tier answered (store.TierRAM / TierDisk)
	lookup := func(key [32]byte) ([]byte, int, error) {
		if tg, ok := g.Store.(store.TierGetter); ok {
			return tg.GetTier(key)
		}
		d, err := g.Store.Get(key)
		return d, store.TierDisk, err
	}
	// await is lookup for a referenced object that another session may be receiving (share.go)
	share, noWait := transport.Secured(tc), time.Time{}
	await := func(key [32]byte) ([]byte, int, error) {
		d, tier, err := lookup(key)
		if err == nil || !share || errors.Is(err, store.ErrCorrupt) || time.Now().Before(noWait) {
			return d, tier, err
		}
		if err := flushCtl(); err != nil {
			return nil, 0, err
		}
		if !g.arrived.wait(func() bool { return g.Store.Has(key) }) {
			noWait = time.Now().Add(10 * time.Second) // it is gone, others may be too: ask at once
			return nil, 0, err
		}
		g.Stats.SharedRefs.Add(1)
		return lookup(key)
	}
	// put caches an object whose SHA-256 was just found to be key
	put := func(key [32]byte, body []byte) (store.Key, error) {
		defer g.arrived.notify()
		if kp, ok := g.Store.(store.KeyPutter); ok {
			return kp.PutKey(key, body)
		}
		return g.Store.Put(body)
	}
	countTier := func(tier int, short bool, since time.Time) {
		d := time.Since(since)
		if tier == store.TierRAM {
			g.Stats.L2Hits.Add(1)
		} else {
			g.Stats.L3Hits.Add(1)
		}
		switch {
		case short:
			g.Stats.ProcL1.Observe(d)
		case tier == store.TierRAM:
			g.Stats.ProcL2.Observe(d)
		default:
			g.Stats.ProcL3.Observe(d)
		}
	}
	process := func(typ byte, p []byte, fix bool) (done bool, err error) {
		switch typ {
		case wire.TRaw:
			return false, write(p)
		case tShortRef: // internal: seq u64 | slot u64 | tag [4]
			seq := binary.BigEndian.Uint64(p)
			key, n, ok := slots.resolve(binary.BigEndian.Uint64(p[8:]), [4]byte(p[16:20]))
			if ok {
				tref := time.Now()
				data, tier, gerr := await(key)
				if gerr == nil && len(data) == n {
					g.Stats.ShortHits.Add(1)
					g.Stats.RefHits.Add(1)
					g.Stats.RefHitBytes.Add(uint64(n))
					if err := write(data); err != nil {
						return false, err
					}
					countTier(tier, true, tref)
					ack(seq, n)
					return false, nil
				}
				if errors.Is(gerr, store.ErrCorrupt) {
					g.Stats.Corrupt.Add(1)
				}
			} else {
				g.Stats.ShortMisses.Add(1)
			}
			g.Stats.RefMisses.Add(1)
			waiting, waitSeq = true, seq
			if err := flushCtl(); err != nil {
				return false, err
			}
			return false, w.Send(wire.TWant, wire.SeqPayload(seq))
		case wire.TRef:
			seq, key, n, err := wire.ParseRef(p)
			if err != nil {
				return false, err
			}
			if slots != nil {
				slots.add(key, n)
			}
			tref := time.Now()
			data, tier, gerr := await(key) // verified: SHA-256(data) == key
			if gerr == nil && len(data) == n {
				g.Stats.RefHits.Add(1)
				g.Stats.RefHitBytes.Add(uint64(n))
				if err := write(data); err != nil {
					return false, err
				}
				countTier(tier, false, tref)
				ack(seq, n)
				return false, nil
			}
			if errors.Is(gerr, store.ErrCorrupt) {
				g.Stats.Corrupt.Add(1)
			}
			g.Stats.RefMisses.Add(1)
			waiting, waitSeq = true, seq
			if err := flushCtl(); err != nil {
				return false, err
			}
			return false, w.Send(wire.TWant, wire.SeqPayload(seq))
		case wire.TData:
			seq, key, body, err := wire.ParseData(p)
			if err != nil {
				return false, err
			}
			if sha256.Sum256(body) != key {
				return false, wire.ErrProtocol // never cache or send mislabelled data
			}
			if slots != nil && !fix {
				slots.add(key, len(body))
			}
			if fix && failSlot >= 0 && failKey == key && slots != nil { // the delta that failed: its slot now has a length
				slots.ns[failSlot] = int32(len(body))
				failSlot = -1
			}
			if err := write(body); err != nil {
				return false, err
			}
			g.Stats.Datas.Add(1)
			g.Stats.DataBytes.Add(uint64(len(body)))
			if _, perr := put(key, body); perr == nil {
				g.Stats.Stored.Add(1)
				stored = append(stored, key[:]...)
			} else {
				g.Stats.StoreErrors.Add(1)
			}
			ack(seq, len(body))
			return false, nil
		case wire.TPrioOpen:
			if len(p) != 16 {
				return false, wire.ErrProtocol
			}
			if hasCtl {
				go g.readPrio(prio, pacer, [16]byte(p), ctlOpener, func() { tc.Close() })
			}
			return false, nil
		case wire.TPrioEnd:
			if len(p) != 8 {
				return false, wire.ErrProtocol
			}
			return false, prio.wait(binary.BigEndian.Uint64(p), 10*time.Second)
		case wire.TProbe:
			if ver < 3 {
				return false, wire.ErrProtocol
			}
			ping, pong, th, err := wire.ParseProbe(p)
			if err != nil {
				return false, err
			}
			startProbes(ping, pong, th)
			return false, nil
		case wire.TDelta:
			if ver < 3 {
				return false, wire.ErrProtocol
			}
			tdelta := time.Now()
			seq, key, base, mode, d, err := wire.ParseDelta(p)
			if err != nil {
				return false, err
			}
			var body []byte
			if bdata, gerr := g.Store.Get(base); gerr == nil {
				body = rebuildChunk(bdata, mode, d, key)
				if body != nil && mode == wire.DeltaPacket {
					g.Stats.PacketDeltas.Add(1)
				}
			} else if errors.Is(gerr, store.ErrCorrupt) {
				g.Stats.Corrupt.Add(1)
			}
			slotAt := slots.next % wire.L1Slots
			slots.add(key, 0) // the frame's length is known once it is rebuilt
			if body == nil {  // base missing or result not exact: ask for the full packet
				failSlot, failKey = int64(slotAt), key
				g.Stats.DeltaFails.Add(1)
				waiting, waitSeq = true, seq
				if err := flushCtl(); err != nil {
					return false, err
				}
				return false, w.Send(wire.TWant, wire.SeqPayload(seq))
			}
			slots.ns[slotAt] = int32(len(body))
			if err := write(body); err != nil {
				return false, err
			}
			g.Stats.Deltas.Add(1)
			g.Stats.ProcDelta.Observe(time.Since(tdelta))
			g.Stats.DeltaBytes.Add(uint64(len(body)))
			if _, perr := put(key, body); perr == nil {
				g.Stats.Stored.Add(1)
				stored = append(stored, key[:]...)
			} else {
				g.Stats.StoreErrors.Add(1)
			}
			ack(seq, len(body))
			return false, nil
		case wire.TClose:
			if err := flushCtl(); err != nil {
				return false, err
			}
			if pacer != nil { // everything queued goes out first
				if err := pacer.Close(); err != nil {
					return false, err
				}
			}
			if t, ok := cc.(*net.TCPConn); ok {
				t.CloseWrite()
			}
			return true, nil
		}
		return false, wire.ErrProtocol
	}

	var err2 error
	ended := false
	// one handles a message (or one item of a batch) in stream order
	one := func(typ byte, p []byte) {
		t0 := time.Now()
		defer func() { g.Stats.Proc.Observe(time.Since(t0)) }()
		if typ == tPrio { // independent of the stream order: never waits behind a missing object
			if err := writePrio(p); err != nil {
				err2 = err
			}
			return
		}
		if waiting {
			if typ == wire.TData {
				if seq, _, _, perr := wire.ParseData(p); perr == nil && seq == waitSeq {
					waiting = false
					if ended, err2 = process(typ, p, true); err2 != nil || ended {
						return
					}
					// drain what arrived meanwhile, in order
					for len(queue) > 0 && !waiting && err2 == nil && !ended {
						q := queue[0]
						queue = queue[1:]
						queueSize -= len(q.p)
						ended, err2 = process(q.typ, q.p, false)
					}
					return
				}
			}
			queue = append(queue, queued{typ, p})
			queueSize += len(p)
			if queueSize > g.QueueMax {
				err2 = errors.New("relay: too much data queued behind a missing object")
			}
			return
		}
		ended, err2 = process(typ, p, false)
	}
	for err2 == nil && !ended {
		tc.SetReadDeadline(time.Now().Add(g.Idle))
		typ, p, err := r.Next()
		if err != nil {
			err2 = err
			break
		}
		if typ == wire.TBatch {
			items, perr := wire.ParseBatchV(p, mc.MaxFrame, ver)
			if perr != nil {
				err2 = perr
				break
			}
			for _, it := range items {
				if err2 != nil || ended {
					break
				}
				if it.Prio {
					one(tPrio, it.Data)
				} else if it.Short {
					sp := binary.BigEndian.AppendUint64(nil, it.Seq)
					sp = binary.BigEndian.AppendUint64(sp, it.Slot)
					one(tShortRef, append(sp, it.Tag[:]...))
				} else if it.Ref {
					one(wire.TRef, wire.RefPayload(it.Seq, it.Key, it.N))
				} else {
					one(wire.TRaw, it.Data)
				}
			}
		} else {
			one(typ, p)
		}
		if err2 == nil && (r.Buffered() == 0 || ackN >= 64 || ackBytes >= 1<<20) {
			err2 = flushCtl()
		}
	}
	if ended {
		// the server side is done; let the client read the rest and close
		cc.SetReadDeadline(time.Now().Add(2 * time.Second))
		<-upDone
	} else if err2 != nil && !isClosedErr(err2) {
		g.Stats.Errors.Add(1)
		g.Logger.Debug("connection ended", "err", err2)
	}
	stop()
	<-upDone
}

// rebuildChunk rebuilds the object with SHA-256 key from its base object and
// a delta, or returns nil if that is not possible (no libdeflate, a damaged
// delta, a result that is not exactly the announced object).
func rebuildChunk(base []byte, mode byte, d []byte, key [32]byte) []byte {
	var out []byte
	switch mode {
	case wire.DeltaFrame:
		var err error
		if out, err = delta.Apply(base, d, mc.MaxFrame); err != nil {
			return nil
		}
	case wire.DeltaPacket:
		bp, ok := mc.Unpack(base)
		if !ok {
			return nil
		}
		tp, err := delta.Apply(bp, d, mc.MaxFrame)
		if err != nil {
			return nil
		}
		if out, err = mc.Pack(tp); err != nil {
			return nil
		}
	default:
		return nil
	}
	if sha256.Sum256(out) != key {
		return nil
	}
	return out
}

type probeRec struct {
	at      time.Time
	written uint64
}
