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
	fs.Parse(os.Args[2:])
	switch os.Args[1] {
	case "paper":
		paper(*listen, *chunks, *size, *secs, *burst)
	case "player":
		player(*gw, *secs)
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
		case 0x2b:
			kas++
			echo := append([]byte{0x1a}, f[1:9]...)
			c.Write(append(varint(len(echo)), echo...))
		}
	}
	fmt.Printf("PLAYER chunks=%d bytes=%d last_chunk_after=%.1fs\n", chunksN, chunkBytes, lastChunk.Sub(start).Seconds())
}
