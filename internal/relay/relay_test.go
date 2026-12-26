package relay

import (
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"fcns/internal/mc"
	"fcns/internal/store"
	"fcns/internal/transport"
	"fcns/internal/wire"
)

var testPSK = []byte("0123456789abcdef-test-key")

// ---------- Minecraft frames ----------

func varint(v int) []byte {
	var b []byte
	u := uint32(v)
	for {
		if u < 0x80 {
			return append(b, byte(u))
		}
		b = append(b, byte(u)|0x80)
		u >>= 7
	}
}

func frame(body []byte) []byte { return append(varint(len(body)), body...) }

// packet builds a frame for id+fields; compressed after Set Compression.
func packet(compressed bool, id int, fields []byte) []byte {
	data := append(varint(id), fields...)
	if !compressed {
		return frame(data)
	}
	if len(data) < 256 {
		return frame(append(varint(0), data...))
	}
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	zw.Write(data)
	zw.Close()
	return frame(append(varint(len(data)), z.Bytes()...))
}

func handshake(proto, next int) []byte {
	f := varint(proto)
	f = append(append(f, varint(9)...), "localhost"...)
	f = append(f, 0x63, 0xdd)
	f = append(f, varint(next)...)
	return frame(append(varint(0), f...))
}

// chunkFields: deterministic chunk payload for (x, z, version)
func chunkFields(x, z, version int) []byte {
	r := rand.New(rand.NewSource(int64(x*1000003 + z*31 + version*7)))
	b := binary.BigEndian.AppendUint32(nil, uint32(x))
	b = binary.BigEndian.AppendUint32(b, uint32(z))
	// compressible but not trivial, a few KB, like real section data
	for i := 0; i < 3000; i++ {
		b = append(b, byte(r.Intn(8)))
	}
	return b
}

// chunkFieldsTail: a chunk whose body depends on (x, z) except for the last
// bytes, which depend on version (like lighting at the end of a real packet).
func chunkFieldsTail(x, z, version int) []byte {
	r := rand.New(rand.NewSource(int64(x*1000003 + z*31)))
	b := binary.BigEndian.AppendUint32(nil, uint32(x))
	b = binary.BigEndian.AppendUint32(b, uint32(z))
	body := make([]byte, 5000)
	r.Read(body)
	b = append(b, body...)
	rt := rand.New(rand.NewSource(int64(version)*7919 + int64(x) + int64(z)*131))
	tail := make([]byte, 600)
	rt.Read(tail)
	return append(b, tail...)
}

// chunkFieldsEarly: a 40 KB structured chunk where a few bytes near the start
// depend on version (the compressed bytes then differ almost throughout).
func chunkFieldsEarly(x, z, version int) []byte {
	r := rand.New(rand.NewSource(int64(x*1000003 + z*31)))
	b := binary.BigEndian.AppendUint32(nil, uint32(x))
	b = binary.BigEndian.AppendUint32(b, uint32(z))
	for i := 0; i < 40000; i++ {
		b = append(b, byte(r.Intn(1+r.Intn(12))))
	}
	rv := rand.New(rand.NewSource(int64(version)*104729 + int64(x)*7 + int64(z)))
	for i := 200; i < 230; i++ {
		b[i] = byte(rv.Intn(256))
	}
	return b
}

// serverScript is what the fake Paper sends: login, configuration, play.
type serverScript struct {
	loginExtra  int // size of a large Login Success (properties)
	configExtra int // size of a large configuration packet (registry data)
	chunks      [][3]int
	tail        []byte        // raw bytes after play packets (garbage test)
	delta       bool          // chunks are mostly incompressible with a version-dependent tail (delta tests)
	keepalives  bool          // a play Keep Alive (774: 0x2b) after every chunk
	pause       time.Duration // how long to wait before the after chunks (default 200 ms)
	after       [][3]int      // chunks sent in the same connection 200 ms after the rest (STORED has arrived by then)
	early       bool          // chunks differ between versions near the start, and are compressed like Paper does (libdeflate 6)
}

func (s serverScript) chunkBytes(list [][3]int) []byte {
	var out []byte
	for _, c := range list {
		switch {
		case s.early:
			f, err := mc.Pack(append(varint(0x2c), chunkFieldsEarly(c[0], c[1], c[2])...))
			if err != nil {
				panic(err)
			}
			out = append(out, f...)
		case s.delta:
			out = append(out, packet(true, 0x2c, chunkFieldsTail(c[0], c[1], c[2]))...)
		default:
			out = append(out, packet(true, 0x2c, chunkFields(c[0], c[1], c[2]))...)
		}
		out = append(out, packet(true, 0x26, []byte("light/keepalive"))...)
		if s.keepalives {
			out = append(out, packet(true, 0x2b, binary.BigEndian.AppendUint64(nil, uint64(c[0]*1000+c[1])))...)
		}
	}
	return out
}

// parts: what the server sends at once, and what it sends 200 ms later (the
// chunks in after, then tail) on the same connection.
func (s serverScript) parts() (first, second []byte) {
	first = append(first, packet(false, 0x03, varint(256))...) // Set Compression
	first = append(first, packet(true, 0x02, bytes.Repeat([]byte{'p'}, 40+s.loginExtra))...)
	first = append(first, packet(true, 0x07, bytes.Repeat([]byte{'r'}, 100+s.configExtra))...) // registry data
	first = append(first, packet(true, 0x03, nil)...)                                          // Finish Configuration
	first = append(first, packet(true, 0x30, []byte("join game"))...)
	first = append(first, s.chunkBytes(s.chunks)...)
	second = append(s.chunkBytes(s.after), s.tail...)
	return first, second
}

func (s serverScript) bytes() []byte {
	a, b := s.parts()
	return append(a, b...)
}

// fakeServer accepts connections; for each it reads the client's bytes into
// got, and sends script.bytes() after the handshake arrived, then closes.
type fakeServer struct {
	ln     net.Listener
	mu     sync.Mutex
	script serverScript
	pick   func(got []byte) serverScript // if set: by what the client sent first
	got    [][]byte
}

func newFakeServer(t *testing.T) *fakeServer {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeServer{ln: ln}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				s.mu.Lock()
				out := s.script.bytes()
				s.mu.Unlock()
				buf := make([]byte, 4096)
				var got []byte
				c.SetReadDeadline(time.Now().Add(5 * time.Second))
				for len(got) < 10 {
					n, err := c.Read(buf)
					got = append(got, buf[:n]...)
					if err != nil {
						break
					}
				}
				s.mu.Lock()
				sc := s.script
				if s.pick != nil {
					sc = s.pick(got)
					out = sc.bytes()
				}
				s.mu.Unlock()
				if first, second := sc.parts(); len(sc.after) > 0 { // keep the connection open and send more later
					c.Write(first)
					time.Sleep(max(sc.pause, 200*time.Millisecond))
					c.Write(second)
				} else {
					c.Write(out)
				}
				c.(*net.TCPConn).CloseWrite()
				rest, _ := io.ReadAll(c)
				got = append(got, rest...)
				s.mu.Lock()
				s.got = append(s.got, got)
				s.mu.Unlock()
			}()
		}
	}()
	return s
}

func (s *fakeServer) setScript(sc serverScript) { s.mu.Lock(); s.script = sc; s.mu.Unlock() }

// ---------- harness ----------

type rig struct {
	t            *testing.T
	srv          *fakeServer
	origin       *Origin
	originLn     net.Listener
	gw           *Gateway
	gwLn         net.Listener
	store        *store.Pack
	cacheDir     string
	knownF       string
	queueMax     int // gateway QueueMax for the next startGateway
	gwVer, orVer int // tunnel version caps for the next start (0: newest)
	gwAuto       bool
	gwPaced      net.Listener
	gwRate       int64 // gateway DownlinkRate for the next startGateway
	prio         bool  // use the priority connection (set before starting)
	prioDelay    time.Duration
	prioLn       net.Listener
	quicServer   *transport.Server // used by startOrigin / startGateway if set
	quicClient   *transport.Client
	lineage      *Lineage // for the next startOrigin
}

// twoTCP and wantsControl give the control stream its own TCP connection, so that
// tests can cut either of the two.
type twoTCP struct {
	transport.TCP
	ctl   string
	delay time.Duration // before the control stream opens
}

type twoTCPConn struct {
	net.Conn
	d *twoTCP
}

func (d *twoTCP) Dial(hs func(net.Conn) error) (net.Conn, error) {
	c, err := d.TCP.Dial(hs)
	if err != nil {
		return nil, err
	}
	return twoTCPConn{c, d}, nil
}

func (c twoTCPConn) OpenControl() (net.Conn, error) {
	time.Sleep(c.d.delay)
	return net.Dial("tcp", c.d.ctl)
}

type wantsControl struct{ net.Listener }

type wantsControlConn struct{ net.Conn }

func (wantsControlConn) WantsControl() bool { return true }

func (l wantsControl) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	return wantsControlConn{c}, err
}

func storeCfg(dir string) store.Config {
	return store.Config{Dir: dir, MaxBytes: 64 << 20, MinFreeBytes: 1, SegmentBytes: 4 << 20, MaxObject: 1 << 20,
		FreeSpace: func(string) (int64, error) { return 1 << 40, nil }}
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, srv: newFakeServer(t), cacheDir: filepath.Join(t.TempDir(), "cache"), knownF: filepath.Join(t.TempDir(), "known.fcsk")}
	r.srv.setScript(serverScript{chunks: [][3]int{{0, 0, 1}, {1, 0, 1}, {0, 1, 1}, {1, 1, 1}}})
	r.startOrigin()
	r.startGateway()
	t.Cleanup(func() { r.stopGateway(); r.stopOrigin() })
	return r
}

func (r *rig) startOrigin() {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		r.t.Fatal(err)
	}
	if r.originLn != nil { // reuse the address
		ln.Close()
		if ln, err = net.Listen("tcp", r.originLn.Addr().String()); err != nil {
			r.t.Fatal(err)
		}
	}
	r.originLn = ln
	r.origin = &Origin{Target: r.srv.ln.Addr().String(), PSK: testPSK, Known: LoadKnown(r.knownF, 100000), MaxVersion: r.orVer, Lineage: r.lineage}
	r.lineage = nil
	if r.prio {
		if r.prioLn, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			r.t.Fatal(err)
		}
		r.origin.ControlListener = r.prioLn
		r.t.Cleanup(func() { r.prioLn.Close() })
	}
	if r.quicServer != nil {
		r.origin.AltListener, r.origin.ControlListener = r.quicServer.Sessions(), r.quicServer.Control()
	}
	if r.prio {
		go r.origin.Serve(wantsControl{ln})
		return
	}
	go r.origin.Serve(ln)
}

func (r *rig) stopOrigin() {
	if r.origin != nil {
		r.origin.Close(2 * time.Second)
		r.origin = nil
	}
}

func (r *rig) startGateway() {
	st, err := store.OpenPack(storeCfg(r.cacheDir))
	if err != nil {
		r.t.Fatal(err)
	}
	ep, err := LoadEpoch(r.cacheDir)
	if err != nil {
		r.t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		r.t.Fatal(err)
	}
	r.store, r.gwLn = st, ln
	r.gw = &Gateway{OriginAddr: r.originLn.Addr().String(), PSK: testPSK, Store: st, Epoch: ep, QueueMax: r.queueMax, MaxVersion: r.gwVer, DownlinkRate: r.gwRate, DownlinkAuto: r.gwAuto, PacedListener: r.gwPaced}
	if r.quicClient != nil {
		r.gw.Dialer = r.quicClient
	}
	if r.prio {
		r.gw.Dialer = &twoTCP{transport.TCP{Addr: r.originLn.Addr().String()}, r.prioLn.Addr().String(), r.prioDelay}
	}
	go r.gw.Serve(ln)
}

func (r *rig) stopGateway() {
	if r.gw != nil {
		r.gw.Close(2 * time.Second)
		r.store.Close()
		r.gw = nil
	}
}

// session connects a client, sends the handshake and extra bytes, reads all.
func (r *rig) session(proto, next int, extra []byte) []byte {
	r.t.Helper()
	c, err := net.Dial("tcp", r.gwLn.Addr().String())
	if err != nil {
		r.t.Fatal(err)
	}
	defer c.Close()
	c.Write(append(handshake(proto, next), extra...))
	c.(*net.TCPConn).CloseWrite()
	c.SetReadDeadline(time.Now().Add(40 * time.Second))
	got, err := io.ReadAll(c)
	if err != nil {
		r.t.Fatalf("client read: %v", err)
	}
	return got
}

func (r *rig) expect() []byte { r.srv.mu.Lock(); defer r.srv.mu.Unlock(); return r.srv.script.bytes() }

func (r *rig) login() []byte { return r.session(774, 2, frame(append(varint(0), "login start"...))) }

func (r *rig) mustExact(got []byte) {
	r.t.Helper()
	if want := r.expect(); !bytes.Equal(got, want) {
		r.t.Fatalf("client received %d bytes, server sent %d (differ)", len(got), len(want))
	}
}

// ---------- tests ----------

func TestRelayByteExactAndReferences(t *testing.T) {
	r := newRig(t)
	r.mustExact(r.login())
	if r.origin.Stats.Refs.Load() != 0 || r.origin.Stats.Datas.Load() != 4 {
		t.Fatalf("first login: refs %d datas %d", r.origin.Stats.Refs.Load(), r.origin.Stats.Datas.Load())
	}
	time.Sleep(50 * time.Millisecond) // STORED messages reach the origin
	r.mustExact(r.login())
	if r.origin.Stats.Refs.Load() != 4 || r.gw.Stats.RefHits.Load() != 4 || r.gw.Stats.RefMisses.Load() != 0 {
		t.Fatalf("second login: refs %d hits %d misses %d", r.origin.Stats.Refs.Load(), r.gw.Stats.RefHits.Load(), r.gw.Stats.RefMisses.Load())
	}
	// client -> server bytes arrive unchanged
	r.srv.mu.Lock()
	defer r.srv.mu.Unlock()
	want := append(handshake(774, 2), frame(append(varint(0), "login start"...))...)
	for i, g := range r.srv.got {
		if !bytes.Equal(g, want) {
			t.Fatalf("session %d: server got %d bytes, client sent %d", i, len(g), len(want))
		}
	}
}

// The gateway restarts with its disk cache: references still hit.
func TestGatewayRestartKeepsCache(t *testing.T) {
	r := newRig(t)
	r.mustExact(r.login())
	time.Sleep(50 * time.Millisecond)
	r.stopGateway()
	r.startGateway()
	r.mustExact(r.login())
	if r.gw.Stats.RefHits.Load() != 4 || r.gw.Stats.RefMisses.Load() != 0 {
		t.Fatalf("after gateway restart: hits %d misses %d", r.gw.Stats.RefHits.Load(), r.gw.Stats.RefMisses.Load())
	}
}

// Both sides restart: the origin reloads what the gateway confirmed.
func TestBothRestartKeepReferences(t *testing.T) {
	r := newRig(t)
	r.mustExact(r.login())
	time.Sleep(50 * time.Millisecond)
	r.stopGateway()
	r.stopOrigin()
	r.startOrigin() // same address as before
	r.startGateway()
	r.mustExact(r.login())
	if r.origin.Stats.Refs.Load() != 4 || r.gw.Stats.RefHits.Load() != 4 {
		t.Fatalf("after both restarts: refs %d hits %d", r.origin.Stats.Refs.Load(), r.gw.Stats.RefHits.Load())
	}
}

// Objects gone from the gateway's cache: WANT, DATA, exact bytes.
func TestMissingObjectsAreFetched(t *testing.T) {
	r := newRig(t)
	r.mustExact(r.login())
	time.Sleep(50 * time.Millisecond)
	for _, c := range r.expect() {
		_ = c
	}
	// delete every cached object behind the origin's back
	sc := serverScript{chunks: [][3]int{{0, 0, 1}, {1, 0, 1}, {0, 1, 1}, {1, 1, 1}}}
	for _, k := range chunkKeys(sc) {
		r.store.Delete(k)
	}
	r.mustExact(r.login())
	if r.gw.Stats.RefMisses.Load() != 4 || r.origin.Stats.Wants.Load() != 4 {
		t.Fatalf("misses %d wants %d", r.gw.Stats.RefMisses.Load(), r.origin.Stats.Wants.Load())
	}
	time.Sleep(50 * time.Millisecond)
	r.mustExact(r.login()) // re-stored by the DATA answers
	if r.gw.Stats.RefHits.Load() != 4 {
		t.Fatalf("hits after refetch %d", r.gw.Stats.RefHits.Load())
	}
}

func chunkKeys(sc serverScript) []store.Key {
	var ks []store.Key
	for _, c := range sc.chunks {
		ks = append(ks, sha256.Sum256(packet(true, 0x2c, chunkFields(c[0], c[1], c[2]))))
	}
	return ks
}

// Corrupt cache files: the gateway detects it, fetches, never sends bad bytes.
func TestCorruptCacheNeverSent(t *testing.T) {
	r := newRig(t)
	r.mustExact(r.login())
	time.Sleep(50 * time.Millisecond)
	r.stopGateway()
	segs, _ := filepath.Glob(filepath.Join(r.cacheDir, "packs", "*.pack"))
	for _, s := range segs {
		b, _ := os.ReadFile(s)
		for i := 200; i < len(b); i += 997 {
			b[i] ^= 0x55
		}
		os.WriteFile(s, b, 0o600)
	}
	r.startGateway()
	r.mustExact(r.login())
	if r.gw.Stats.RefMisses.Load() == 0 {
		t.Fatal("corruption not noticed")
	}
}

// A new gateway cache (new epoch): the origin forgets, sends DATA, no WANTs.
func TestNewCacheEpochResetsKnown(t *testing.T) {
	r := newRig(t)
	r.mustExact(r.login())
	time.Sleep(50 * time.Millisecond)
	r.stopGateway()
	r.cacheDir = filepath.Join(t.TempDir(), "fresh-cache")
	r.startGateway()
	before := r.origin.Stats.Datas.Load()
	r.mustExact(r.login())
	if r.origin.Stats.Datas.Load()-before != 4 || r.origin.Stats.Wants.Load() != 0 {
		t.Fatalf("datas %d wants %d", r.origin.Stats.Datas.Load()-before, r.origin.Stats.Wants.Load())
	}
}

// Login and configuration packets are never cached, however large.
func TestLoginAndConfigNeverCached(t *testing.T) {
	r := newRig(t)
	r.srv.setScript(serverScript{loginExtra: 5000, configExtra: 20000, chunks: [][3]int{{5, 5, 1}}})
	r.mustExact(r.login())
	if d := r.origin.Stats.Datas.Load(); d != 1 {
		t.Fatalf("%d frames cached, want only the chunk", d)
	}
	login := packet(true, 0x02, bytes.Repeat([]byte{'p'}, 40+5000))
	if r.store.Has(sha256.Sum256(login)) {
		t.Fatal("Login Success is in the cache")
	}
}

func TestStatusAndOtherVersionsPassThrough(t *testing.T) {
	r := newRig(t)
	got := r.session(774, 1, nil) // status ping
	r.mustExact(got)
	got = r.session(777, 2, nil) // a protocol version the tracker does not know (773 and others are supported since multi-version)
	r.mustExact(got)
	if r.origin.Stats.Datas.Load() != 0 || r.origin.Stats.PassthroughConns.Load() != 2 {
		t.Fatalf("datas %d passthrough %d", r.origin.Stats.Datas.Load(), r.origin.Stats.PassthroughConns.Load())
	}
}

// Garbage after valid packets: the rest is relayed unchanged.
func TestUnparsableStreamRelayedUnchanged(t *testing.T) {
	r := newRig(t)
	r.srv.setScript(serverScript{chunks: [][3]int{{0, 0, 1}}, tail: []byte{0xff, 0xff, 0xff, 0xff, 0x01, 'x', 'y'}})
	r.mustExact(r.login())
}

// A changed chunk (same coordinates, new content) is never served stale.
func TestChunkUpdateNotStale(t *testing.T) {
	r := newRig(t)
	r.mustExact(r.login())
	time.Sleep(50 * time.Millisecond)
	r.srv.setScript(serverScript{chunks: [][3]int{{0, 0, 2}, {1, 0, 1}, {0, 1, 1}, {1, 1, 1}}})
	r.mustExact(r.login())
	if r.origin.Stats.Refs.Load() != 3 {
		t.Fatalf("refs %d, want 3 (the changed chunk goes in full)", r.origin.Stats.Refs.Load())
	}
}

func TestWrongKeyRejected(t *testing.T) {
	r := newRig(t)
	st, _ := store.OpenPack(storeCfg(filepath.Join(t.TempDir(), "c2")))
	defer st.Close()
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	bad := &Gateway{OriginAddr: r.originLn.Addr().String(), PSK: []byte("another-key-of-16+ bytes"), Store: st}
	go bad.Serve(ln)
	defer bad.Close(time.Second)
	c, _ := net.Dial("tcp", ln.Addr().String())
	defer c.Close()
	c.Write(handshake(774, 2))
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, _ := io.ReadAll(c)
	if len(got) != 0 {
		t.Fatal("data relayed with a wrong key")
	}
	if r.origin.Stats.Errors.Load() == 0 && bad.Stats.Errors.Load() == 0 {
		t.Fatal("no handshake failure recorded")
	}
}

// A peer that connects and says nothing is dropped after HandshakeMax.
func TestHandshakeStallDropped(t *testing.T) {
	r := newRig(t)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	o := &Origin{Target: r.srv.ln.Addr().String(), PSK: testPSK, Handshake: 300 * time.Millisecond}
	go o.Serve(ln)
	defer o.Close(time.Second)
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	start := time.Now()
	io.ReadAll(c)
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("stalled peer kept for %v", d)
	}
}

func TestConnectionLimit(t *testing.T) {
	r := newRig(t)
	r.stopGateway() // replaced by one with a limit of 1
	st, _ := store.OpenPack(storeCfg(r.cacheDir))
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	ep, _ := LoadEpoch(r.cacheDir)
	r.store, r.gwLn = st, ln
	r.gw = &Gateway{OriginAddr: r.originLn.Addr().String(), PSK: testPSK, Store: st, Epoch: ep, MaxConns: 1}
	go r.gw.Serve(ln)
	hold, _ := net.Dial("tcp", ln.Addr().String()) // occupies the only slot (no handshake sent)
	defer hold.Close()
	time.Sleep(100 * time.Millisecond)
	c, _ := net.Dial("tcp", ln.Addr().String())
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if n, _ := c.Read(make([]byte, 1)); n != 0 {
		t.Fatal("second connection served")
	}
	if r.gw.Stats.Rejected.Load() == 0 {
		t.Fatal("no rejection counted")
	}
}

// A tampered tunnel message fails authentication.
func TestTamperedMessageRejected(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	key := []byte("k")
	w := wire.NewWriter(a, key)
	go func() {
		var buf bytes.Buffer
		ww := wire.NewWriter(&buf, key)
		ww.Send(wire.TRaw, []byte("hello"))
		m := buf.Bytes()
		m[6] ^= 1 // flip a payload bit
		a.Write(m)
		_ = w
	}()
	rd := wire.NewReader(b, key)
	if _, _, err := rd.Next(); err != wire.ErrAuth {
		t.Fatalf("tampered message: %v", err)
	}
}

// Many concurrent sessions: all byte-exact (run with -race).
func TestConcurrentSessions(t *testing.T) {
	r := newRig(t)
	var wg sync.WaitGroup
	errc := make(chan string, 16)
	want := r.expect()
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := net.Dial("tcp", r.gwLn.Addr().String())
			if err != nil {
				errc <- err.Error()
				return
			}
			defer c.Close()
			c.Write(append(handshake(774, 2), frame([]byte{0, 'x'})...))
			c.(*net.TCPConn).CloseWrite()
			c.SetReadDeadline(time.Now().Add(10 * time.Second))
			got, _ := io.ReadAll(c)
			if !bytes.Equal(got, want) {
				errc <- "mismatch"
			}
		}()
	}
	wg.Wait()
	close(errc)
	for e := range errc {
		t.Fatal(e)
	}
}

// A client that connects and closes without a handshake must not hold the
// origin's server side until the idle timeout.
func TestClientWithoutHandshake(t *testing.T) {
	r := newRig(t)
	c, err := net.Dial("tcp", r.gwLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	c.Close()
	start := time.Now()
	r.stopGateway()
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("gateway shutdown took %v", d)
	}
}
