package wire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math/rand"
	"net"
	"testing"
	"time"
)

func TestBatchRoundTrip(t *testing.T) {
	var k1, k2 [32]byte
	k1[0], k2[0] = 1, 2
	b := binary.BigEndian.AppendUint64(nil, 41)
	b = AppendRawItem(b, []byte("abc"))
	b = AppendRefItem(b, k1, 5000)
	b = AppendRawItem(b, []byte("d"))
	b = AppendRefItem(b, k2, 7)
	items, err := ParseBatch(b, 1<<21)
	if err != nil || len(items) != 4 {
		t.Fatal(items, err)
	}
	if string(items[0].Data) != "abc" || !items[1].Ref || items[1].Seq != 41 || items[1].Key != k1 || items[1].N != 5000 ||
		string(items[2].Data) != "d" || items[3].Seq != 42 || items[3].N != 7 {
		t.Fatalf("%+v", items)
	}
}

func TestBatchMalformedRejected(t *testing.T) {
	var k [32]byte
	hdr := binary.BigEndian.AppendUint64(nil, 1)
	cases := map[string][]byte{
		"short header":   {1, 2, 3},
		"no items":       hdr,
		"unknown kind":   append(append([]byte{}, hdr...), 9, 1, 'x'),
		"empty raw":      append(append([]byte{}, hdr...), ItemRaw, 0),
		"raw too long":   append(append([]byte{}, hdr...), ItemRaw, 10, 'x'),
		"raw huge len":   append(append([]byte{}, hdr...), ItemRaw, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01),
		"bad varint":     append(append([]byte{}, hdr...), ItemRaw, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff),
		"ref truncated":  append(append([]byte{}, hdr...), ItemRef, 1, 2, 3),
		"ref no length":  append(append(append([]byte{}, hdr...), ItemRef), k[:]...),
		"ref zero len":   AppendRefItem(append([]byte{}, hdr...), k, 0),
		"ref over limit": AppendRefItem(append([]byte{}, hdr...), k, 1<<21+1),
	}
	for name, p := range cases {
		if _, err := ParseBatch(p, 1<<21); !errors.Is(err, ErrProtocol) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Random input never panics and never yields an item outside the payload.
func TestBatchRandomInput(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for i := 0; i < 200000; i++ {
		p := make([]byte, r.Intn(80))
		r.Read(p)
		if r.Intn(2) == 0 && len(p) > 8 {
			p[8] = byte(1 + r.Intn(2))
		}
		items, err := ParseBatch(p, 1<<21)
		for _, it := range items {
			if it.Ref && (it.N <= 0 || it.N > 1<<21) {
				t.Fatalf("bad ref %+v", it)
			}
			if !it.Ref && (len(it.Data) == 0 || !bytes.Contains(p, it.Data)) {
				t.Fatalf("bad raw item")
			}
		}
		_ = err
	}
}

func FuzzParseBatch(f *testing.F) {
	f.Add(AppendRawItem(binary.BigEndian.AppendUint64(nil, 1), []byte("x")))
	f.Fuzz(func(t *testing.T, p []byte) { ParseBatch(p, 1<<21) })
}

// A version-1 peer is refused during the handshake.
func TestOldVersionRefused(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	go func() {
		h := append([]byte("FCNS"), 0, 1) // version 1
		h = append(h, make([]byte, 32+16)...)
		a.Write(h)
	}()
	_, _, err := ServerHandshake(b, []byte("0123456789abcdef"), time.Second)
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("v1 peer: %v", err)
	}
}

// Messages over the limit are refused before allocating.
func TestOversizedLengthRefused(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	go func() { a.Write([]byte{TRaw, 0xff, 0xff, 0xff, 0xff}) }()
	if _, _, err := NewReader(b, []byte("k")).Next(); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("4 GiB length: %v", err)
	}
}
