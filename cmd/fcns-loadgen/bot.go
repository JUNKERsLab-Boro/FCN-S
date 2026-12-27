package main

// Role bot: real Minecraft 1.21.11 (protocol 774) players against a real server in offline mode.
//
// They need creative mode and operator rights (the test server's ops.json): each flies at y=200
// along a line and back (exploration), builds with /setblock and /fill, and times the answer to
// a /tellraw every second (chat). Every play packet is hashed in order into -seq NAME-LIFE.seq
// for comparison with what the server sent (benchmarks/f9a9/wanagg.py).

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"fcns/internal/zl"
)

var (
	seqDir    = flag.String("seq", "", "bot: directory for the packet sequences")
	botPrefix = flag.String("name", "bot", "bot: player name prefix")
	chain     = flag.Bool("chain", false, "bot: for long runs: instead of every packet, write the running hash of every 1000 to -seq NAME-LIFE.chain (benchmarks/f9a10/tee.py does the same)")
	reach     = flag.Float64("reach", 160, "bot: how far from the start to fly (blocks)")
)

type botLife struct {
	Name      string    `json:"name"`
	Life      int       `json:"life"`
	Start     float64   `json:"start"` // seconds after the run began
	Secs      float64   `json:"secs"`
	Spawn     *float64  `json:"spawn"` // seconds after connecting
	T100      *float64  `json:"t100"`  // seconds until that many chunks were there
	T250      *float64  `json:"t250"`
	Bytes     int64     `json:"bytes"`
	Chunks    int       `json:"chunks"`
	Blocks    int       `json:"blocks"` // block change packets
	Teleports int       `json:"teleports"`
	Chat      []float64 `json:"chat"` // round trips, s
	ChatLost  int       `json:"chatLost"`
	KaTimes   []float64 `json:"kaTimes"`
	Ended     string    `json:"ended"` // empty: stayed until the end
	seq       [][2]string
	links     *os.File // -chain
	sum       [32]byte
	counted   int
	first     time.Time
}

func readVarint(b *bytes.Reader) int { v, _ := binary.ReadUvarint(b); return int(int32(v)) }

func mcString(s string) []byte { return append(varint(len(s)), s...) }

// notServers are the play packets whose place or content is not Paper's when they arrive: Keep Alive
// and Ping (may overtake) and what the proxy in front writes itself.
var notServers = map[int]bool{0x2b: true, 0x3b: true, 0x0e: true, 0x10: true, 0x54: true, 0x20: true}

func (r *botLife) link(id int, pkt []byte) {
	if notServers[id] || r.links == nil {
		return
	}
	r.sum = sha256.Sum256(append(r.sum[:], pkt...))
	if r.counted++; r.counted%1000 == 0 {
		fmt.Fprintf(r.links, "%x\n", r.sum[:6])
	}
}

func playBot(i, life int, run0, until time.Time) *botLife {
	r := &botLife{Name: fmt.Sprintf("%s%d", *botPrefix, i), Life: life, Start: time.Since(run0).Seconds()}
	t0 := time.Now()
	defer func() { r.Secs = time.Since(t0).Seconds() }()
	c, err := net.DialTimeout("tcp", *connect, 10*time.Second)
	if err != nil {
		r.Ended = err.Error()
		return r
	}
	defer c.Close()
	if *chain && *seqDir != "" {
		if r.links, err = os.Create(fmt.Sprintf("%s/%s-%d.chain", *seqDir, r.Name, life)); err != nil {
			r.Ended = err.Error()
			return r
		}
		defer r.links.Close()
	}
	threshold, state := -1, "login"
	var wmu sync.Mutex
	send := func(id int, fields ...[]byte) {
		body := append(varint(id), bytes.Join(fields, nil)...)
		if threshold >= 0 { // everything we send is small: never compressed
			body = append([]byte{0}, body...)
			if len(body) > threshold {
				panic("bot: packet needs compression")
			}
		}
		wmu.Lock()
		c.Write(frame(body))
		wmu.Unlock()
	}
	host, port, _ := net.SplitHostPort(*connect)
	var pn uint16
	fmt.Sscan(port, &pn)
	send(0, varint(774), mcString(host), binary.BigEndian.AppendUint16(nil, pn), varint(2))
	send(0, mcString(r.Name), make([]byte, 16))

	var mu sync.Mutex // pos, asked
	var x, y, z float64
	var x0 float64
	asked := map[string]time.Time{}
	stop := make(chan struct{})
	defer close(stop)
	act := func() { // the player's own ticks, once in the world
		t := time.NewTicker(50 * time.Millisecond)
		defer t.Stop()
		cmd := func(s string) { send(0x06, mcString(s)) }
		cmd("tp @s ~ 200 ~")
		dir := 1.0
		for n := 0; ; n++ {
			select {
			case <-stop:
				return
			case <-t.C:
			}
			if n < 40 { // let the first teleports settle
				continue
			}
			mu.Lock()
			if n == 40 {
				x0 = x
			}
			x += dir * .4 // 8 blocks/s
			if math.Abs(x-x0) > *reach {
				dir = math.Copysign(1, x0-x)
			}
			p := binary.BigEndian.AppendUint64(nil, math.Float64bits(x))
			p = binary.BigEndian.AppendUint64(p, math.Float64bits(y))
			p = binary.BigEndian.AppendUint64(p, math.Float64bits(z))
			mu.Unlock()
			send(0x1d, p, []byte{0})
			send(0x0c) // tick end
			switch n % 20 {
			case 0:
				k := fmt.Sprintf("f9a9-%d-%d-%d", i, life, n)
				mu.Lock()
				asked[k] = time.Now()
				mu.Unlock()
				cmd(`tellraw @s "` + k + `"`)
			case 5, 15:
				cmd(fmt.Sprintf("setblock ~ ~%d ~%d stone", -3-n/20%4, i%5))
			case 10:
				if n%100 == 10 {
					cmd(fmt.Sprintf("fill ~-3 ~-8 ~-3 ~3 ~-8 ~3 %s", []string{"oak_planks", "glass", "bricks", "air"}[n/100%4]))
				}
			}
		}
	}

	br := bufio.NewReaderSize(c, 256<<10)
	for {
		c.SetReadDeadline(until)
		n, err := binary.ReadUvarint(br)
		var raw []byte
		if err == nil {
			raw = make([]byte, n)
			_, err = io.ReadFull(br, raw)
		}
		if err != nil {
			if !errors.Is(err, os.ErrDeadlineExceeded) || time.Now().Before(until) {
				r.Ended = "read: " + err.Error()
			}
			break
		}
		pkt := raw
		if threshold >= 0 {
			b := bytes.NewReader(raw)
			dl := readVarint(b)
			pkt = raw[len(raw)-b.Len():]
			if dl > 0 {
				if pkt, err = zl.Inflate(pkt, dl); err != nil {
					r.Ended = "corrupt: " + err.Error()
					break
				}
			}
		}
		b := bytes.NewReader(pkt)
		id := readVarint(b)
		rest := pkt[len(pkt)-b.Len():]
		if r.Ended != "" {
			break
		}
		switch state {
		case "login":
			switch id {
			case 0:
				r.Ended = "refused: " + string(rest[:min(len(rest), 200)])
			case 2:
				send(3)
				state = "config"
				send(0, mcString("en_us"), []byte{8}, varint(0), []byte{1, 0x7f}, varint(1), []byte{0, 1}, varint(0))
			case 3:
				threshold = readVarint(b)
			case 4:
				send(2, varint(readVarint(b)), []byte{0})
			}
		case "config":
			switch id {
			case 2:
				r.Ended = "refused: " + string(rest[:min(len(rest), 200)])
			case 3:
				send(3)
				state = "play"
			case 4, 5:
				send(id, rest)
			case 0x0e:
				send(7, rest)
			}
		case "play":
			now := time.Since(t0).Seconds()
			if r.first.IsZero() {
				r.first = time.Now()
				r.Spawn = &now
				send(0x2b) // player loaded
			}
			r.Bytes += int64(len(pkt))
			if *chain {
				r.link(id, pkt)
			} else {
				h := sha256.Sum256(pkt)
				r.seq = append(r.seq, [2]string{hex.EncodeToString(h[:6]), fmt.Sprintf("%#x", id)})
			}
			switch id {
			case 0x2b:
				r.KaTimes = append(r.KaTimes, time.Since(run0).Seconds())
				send(0x1b, rest)
			case 0x3b:
				send(0x2c, rest)
			case 0x0b:
				send(0x0a, binary.BigEndian.AppendUint32(nil, math.Float32bits(64)))
			case 0x2c:
				r.Chunks++
				if r.Chunks == 100 {
					r.T100 = &now
				}
				if r.Chunks == 250 {
					r.T250 = &now
				}
			case 0x08, 0x52:
				r.Blocks++
			case 0x20:
				r.Ended = "kicked: " + string(rest[:min(len(rest), 200)])
			case 0x74:
				send(0x0f)
				state = "config"
			case 0x46: // teleport
				tid := readVarint(b)
				var v [6]float64
				var angles [2]float32
				var flags uint32
				binary.Read(b, binary.BigEndian, &v)
				binary.Read(b, binary.BigEndian, &angles)
				binary.Read(b, binary.BigEndian, &flags)
				mu.Lock()
				for j, p := range []*float64{&x, &y, &z} {
					if flags>>j&1 != 0 {
						*p += v[j]
					} else {
						*p = v[j]
					}
				}
				mu.Unlock()
				send(0, varint(tid))
				if r.Teleports++; r.Teleports == 1 {
					go act()
				}
			case 0x77:
				if s := string(rest); strings.Contains(s, "f9a9-") {
					mu.Lock()
					for k, at := range asked {
						if strings.Contains(s, k) {
							r.Chat = append(r.Chat, time.Since(at).Seconds())
							delete(asked, k)
						}
					}
					mu.Unlock()
				}
			}
		}
	}
	mu.Lock()
	for _, at := range asked {
		if time.Since(at) > 2*time.Second { // the last ones may be on their way
			r.ChatLost++
		}
	}
	mu.Unlock()
	return r
}

func runBots() error {
	run0 := time.Now()
	span := time.Duration(*secs * float64(time.Second))
	end := run0.Add(span)
	var wg sync.WaitGroup
	var out sync.Mutex
	for i := range *players {
		wg.Go(func() {
			time.Sleep(time.Duration(i) * *stagger)
			for life := 0; time.Now().Before(end.Add(-time.Second)); life++ {
				until := end
				if life < *lives-1 {
					until = run0.Add(span * time.Duration(life+1) / time.Duration(*lives))
				}
				r := playBot(i, life, run0, until)
				b, _ := json.Marshal(r)
				if *seqDir != "" && !*chain {
					s, _ := json.Marshal(r.seq)
					os.WriteFile(fmt.Sprintf("%s/%s-%d.seq", *seqDir, r.Name, life), s, 0o644)
				}
				out.Lock()
				fmt.Println(string(b))
				out.Unlock()
				time.Sleep(time.Second)
			}
		})
	}
	wg.Wait()
	return nil
}
