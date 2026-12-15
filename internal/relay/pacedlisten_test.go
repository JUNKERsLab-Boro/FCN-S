package relay

import (
	"encoding/binary"
	"net"
	"testing"
	"time"
)

// countProbes joins through addr, answers the gateway's probe Pings and returns how many arrived.
func countProbes(t *testing.T, addr string) int {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write(append(handshake(774, 2), frame(append(varint(0), "login start"...))...))
	buf, tmp, pings := []byte{}, make([]byte, 4096), 0
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		n, err := c.Read(tmp)
		buf = append(buf, tmp[:n]...)
		for {
			l, k := binary.Uvarint(buf)
			if k <= 0 || k+int(l) > len(buf) {
				break
			}
			body := buf[k : k+int(l)]
			buf = buf[k+int(l):]
			if len(body) == 6 && body[0] == 0 && body[1] == 59 && isProbeID(binary.BigEndian.Uint32(body[2:])) {
				pings++
				c.Write(pongFrame(44, 256, binary.BigEndian.Uint32(body[2:])))
			}
		}
		if err != nil {
			return pings
		}
	}
}

// With pacing off on the main listener, only connections to the paced listener are probed.
func TestPacedListenerOnly(t *testing.T) {
	r := newRig(t)
	r.stopGateway()
	pl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.gwPaced = pl
	r.startGateway()
	script := serverScript{keepalives: true, pause: 1800 * time.Millisecond, chunks: [][3]int{{0, 0, 1}, {1, 0, 1}}, after: [][3]int{{0, 1, 1}}}
	r.srv.setScript(script)
	if n := countProbes(t, r.gwLn.Addr().String()); n != 0 {
		t.Fatalf("main listener probed the player %d times", n)
	}
	r.srv.setScript(script)
	if n := countProbes(t, pl.Addr().String()); n == 0 {
		t.Fatal("paced listener sent no probes")
	}
}
