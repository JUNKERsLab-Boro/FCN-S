package wire

import (
	"net"
	"testing"
	"time"
)

func TestVersionNegotiation(t *testing.T) {
	psk := []byte("0123456789abcdef")
	for _, c := range []struct{ gw, or, want int }{{3, 3, 3}, {3, 2, 2}, {2, 3, 2}, {2, 2, 2}} {
		a, b := net.Pipe()
		type res struct {
			k   Keys
			err error
		}
		ch := make(chan res, 1)
		go func() {
			k, _, err := ServerHandshakeV(b, psk, time.Second, c.or)
			ch <- res{k, err}
		}()
		gk, err := ClientHandshakeV(a, psk, [16]byte{1}, time.Second, c.gw)
		if err != nil {
			t.Fatalf("%v: client: %v", c, err)
		}
		r := <-ch
		if r.err != nil {
			t.Fatalf("%v: server: %v", c, r.err)
		}
		if gk.Version != c.want || r.k.Version != c.want {
			t.Fatalf("%v: versions %d/%d", c, gk.Version, r.k.Version)
		}
		// a message goes through with the negotiated keys
		w, rd := NewWriter(a, gk.Send), NewReader(b, r.k.Recv)
		go w.Send(TRaw, []byte("hello"))
		typ, p, err := rd.Next()
		if err != nil || typ != TRaw || string(p) != "hello" {
			t.Fatalf("%v: message: %v %v %q", c, err, typ, p)
		}
		a.Close()
		b.Close()
	}
}

func TestShortRefBatch(t *testing.T) {
	var k [32]byte
	k[0] = 9
	b := []byte{0, 0, 0, 0, 0, 0, 0, 5} // first seq 5
	b = AppendRawItem(b, []byte("abc"))
	b = AppendShortRefItem(b, L1Slots-1, [4]byte{1, 2, 3, 4})
	b = AppendRefItem(b, k, 700)
	b = AppendShortRefItem(b, 0, [4]byte{})
	items, err := ParseBatchV(b, 1<<20, 3)
	if err != nil || len(items) != 4 {
		t.Fatalf("%v %d", err, len(items))
	}
	if !items[1].Short || items[1].Slot != L1Slots-1 || items[1].Seq != 5 || items[1].Tag != [4]byte{1, 2, 3, 4} {
		t.Fatalf("%+v", items[1])
	}
	if items[2].Short || items[2].Seq != 6 || items[2].N != 700 || items[2].Key != k {
		t.Fatalf("%+v", items[2])
	}
	if !items[3].Short || items[3].Seq != 7 || items[3].Slot != 0 {
		t.Fatalf("%+v", items[3])
	}
	if _, err := ParseBatchV(b, 1<<20, 2); err == nil {
		t.Fatal("short ref accepted on a v2 tunnel")
	}
	bad := append([]byte{0, 0, 0, 0, 0, 0, 0, 1}, AppendShortRefItem(nil, L1Slots, [4]byte{})...)
	if _, err := ParseBatchV(bad, 1<<20, 3); err == nil {
		t.Fatal("slot out of range accepted")
	}
}

func TestDeltaPayload(t *testing.T) {
	var k, base [32]byte
	k[1], base[2] = 1, 2
	h := append(DeltaHeader(77, k, base, DeltaPacket), 1, 2, 3)
	seq, k2, b2, mode, d, err := ParseDelta(h)
	if err != nil || seq != 77 || k2 != k || b2 != base || mode != DeltaPacket || len(d) != 3 {
		t.Fatalf("%v %d", err, seq)
	}
	if _, _, _, _, _, err := ParseDelta(h[:72]); err == nil {
		t.Fatal("short payload accepted")
	}
	h[72] = 9
	if _, _, _, _, _, err := ParseDelta(h); err == nil {
		t.Fatal("unknown mode accepted")
	}
}

func TestPrioItem(t *testing.T) {
	b := []byte{0, 0, 0, 0, 0, 0, 0, 1}
	b = AppendRawItem(b, []byte("x"))
	b = AppendPrioItem(b, []byte("keepalive"))
	items, err := ParseBatchV(b, 1<<20, 3)
	if err != nil || len(items) != 2 || items[0].Prio || !items[1].Prio || string(items[1].Data) != "keepalive" {
		t.Fatalf("%v %+v", err, items)
	}
	if _, err := ParseBatchV(b, 1<<20, 2); err == nil {
		t.Fatal("prio item accepted on a v2 tunnel")
	}
	if _, err := ParseBatchV(append(b[:len(b):len(b)], ItemPrio, 5, 1), 1<<20, 3); err == nil {
		t.Fatal("truncated prio item accepted")
	}
}

func TestProbePayload(t *testing.T) {
	for _, th := range []int{-1, 0, 256} {
		a, b, c, err := ParseProbe(ProbePayload(59, 44, th))
		if err != nil || a != 59 || b != 44 || c != th {
			t.Fatalf("%d %d %d %v", a, b, c, err)
		}
	}
	if _, _, _, err := ParseProbe([]byte{59, 44, 0}); err == nil {
		t.Fatal("short probe accepted")
	}
	if _, _, _, err := ParseProbe(append(ProbePayload(59, 44, 1), 0)); err == nil {
		t.Fatal("long probe accepted")
	}
}
