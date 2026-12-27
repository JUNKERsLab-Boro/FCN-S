package main

// Live roles: players that stay connected, for measuring the relay under load.
//
//	fcns-loadgen -role world -listen :25610
//	fcns-loadgen -role players -connect gw:25587 -players 8 -secs 60 -lives 2
//
// The world sends each player the chunks around it, then new rows as it walks
// a path that comes back (references), changes chunks now and then (deltas),
// and small packets all the time: Keep Alives, chat, entity noise. Like Paper it
// waits for the player to acknowledge chunk batches, and never blocks a Keep
// Alive behind its own chunk sending. Chat and "next chunk" markers carry the
// send time (world and players must share a clock), their number and the
// SHA-256 of the chunk frame that follows, so the players check every byte's
// integrity, loss, duplication, order and that nothing of another player's
// session arrives.

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fcns/internal/mc"
	"fcns/internal/zl"
)

var (
	players  = flag.Int("players", 1, "players: how many")
	secs     = flag.Float64("secs", 30, "players: length of the run")
	lives    = flag.Int("lives", 1, "players: sessions per player in that time (reconnects)")
	stagger  = flag.Duration("stagger", 100*time.Millisecond, "players: delay between joins")
	retry    = flag.Bool("retry", false, "players: reconnect after losing the connection (still counted as lost)")
	radius   = flag.Int("radius", 5, "world: chunk radius around a player")
	step     = flag.Duration("step", 500*time.Millisecond, "world: time to walk one chunk")
	pathLen  = flag.Int("path", 40, "world: chunks walked before turning back")
	spread   = flag.Int("spread", 0, "world: chunks between the players' paths (0: all share one path)")
	chunkKB  = flag.Int("chunkkb", 12, "world: about this many KiB per compressed chunk")
	changeEv = flag.Duration("change", 500*time.Millisecond, "world: one chunk in view changes this often (0: never)")
	hogs     = flag.Int("hogs", 0, "world and players: the first players run through new terrain without pause, far from the others; their delays are not counted")
	series   = flag.String("series", "", "players: append one JSON line per second to this file")
)

const (
	idChunk, idKeepAlive = 0x2c, 0x2b // protocol 774
	idChat, idNoise      = 0x72, 0x35
	idUpAck, idUpAlive   = 0x0a, 0x1b
	batchChunks          = 9
	maxBatches           = 10
)

// ---------- world ----------

type chunkID struct{ x, z, v int32 }

type world struct {
	mu     sync.Mutex
	frames map[chunkID][]byte
	order  []chunkID
	ver    map[[2]int32]int32
}

// chunk builds a deterministic chunk packet; versions differ in a few places,
// as after a player placed blocks.
func (w *world) chunk(id chunkID) []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	if f, ok := w.frames[id]; ok {
		return f
	}
	r := rand.New(rand.NewPCG(*seed, uint64(uint32(id.x))<<32|uint64(uint32(id.z))))
	d := varint(idChunk)
	d = binary.BigEndian.AppendUint32(d, uint32(id.x))
	d = binary.BigEndian.AppendUint32(d, uint32(id.z))
	n := *chunkKB << 10 * 3
	for len(d) < n { // runs of a few symbols: about 3:1 after zlib
		b, k := byte(r.IntN(40)), 1+r.IntN(4)
		for range k {
			d = append(d, b)
		}
	}
	r = rand.New(rand.NewPCG(*seed+1, uint64(uint32(id.x))<<32|uint64(uint32(id.z))))
	for range id.v {
		d[16+r.IntN(len(d)-16)] ^= byte(1 + r.IntN(200))
	}
	var f []byte
	if zl.Available() {
		f, _ = mc.Pack(d)
	} else {
		f = packet(true, idChunk, d[1:])
	}
	if len(w.order) > 6000 {
		delete(w.frames, w.order[0])
		w.order = w.order[1:]
	}
	w.frames[id] = f
	w.order = append(w.order, id)
	return f
}

func (w *world) version(x, z int32) int32 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ver[[2]int32{x, z}]
}

func (w *world) change(x, z int32) {
	w.mu.Lock()
	w.ver[[2]int32{x, z}]++
	w.mu.Unlock()
}

// sendQueue is Paper's side of a connection: queueing never blocks the server.
type sendQueue struct {
	mu   sync.Mutex
	cond *sync.Cond
	q    [][]byte
	done bool
}

func (s *sendQueue) put(b ...[]byte) {
	s.mu.Lock()
	s.q = append(s.q, b...)
	s.mu.Unlock()
	s.cond.Signal()
}

func (s *sendQueue) stop() { s.mu.Lock(); s.done = true; s.mu.Unlock(); s.cond.Signal() }

func (s *sendQueue) run(c net.Conn) {
	w := bufio.NewWriterSize(c, 64<<10)
	for {
		s.mu.Lock()
		for len(s.q) == 0 && !s.done {
			s.cond.Wait()
		}
		if s.done {
			s.mu.Unlock()
			return
		}
		q := s.q
		s.q = nil
		s.mu.Unlock()
		for _, b := range q {
			if _, err := w.Write(b); err != nil {
				c.Close()
				return
			}
		}
		if w.Flush() != nil {
			c.Close()
			return
		}
	}
}

func stamp(player, seq uint32) []byte {
	b := binary.BigEndian.AppendUint32(nil, player)
	b = binary.BigEndian.AppendUint32(b, seq)
	return binary.BigEndian.AppendUint64(b, uint64(time.Now().UnixNano()))
}

func (w *world) serve(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	c.SetReadDeadline(time.Now().Add(30 * time.Second))
	readFrame := func() ([]byte, error) {
		n, _, err := mc.ReadVarInt(br)
		if err != nil || n > 1<<20 {
			return nil, errors.Join(err, errors.New("bad frame"))
		}
		b := make([]byte, n)
		_, err = io.ReadFull(br, b)
		return b, err
	}
	if _, err := readFrame(); err != nil { // handshake
		return
	}
	login, err := readFrame()
	if err != nil || len(login) < 3 {
		return
	}
	var pl int32
	if _, err := fmt.Sscanf(string(login[2:]), "live-%d.", &pl); err != nil {
		return
	}
	c.SetReadDeadline(time.Time{})
	q := &sendQueue{}
	q.cond = sync.NewCond(&q.mu)
	defer q.stop()
	go q.run(c)
	q.put(packet(false, 0x03, varint(256)), packet(true, 0x02, bytes.Repeat([]byte{'p'}, 600)),
		packet(true, 0x07, bytes.Repeat([]byte{'r'}, 20000)), packet(true, 0x03, nil), packet(true, 0x30, []byte("join game")))

	var acked atomic.Int64
	gone := make(chan struct{})
	go func() { // player -> server
		defer close(gone)
		for {
			f, err := readFrame()
			if err != nil {
				return
			}
			if len(f) >= 2 && f[1] == idUpAck {
				acked.Add(1)
			}
		}
	}()

	r := rand.New(rand.NewPCG(uint64(pl), 7))
	type pos = [2]int32
	loaded := map[pos]bool{}
	var want []chunkID
	z0 := pl * int32(*spread)
	hog := int(pl) < *hogs
	if hog {
		z0 = 1000 * (pl + 1)
	}
	var px int32
	view := func() {
		rad := int32(*radius)
		for d := int32(0); d <= rad; d++ { // near first
			for x := px - d; x <= px+d; x++ {
				for z := z0 - d; z <= z0+d; z++ {
					if p := (pos{x, z}); !loaded[p] && max(abs(x-px), abs(z-z0)) == d {
						loaded[p] = true
						want = append(want, chunkID{x, z, w.version(x, z)})
					}
				}
			}
		}
		for p := range loaded {
			if max(abs(p[0]-px), abs(p[1]-z0)) > rad+1 {
				delete(loaded, p)
			}
		}
	}
	view()
	var chunkSeq, chatSeq, kaSeq uint32
	var batches int64
	t := time.NewTicker(50 * time.Millisecond) // a server tick
	defer t.Stop()
	noise := make([]byte, 24)
	start := time.Now()
	lastStep, lastChange := start, start
	for tick := 0; ; tick++ {
		select {
		case <-gone:
			return
		case <-t.C:
		}
		if tick%5 == 0 {
			q.put(packet(true, idKeepAlive, binary.BigEndian.AppendUint64(nil, uint64(time.Now().UnixNano())&^0xFFFFF|uint64(kaSeq&0xFFFFF))))
			kaSeq++
		}
		if tick%5 == 2 {
			q.put(packet(true, idChat, append(append([]byte{'m'}, stamp(uint32(pl), chatSeq)...), "hello, how is the castle going?"...)))
			chatSeq++
		}
		for range 3 {
			binary.BigEndian.PutUint64(noise, r.Uint64())
			q.put(packet(true, idNoise, noise))
		}
		if hog && len(want) == 0 {
			px++
			view()
		} else if *step > 0 && time.Since(lastStep) >= *step && len(want) == 0 {
			lastStep = time.Now()
			n := int32(time.Since(start) / *step) % int32(2**pathLen)
			if n > int32(*pathLen) {
				n = int32(2**pathLen) - n
			}
			px = n
			view()
		}
		if *changeEv > 0 && time.Since(lastChange) >= *changeEv && len(want) == 0 {
			lastChange = time.Now()
			x, z := px+r.Int32N(5)-2, z0+r.Int32N(5)-2
			w.change(x, z)
			want = append(want, chunkID{x, z, w.version(x, z)})
		}
		for sent := 0; sent < 2 && len(want) > 0 && batches-acked.Load() < maxBatches; sent++ {
			n := min(batchChunks, len(want))
			for _, id := range want[:n] {
				f := w.chunk(id)
				h := sha256.Sum256(f)
				q.put(packet(true, idChat, append(append([]byte{'c'}, stamp(uint32(pl), chunkSeq)...), h[:16]...)), f)
				chunkSeq++
			}
			want = want[n:]
			batches++
			q.put(packet(true, idChat, []byte{'b', b2(len(want) == 0)}))
		}
	}
}

func b2(b bool) byte {
	if b {
		return 1
	}
	return 0
}

func abs(v int32) int32 { return max(v, -v) }

func serveWorld() error {
	w := &world{frames: map[chunkID][]byte{}, ver: map[[2]int32]int32{}}
	for x := int32(-*radius); x <= int32(*pathLen+*radius) && *spread == 0; x++ { // not during the measurement
		for z := int32(-*radius); z <= int32(*radius); z++ {
			w.chunk(chunkID{x, z, 0})
		}
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "fcns-loadgen world listening", ln.Addr(), "libdeflate", zl.Available())
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		c.(*net.TCPConn).SetNoDelay(true)
		go w.serve(c)
	}
}

// ---------- players ----------

const clientTimeout = 30 * time.Second // like the real client: nothing received for this long ends the session

type live struct {
	mu                       sync.Mutex
	chat, ka, chunk, join    []float64   // ms
	away                     []float64   // ms from the last packet before a loss until joined again
	last                     []time.Time // per player: that last packet; zero while all is well
	bytes, chunks            int64
	perPlayer                []int64 // chunk bytes
	sessions, lost, connErrs int
	bad                      map[string]int
	kaGap                    float64 // longest time without a Keep Alive, ms
	firstErr                 string
}

func (l *live) fault(kind, detail string) {
	l.mu.Lock()
	l.bad[kind]++
	if l.firstErr == "" {
		l.firstErr = kind + ": " + detail
	}
	l.mu.Unlock()
}

// play is one session; it returns an error if it ended before until.
func (l *live) play(pl int, until time.Time) error {
	t0 := time.Now()
	c, err := net.DialTimeout("tcp", *connect, 10*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	name := fmt.Sprintf("live-%d.", pl)
	c.Write(handshake(name))
	br := bufio.NewReaderSize(c, 64<<10)
	var wantHash []byte
	var chunkSeq, chatSeq, kaSeq uint32
	var chunkAt time.Time
	compressed, joined := false, false
	lastKA, heard := time.Time{}, time.Now()
	var chat, ka, chunk []float64
	var nb, nc, cb int64
	gap := 0.0
	flush := func() {
		l.mu.Lock()
		if pl >= *hogs { // what the others feel
			l.chat, l.ka, l.chunk = append(l.chat, chat...), append(l.ka, ka...), append(l.chunk, chunk...)
		}
		l.bytes, l.chunks = l.bytes+nb, l.chunks+nc
		l.perPlayer[pl] += cb
		l.kaGap = max(l.kaGap, gap)
		l.mu.Unlock()
		chat, ka, chunk, nb, nc, cb = chat[:0], ka[:0], chunk[:0], 0, 0, 0
	}
	defer flush()
	next := time.Now().Add(time.Second)
	since := func(ns uint64) float64 { return float64(time.Now().UnixNano()-int64(ns)) / 1e6 }
	for {
		if now := time.Now(); now.After(until) {
			return nil
		} else if now.After(next) {
			flush()
			next = now.Add(time.Second)
		}
		c.SetReadDeadline(time.Now().Add(min(clientTimeout, time.Until(until)+100*time.Millisecond)))
		n, k, err := mc.ReadVarInt(br)
		if err == nil && (n <= 0 || n > mc.MaxFrame) {
			l.fault("framing", fmt.Sprint(n))
			return errors.New("framing lost")
		}
		var body []byte
		if err == nil {
			body = make([]byte, n)
			_, err = io.ReadFull(br, body)
		}
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) && time.Now().After(until) {
				if !lastKA.IsZero() {
					gap = max(gap, float64(time.Since(lastKA).Milliseconds()))
				}
				return nil
			}
			l.mu.Lock()
			if joined {
				l.last[pl] = heard
			}
			l.mu.Unlock()
			return fmt.Errorf("after %.1fs: %w", time.Since(t0).Seconds(), err)
		}
		heard = time.Now()
		nb += int64(n + k)
		if !compressed {
			compressed = true
			continue
		}
		alive := len(body) == 10 && body[0] == 0 && body[1] == idKeepAlive // may overtake anything
		if wantHash != nil && !alive {                                     // the frame after a marker is its chunk
			h := sha256.Sum256(append(varint(n), body...))
			if !bytes.Equal(h[:16], wantHash) {
				l.fault("chunk", fmt.Sprintf("player %d chunk %d", pl, chunkSeq-1))
			}
			wantHash = nil
			nc++
			cb += int64(n)
			chunk = append(chunk, float64(time.Since(chunkAt).Microseconds())/1e3)
			continue
		}
		if body[0] != 0 || len(body) < 2 { // compressed: configuration, or a chunk without marker
			if joined {
				l.fault("stray", fmt.Sprintf("player %d: %d bytes", pl, n))
			}
			continue
		}
		id, p := body[1], body[2:]
		switch id {
		case idKeepAlive:
			v := binary.BigEndian.Uint64(p)
			if s := uint32(v & 0xFFFFF); s != kaSeq&0xFFFFF {
				l.fault("keepalive", fmt.Sprintf("player %d got %d want %d", pl, s, kaSeq))
				kaSeq = s
			}
			kaSeq++
			if !lastKA.IsZero() {
				gap = max(gap, float64(time.Since(lastKA).Milliseconds()))
			}
			lastKA = time.Now()
			ka = append(ka, max(0, since(v&^0xFFFFF)))
			c.Write(frame(append([]byte{0, idUpAlive}, p...)))
		case idChat:
			if p[0] == 'b' {
				c.Write(frame([]byte{0, idUpAck}))
				if p[1] == 1 && !joined {
					joined = true
					l.mu.Lock()
					l.join = append(l.join, float64(time.Since(t0).Milliseconds()))
					if x := l.last[pl]; !x.IsZero() {
						l.away, l.last[pl] = append(l.away, float64(time.Since(x).Milliseconds())), time.Time{}
					}
					l.mu.Unlock()
				}
				continue
			}
			who, seq, at := binary.BigEndian.Uint32(p[1:]), binary.BigEndian.Uint32(p[5:]), binary.BigEndian.Uint64(p[9:])
			if int(who) != pl {
				l.fault("session", fmt.Sprintf("player %d got a packet of %d", pl, who))
			}
			if p[0] == 'c' {
				if seq != chunkSeq {
					l.fault("order", fmt.Sprintf("player %d chunk %d want %d", pl, seq, chunkSeq))
				}
				chunkSeq = seq + 1
				wantHash, chunkAt = append([]byte(nil), p[17:33]...), time.Unix(0, int64(at))
			} else {
				if seq != chatSeq {
					l.fault("order", fmt.Sprintf("player %d chat %d want %d", pl, seq, chatSeq))
				}
				chatSeq = seq + 1
				chat = append(chat, since(at))
			}
		}
	}
}

func quant(v []float64) map[string]float64 {
	if len(v) == 0 {
		return nil
	}
	v = slices.Sorted(slices.Values(v))
	q := func(p float64) float64 { return math.Round(v[int(p*float64(len(v)-1))]*10) / 10 }
	return map[string]float64{"n": float64(len(v)), "p50": q(.5), "p95": q(.95), "p99": q(.99), "max": q(1)}
}

func runPlayers() error {
	l := &live{bad: map[string]int{}, perPlayer: make([]int64, *players), last: make([]time.Time, *players)}
	start := time.Now()
	end := start.Add(time.Duration(*secs * float64(time.Second)))
	var online atomic.Int64
	stop := make(chan struct{})
	if *series != "" {
		f, err := os.OpenFile(*series, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		defer f.Close()
		go func() {
			var nChat, nKA, nChunk int
			var nBytes int64
			for t := time.NewTicker(time.Second); ; {
				select {
				case <-stop:
					return
				case <-t.C:
				}
				l.mu.Lock()
				b, _ := json.Marshal(map[string]any{"t": math.Round(time.Since(start).Seconds()), "online": online.Load(), "bytes": l.bytes - nBytes,
					"chat": quant(l.chat[nChat:]), "ka": quant(l.ka[nKA:]), "chunk": quant(l.chunk[nChunk:]), "lost": l.lost, "bad": len(l.bad)})
				nChat, nKA, nChunk, nBytes = len(l.chat), len(l.ka), len(l.chunk), l.bytes
				l.mu.Unlock()
				f.Write(append(b, '\n'))
			}
		}()
	}
	var wg sync.WaitGroup
	for pl := range *players {
		wg.Go(func() {
			from := start.Add(time.Duration(pl) * *stagger)
			life := end.Sub(from) / time.Duration(*lives)
			for i := 0; i < *lives; {
				time.Sleep(time.Until(from.Add(time.Duration(i) * life)))
				until := from.Add(time.Duration(i+1) * life)
				if i < *lives-1 {
					until = until.Add(-200 * time.Millisecond)
				}
				l.mu.Lock()
				l.sessions++
				l.mu.Unlock()
				online.Add(1)
				err := l.play(pl, until)
				online.Add(-1)
				if err != nil {
					l.mu.Lock()
					l.lost++
					if l.firstErr == "" {
						l.firstErr = fmt.Sprintf("player %d %s", pl, strings.ReplaceAll(err.Error(), *connect, "gateway"))
					}
					l.mu.Unlock()
					if *retry && time.Now().Before(until.Add(-time.Second)) {
						time.Sleep(500 * time.Millisecond)
						continue
					}
				}
				i++
			}
		})
	}
	wg.Wait()
	close(stop)
	l.mu.Lock()
	defer l.mu.Unlock()
	sum, sq := 0.0, 0.0
	for _, b := range l.perPlayer {
		sum += float64(b)
		sq += float64(b) * float64(b)
	}
	jain := 0.0
	if sq > 0 {
		jain = math.Round(sum*sum/(sq*float64(*players))*1e4) / 1e4
	}
	out, _ := json.Marshal(map[string]any{"players": *players, "secs": math.Round(time.Since(start).Seconds()*10) / 10, "sessions": l.sessions,
		"lost": l.lost, "bad": l.bad, "firstErr": l.firstErr, "bytes": l.bytes, "chunks": l.chunks, "jain": jain, "kaGapMs": l.kaGap,
		"chat": quant(l.chat), "ka": quant(l.ka), "chunk": quant(l.chunk), "join": quant(l.join), "away": quant(l.away)})
	fmt.Println(string(out))
	if l.lost > 0 || len(l.bad) > 0 {
		return errors.New("sessions lost or data wrong")
	}
	return nil
}
