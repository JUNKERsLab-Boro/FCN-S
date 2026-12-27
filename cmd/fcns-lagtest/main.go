// fcns-lagtest reproduces a slow, lossy player line without a real
// Minecraft server: "paper" plays the server (a join burst of chunk frames,
// then a Keep Alive every second that the player must echo within 30 s),
// "player" plays the client. Put the player behind a shaped link and run the
// gateway and origin in between to see how long Keep Alives take.
//
//	fcns-lagtest paper  -listen 127.0.0.1:25610 -chunks 2300 -secs 120
//	fcns-lagtest player -gateway 127.0.0.1:25587 -secs 120
package main

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"sort"
	"sync"
	"time"

	"fcns/internal/mc"
)

func varint(v int) []byte {
	var b []byte
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

func frame(id int, payload []byte) []byte {
	body := append(varint(id), payload...)
	return append(varint(len(body)), body...)
}

func handshake() []byte {
	f := varint(774)
	f = append(append(f, varint(9)...), "localhost"...)
	f = append(f, 0x63, 0xdd)
	f = append(f, varint(2)...)
	return frame(0, f)
}

func readFrame(r *bufio.Reader) ([]byte, error) {
	l, err := binary.ReadUvarint(r)
	if err != nil {
		return nil, err
	}
	b := make([]byte, l)
	_, err = io.ReadFull(r, b)
	return b, err
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: fcns-lagtest paper|player [flags]")
		os.Exit(2)
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:25610", "paper: address")
	gw := fs.String("gateway", "127.0.0.1:25587", "player: gateway address")
	chunks := fs.Int("chunks", 2300, "paper: chunk frames in the join burst")
	size := fs.Int("size", 5600, "paper: bytes per chunk frame")
	secs := fs.Int("secs", 120, "seconds to run")
	burst := fs.Int("burst", 350000, "paper: join burst rate in bytes per second (a real server paces chunks; 0: as fast as possible)")
	frames := fs.String("frames", "", "replay: file of concatenated Minecraft frames (clientbound, compressed protocol)")
	mutate := fs.Int("mutate", 3, "replay: bytes changed in each chunk on the mutated passes")
	buf := fs.Int("buf", 8<<20, "midbox: bytes buffered per direction")
	passes := fs.Int("passes", 5, "replay/drain: sessions")
	hsFile := fs.String("hs", "", "extract: the client's first frame (handshake)")
	inFile := fs.String("in", "", "extract: recorded server->client stream")
	outFile := fs.String("out", "", "extract: output file of chunk frames")
	fs.Parse(os.Args[2:])
	switch os.Args[1] {
	case "paper":
		paper(*listen, *chunks, *size, *secs, *burst)
	case "player":
		player(*gw, *secs)
	case "extract": // cut the chunk frames out of a recorded server->client stream
		extract(*hsFile, *inFile, *outFile)
	case "replay": // server side of a replay: -frames file, -mutate N (bytes changed per chunk), -pass names the pass
		replay(*listen, *frames, *mutate, *passes)
	case "midbox": // a proxy with big buffers, standing in for Gate and nginx: -listen, -target, -buf
		midbox(*listen, *gw, *buf)
	case "drain": // client side of a replay: read everything, print the volume, repeat
		drain(*gw, *passes)
	}
}

func paper(addr string, chunks, size, secs, burst int) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		panic(err)
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			r := bufio.NewReader(c)
			if _, err := readFrame(r); err != nil { // handshake
				return
			}
			readFrame(r) // login start
			var wmu sync.Mutex
			send := func(b []byte) error { wmu.Lock(); defer wmu.Unlock(); _, err := c.Write(b); return err }
			send(frame(2, make([]byte, 40)))  // login success
			send(frame(3, nil))               // finish configuration (774: 0x03)
			send(frame(0x30, []byte("join"))) // join game
			sent := map[uint64]time.Time{}
			var smu sync.Mutex
			var rtts []float64
			kicked := false
			go func() { // echoes
				for {
					f, err := readFrame(r)
					if err != nil {
						return
					}
					if len(f) >= 9 && f[0] == 0x1a {
						id := binary.BigEndian.Uint64(f[1:9])
						smu.Lock()
						if t, ok := sent[id]; ok {
							rtts = append(rtts, time.Since(t).Seconds())
							delete(sent, id)
						}
						smu.Unlock()
					}
				}
			}()
			rng := rand.New(rand.NewSource(time.Now().UnixNano()))
			go func() { // the join burst, as fast as the stream takes it
				for i := 0; i < chunks; i++ {
					p := make([]byte, size)
					rng.Read(p)
					binary.BigEndian.PutUint32(p, uint32(i))
					if send(frame(0x2c, p)) != nil {
						return
					}
					if burst > 0 {
						time.Sleep(time.Duration(float64(size) / float64(burst) * float64(time.Second)))
					}
				}
			}()
			start := time.Now()
			for id := uint64(1); time.Since(start) < time.Duration(secs)*time.Second; id++ {
				time.Sleep(time.Second)
				smu.Lock()
				sent[id] = time.Now()
				// the real server disconnects a client that has not echoed in 30 s
				for _, t := range sent {
					if time.Since(t) > 30*time.Second {
						kicked = true
					}
				}
				smu.Unlock()
				if kicked {
					fmt.Printf("RESULT kicked after %.0fs (keep alive unanswered for 30 s)\n", time.Since(start).Seconds())
					return
				}
				send(frame(0x2b, binary.BigEndian.AppendUint64(nil, id)))
				send(frame(0x2e, make([]byte, 120))) // movement-like traffic
			}
			time.Sleep(3 * time.Second)
			smu.Lock()
			defer smu.Unlock()
			sort.Float64s(rtts)
			q := func(x float64) float64 {
				if len(rtts) == 0 {
					return -1
				}
				return rtts[int(float64(len(rtts)-1)*x)]
			}
			fmt.Printf("RESULT survived %ds echoes=%d keepalive_rtt p50=%.2fs p95=%.2fs max=%.2fs unanswered=%d\n", secs, len(rtts), q(.5), q(.95), q(1), len(sent))
		}()
	}
}

func player(gw string, secs int) {
	c, err := net.Dial("tcp", gw)
	if err != nil {
		panic(err)
	}
	defer c.Close()
	c.Write(handshake())
	c.Write(frame(0, []byte("lab")))
	r := bufio.NewReaderSize(c, 64<<10)
	start := time.Now()
	var chunkBytes, chunksN int
	var lastChunk time.Time
	var kas int
	go func() {
		for range time.Tick(5 * time.Second) {
			fmt.Printf("player t=%.0fs chunks=%d keepalives=%d\n", time.Since(start).Seconds(), chunksN, kas)
		}
	}()
	deadline := time.Now().Add(time.Duration(secs+10) * time.Second)
	c.SetReadDeadline(deadline)
	for {
		f, err := readFrame(r)
		if err != nil {
			fmt.Printf("player: read ended after %.1fs: %v\n", time.Since(start).Seconds(), err)
			break
		}
		switch f[0] {
		case 0x2c:
			chunkBytes += len(f)
			chunksN++
			lastChunk = time.Now()
		case 0x3b: // a probe Ping from the gateway (774): answer with the Pong
			if len(f) == 5 {
				pong := append([]byte{0x2c}, f[1:5]...)
				c.Write(append(varint(len(pong)), pong...))
			}
		case 0x2b:
			kas++
			echo := append([]byte{0x1a}, f[1:9]...)
			c.Write(append(varint(len(echo)), echo...))
		}
	}
	fmt.Printf("PLAYER chunks=%d bytes=%d last_chunk_after=%.1fs\n", chunksN, chunkBytes, lastChunk.Sub(start).Seconds())
}

// ---------- replay: real chunk frames through the real gateway and origin ----------

func cframe(id int, payload []byte) []byte { // compressed protocol, below the threshold
	body := append(varint(id), payload...)
	if len(body) >= 256 {
		f, err := mc.Pack(body)
		if err != nil {
			panic(err)
		}
		return f
	}
	inner := append([]byte{0}, body...)
	return append(varint(len(inner)), inner...)
}

func splitFrames(b []byte) [][]byte {
	var out [][]byte
	for len(b) > 0 {
		l, n := binary.Uvarint(b)
		if n <= 0 || n+int(l) > len(b) {
			break
		}
		out = append(out, b[:n+int(l)])
		b = b[n+int(l):]
	}
	return out
}

// replay serves "passes" sessions from the recorded frames: pass 1 and 2
// identical, then mutated copies (a few bytes of each packet changed, as
// when a chunk is edited), mutated again, then the same as the last.
func replay(addr, file string, mutate, passes int) {
	raw, err := os.ReadFile(file)
	if err != nil {
		panic(err)
	}
	orig := splitFrames(raw)
	rng := rand.New(rand.NewSource(1))
	mut := func(in [][]byte) [][]byte {
		out := make([][]byte, len(in))
		for i, f := range in {
			pkt, ok := mc.Unpack(f)
			if !ok {
				out[i] = f
				continue
			}
			q := append([]byte(nil), pkt...)
			for k := 0; k < mutate; k++ {
				q[16+rng.Intn(len(q)-16)] ^= byte(1 + rng.Intn(255))
			}
			g, err := mc.Pack(q)
			if err != nil {
				panic(err)
			}
			out[i] = g
		}
		return out
	}
	versions := [][][]byte{orig, orig}
	for i := 2; i < passes; i++ { // changed, same, changed, same, ...
		if i%2 == 0 {
			versions = append(versions, mut(versions[i-1]))
		} else {
			versions = append(versions, versions[i-1])
		}
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		panic(err)
	}
	for n := 0; ; n++ {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		v := versions[min(n, len(versions)-1)]
		go func() {
			defer c.Close()
			r := bufio.NewReader(c)
			readFrame(r)
			readFrame(r)
			var out bytes.Buffer
			out.Write(append(varint(len(append(varint(3), varint(256)...))), append(varint(3), varint(256)...)...))
			out.Write(cframe(2, make([]byte, 40)))
			out.Write(cframe(3, nil))
			out.Write(cframe(0x30, []byte("join")))
			c.Write(out.Bytes())
			for _, f := range v {
				if _, err := c.Write(f); err != nil {
					return
				}
			}
			c.(*net.TCPConn).CloseWrite()
			io.Copy(io.Discard, r)
		}()
	}
}

func drain(gw string, passes int) {
	for i := 1; i <= passes; i++ {
		c, err := net.Dial("tcp", gw)
		if err != nil {
			panic(err)
		}
		c.Write(handshake())
		c.Write(frame(0, []byte("lab")))
		t := time.Now()
		n, _ := io.Copy(io.Discard, c)
		c.Close()
		fmt.Printf("DRAIN pass=%d bytes=%d secs=%.2f\n", i, n, time.Since(t).Seconds())
		time.Sleep(300 * time.Millisecond)
	}
}

var _ = zlib.NewReader

// midbox relays between two connections with up to buf bytes held in user space per
// direction, the way a proxy that reads eagerly does (Gate, nginx plus their socket buffers).
func midbox(listen, target string, buf int) {
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		panic(err)
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			t, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				return
			}
			pipe := func(dst, src net.Conn) {
				q := make(chan []byte, buf/(32<<10)+1)
				go func() {
					defer close(q)
					for {
						b := make([]byte, 32<<10)
						n, err := src.Read(b)
						if n > 0 {
							q <- b[:n]
						}
						if err != nil {
							return
						}
					}
				}()
				for b := range q {
					if _, err := dst.Write(b); err != nil {
						break
					}
				}
				dst.Close()
				src.Close()
			}
			go pipe(t, c)
			pipe(c, t)
		}()
	}
}

// extract reads a recorded server->client stream (a tee of a real login and
// join) and writes only its chunk frames, as the replay mode wants them.
func extract(hsFile, inFile, outFile string) {
	hs, err := os.ReadFile(hsFile)
	if err != nil {
		panic(err)
	}
	raw, err := os.ReadFile(inFile)
	if err != nil {
		panic(err)
	}
	t := mc.NewTracker(hs)
	var out []byte
	n := 0
	for _, f := range splitFrames(raw) {
		if t.Frame(f) {
			out = append(out, f...)
			n++
		}
	}
	if t.Off() {
		fmt.Println("tracker off:", t.Reason)
	}
	if err := os.WriteFile(outFile, out, 0o644); err != nil {
		panic(err)
	}
	fmt.Printf("extract: %d chunk frames, %d bytes\n", n, len(out))
}
