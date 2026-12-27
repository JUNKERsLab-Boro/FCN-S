// Command fcns-loadgen drives fcns-gateway/fcns-origin with Minecraft-shaped
// traffic, without Minecraft (synthetic). Two roles:
//
//	fcns-loadgen -role server -listen 127.0.0.1:25610 -areas 20 -chunks 400
//	    a fake server: for each connection, after the client's handshake it
//	    sends Set Compression, Login Success, configuration, Finish
//	    Configuration and then the chunk packets of one area (zlib-compressed,
//	    ~5 KB each) plus small packets, and closes. The area is chosen by the
//	    client's login name, so sessions can revisit areas.
//	fcns-loadgen -role client -connect 127.0.0.1:25587 -sessions 60 -parallel 4 -areas 20 -chunks 400
//	    runs sessions (session i asks for area i % areas), checks that every
//	    byte received equals what the server sent (same generator), prints
//	    one JSON line with timing.
//
// Players that stay connected: -role world / -role players, see live.go.
// Real Minecraft players: -role bot, see bot.go.
package main

import (
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"sort"
	"strconv"
	"sync"
	"time"
)

var (
	role     = flag.String("role", "", "server, client, world, players or bot")
	listen   = flag.String("listen", "127.0.0.1:25610", "server: listen address")
	connect  = flag.String("connect", "127.0.0.1:25587", "client: gateway address")
	areas    = flag.Int("areas", 20, "distinct areas")
	chunks   = flag.Int("chunks", 400, "chunk packets per area")
	sessions = flag.Int("sessions", 60, "client: sessions")
	parallel = flag.Int("parallel", 4, "client: concurrent sessions")
	seed     = flag.Uint64("seed", 1, "generator seed")
)

func varint(v int) []byte {
	var b []byte
	u := uint32(v)
	for u >= 0x80 {
		b = append(b, byte(u)|0x80)
		u >>= 7
	}
	return append(b, byte(u))
}

func frame(body []byte) []byte { return append(varint(len(body)), body...) }

func packet(compressed bool, id int, fields []byte) []byte {
	data := append(varint(id), fields...)
	if !compressed {
		return frame(data)
	}
	if len(data) < 256 {
		return frame(append(varint(0), data...))
	}
	var z bytes.Buffer
	zw, _ := zlib.NewWriterLevel(&z, 6)
	zw.Write(data)
	zw.Close()
	return frame(append(varint(len(data)), z.Bytes()...))
}

// area returns the server->client stream for one area (cached per area).
var (
	amu   sync.Mutex
	cache = map[int][]byte{}
)

func area(a int) []byte {
	amu.Lock()
	defer amu.Unlock()
	if b, ok := cache[a]; ok {
		return b
	}
	var out []byte
	out = append(out, packet(false, 0x03, varint(256))...)
	out = append(out, packet(true, 0x02, bytes.Repeat([]byte{'p'}, 600))...)
	out = append(out, packet(true, 0x07, bytes.Repeat([]byte{'r'}, 20000))...)
	out = append(out, packet(true, 0x03, nil)...)
	out = append(out, packet(true, 0x30, []byte("join game"))...)
	for c := 0; c < *chunks; c++ {
		r := rand.New(rand.NewPCG(*seed, uint64(a)<<32|uint64(c)))
		f := binary.BigEndian.AppendUint32(nil, uint32(a))
		f = binary.BigEndian.AppendUint32(f, uint32(c))
		for i := 0; i < 9000; i++ { // ~5 KB after zlib, like real chunk packets
			f = append(f, byte(r.IntN(24)))
		}
		out = append(out, packet(true, 0x2c, f)...)
		out = append(out, packet(true, 0x26, []byte("light/keepalive"))...)
	}
	cache[a] = out
	return out
}

func handshake(name string) []byte {
	f := varint(774)
	f = append(append(f, varint(9)...), "localhost"...)
	f = append(f, 0x63, 0xdd, 2)
	hs := frame(append(varint(0), f...))
	return append(hs, frame(append([]byte{0, byte(len(name))}, name...))...)
}

func serve() error {
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	// build every area before accepting: generation (~20 ms per area,
	// serialized) must not count against whichever relay is measured first
	for a := 0; a < *areas; a++ {
		area(a)
	}
	fmt.Fprintln(os.Stderr, "fcns-loadgen server listening", ln.Addr())
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer c.Close()
			c.SetReadDeadline(time.Now().Add(30 * time.Second))
			buf := make([]byte, 512)
			got := []byte{}
			for !bytes.Contains(got, []byte("area-")) || bytes.IndexByte(got[bytes.Index(got, []byte("area-")):], '.') < 0 {
				n, err := c.Read(buf)
				got = append(got, buf[:n]...)
				if err != nil || len(got) > 4096 {
					return
				}
			}
			i := bytes.Index(got, []byte("area-")) + 5
			j := bytes.IndexByte(got[i:], '.')
			a, err := strconv.Atoi(string(got[i : i+j]))
			if err != nil {
				return
			}
			c.Write(area(a % *areas))
			c.(*net.TCPConn).CloseWrite()
			io.Copy(io.Discard, c)
		}()
	}
}

type result struct {
	Sessions, Parallel, Areas, Chunks int
	Bytes                             int64
	Seconds                           float64
	P50ms, P95ms, MaxMs               float64
	FirstP50ms, FirstMaxMs            float64 // dial to the first byte
	Mismatches, Errors                int
}

func client() error {
	var mu sync.Mutex
	var lat, firsts []time.Duration
	res := result{Sessions: *sessions, Parallel: *parallel, Areas: *areas, Chunks: *chunks}
	want := make([][32]byte, *areas)
	for a := range want {
		want[a] = sha256.Sum256(area(a))
	}
	sem := make(chan struct{}, *parallel)
	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < *sessions; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			t := time.Now()
			c, err := net.Dial("tcp", *connect)
			if err != nil {
				mu.Lock()
				res.Errors++
				mu.Unlock()
				return
			}
			defer c.Close()
			a := i % *areas
			c.Write(handshake(fmt.Sprintf("area-%d.", a)))
			// no half-close: a real client keeps its side open, and the
			// shaper closes both sides when one ends
			c.SetReadDeadline(time.Now().Add(120 * time.Second))
			got := make([]byte, len(area(a)))
			_, err = io.ReadFull(c, got[:1])
			first := time.Since(t)
			if err == nil {
				_, err = io.ReadFull(c, got[1:])
			}
			d := time.Since(t)
			mu.Lock()
			defer mu.Unlock()
			lat = append(lat, d)
			firsts = append(firsts, first)
			res.Bytes += int64(len(got))
			if err != nil {
				res.Errors++
			} else if sha256.Sum256(got) != want[a] {
				res.Mismatches++
			}
		}(i)
	}
	wg.Wait()
	res.Seconds = time.Since(start).Seconds()
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	if n := len(lat); n > 0 {
		ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1e3 }
		res.P50ms, res.P95ms, res.MaxMs = ms(lat[n/2]), ms(lat[(n-1)*95/100]), ms(lat[n-1])
		sort.Slice(firsts, func(i, j int) bool { return firsts[i] < firsts[j] })
		res.FirstP50ms, res.FirstMaxMs = ms(firsts[n/2]), ms(firsts[n-1])
	}
	b, _ := json.Marshal(res)
	fmt.Println(string(b))
	if res.Mismatches > 0 || res.Errors > 0 {
		return fmt.Errorf("%d mismatches, %d errors", res.Mismatches, res.Errors)
	}
	return nil
}

func main() {
	flag.Parse()
	var err error
	switch *role {
	case "server":
		err = serve()
	case "client":
		err = client()
	case "world":
		err = serveWorld()
	case "players":
		err = runPlayers()
	case "bot":
		err = runBots()
	default:
		err = fmt.Errorf("-role server|client|world|players|bot")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fcns-loadgen:", err)
		os.Exit(1)
	}
}
