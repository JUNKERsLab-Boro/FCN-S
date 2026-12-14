package zl

import (
	"bytes"
	"compress/zlib"
	"math/rand"
	"testing"
)

func TestInflateExactLength(t *testing.T) {
	raw := bytes.Repeat([]byte("chunk"), 500)
	var z bytes.Buffer
	w := zlib.NewWriter(&z)
	w.Write(raw)
	w.Close()
	got, err := Inflate(z.Bytes(), len(raw))
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("inflate: %v", err)
	}
	if _, err := Inflate(z.Bytes(), len(raw)-1); err == nil {
		t.Fatal("longer-than-announced stream accepted")
	}
	if _, err := Inflate(z.Bytes(), len(raw)+1); err == nil {
		t.Fatal("shorter-than-announced stream accepted")
	}
	if _, err := Inflate([]byte("not zlib"), 8); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestCompressRoundTrip(t *testing.T) {
	if !Available() {
		t.Skip("built without the libdeflate tag")
	}
	r := rand.New(rand.NewSource(1))
	for i := 0; i < 50; i++ {
		raw := make([]byte, 1+r.Intn(60000))
		for j := range raw {
			raw[j] = byte(r.Intn(1 + r.Intn(20)))
		}
		c, err := Compress(raw)
		if err != nil {
			t.Fatal(err)
		}
		c2, _ := Compress(raw)
		if !bytes.Equal(c, c2) {
			t.Fatal("compression is not deterministic")
		}
		got, err := Inflate(c, len(raw))
		if err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("round trip %d: %v", i, err)
		}
	}
}
