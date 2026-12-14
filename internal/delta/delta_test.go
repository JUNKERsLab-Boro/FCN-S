package delta

import (
	"bytes"
	"math/rand"
	"testing"
)

func randBytes(r *rand.Rand, n int) []byte {
	b := make([]byte, n)
	r.Read(b)
	return b
}

func roundtrip(t *testing.T, base, target []byte) []byte {
	t.Helper()
	d := Encode(base, target)
	got, err := Apply(base, d, len(target)+1)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !bytes.Equal(got, target) {
		t.Fatalf("mismatch: base %d target %d", len(base), len(target))
	}
	return d
}

func TestIdenticalIsTiny(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	b := randBytes(r, 30000)
	d := roundtrip(t, b, b)
	if len(d) > 16 {
		t.Fatalf("identical delta %d bytes", len(d))
	}
}

func TestTailChange(t *testing.T) { // lighting data sits at the end of a chunk packet
	r := rand.New(rand.NewSource(2))
	b := randBytes(r, 20000)
	tg := append(append([]byte(nil), b[:17000]...), randBytes(r, 3500)...)
	d := roundtrip(t, b, tg)
	if len(d) > 3500+40 {
		t.Fatalf("tail change delta %d", len(d))
	}
}

func TestScatteredEdits(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	b := randBytes(r, 40000)
	tg := append([]byte(nil), b...)
	for i := 0; i < 20; i++ {
		tg[r.Intn(len(tg))] ^= 0xff
	}
	d := roundtrip(t, b, tg)
	if len(d) > 1500 {
		t.Fatalf("scattered delta %d", len(d))
	}
}

func TestInsertDelete(t *testing.T) {
	r := rand.New(rand.NewSource(4))
	b := randBytes(r, 10000)
	tg := append(append(append([]byte(nil), b[:3000]...), randBytes(r, 50)...), b[3200:]...)
	d := roundtrip(t, b, tg)
	if len(d) > 200 {
		t.Fatalf("insert/delete delta %d", len(d))
	}
}

func TestUnrelatedAndTiny(t *testing.T) {
	r := rand.New(rand.NewSource(5))
	roundtrip(t, randBytes(r, 5000), randBytes(r, 5000))
	roundtrip(t, nil, randBytes(r, 100))
	roundtrip(t, randBytes(r, 100), nil)
	roundtrip(t, randBytes(r, 5), randBytes(r, 5))
	roundtrip(t, nil, nil)
}

func TestRepetitiveContent(t *testing.T) {
	b := bytes.Repeat([]byte{0, 0, 0, 0, 1}, 5000)
	tg := bytes.Repeat([]byte{0, 0, 0, 0, 1}, 4000)
	tg = append(tg, bytes.Repeat([]byte{7}, 500)...)
	roundtrip(t, b, tg)
}

func TestRandomRoundtrips(t *testing.T) {
	r := rand.New(rand.NewSource(6))
	for i := 0; i < 400; i++ {
		b := randBytes(r, r.Intn(6000))
		tg := append([]byte(nil), b...)
		for k := r.Intn(6); k > 0 && len(tg) > 0; k-- {
			switch r.Intn(3) {
			case 0:
				tg[r.Intn(len(tg))] = byte(r.Intn(256))
			case 1:
				p := r.Intn(len(tg))
				tg = append(tg[:p], append(randBytes(r, r.Intn(40)), tg[p:]...)...)
			case 2:
				p := r.Intn(len(tg))
				q := p + r.Intn(len(tg)-p)
				tg = append(tg[:p], tg[q:]...)
			}
		}
		roundtrip(t, b, tg)
	}
}

func TestApplyRejectsDamage(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	b := randBytes(r, 3000)
	tg := append(append([]byte(nil), b[:2000]...), randBytes(r, 300)...)
	d := Encode(b, tg)
	if _, err := Apply(b[:2999], d, 1<<20); err == nil {
		t.Fatal("wrong base length accepted")
	}
	if _, err := Apply(b, d, 100); err == nil {
		t.Fatal("over maxOut accepted")
	}
	for i := 0; i < 2000; i++ { // random corruption must never panic or overrun
		c := append([]byte(nil), d...)
		c[r.Intn(len(c))] ^= byte(1 + r.Intn(255))
		if got, err := Apply(b, c, 4000); err == nil && len(got) > 4000 {
			t.Fatal("oversize result")
		}
	}
	for i := 0; i < len(d); i += 7 { // truncation
		Apply(b, d[:i], 4000)
	}
}

func FuzzApply(f *testing.F) {
	base := bytes.Repeat([]byte("abcdefgh"), 100)
	f.Add(Encode(base, append(base[:400:400], []byte("xyz")...)))
	f.Fuzz(func(t *testing.T, d []byte) {
		out, err := Apply(base, d, 5000)
		if err == nil && len(out) > 5000 {
			t.Fatal("oversize")
		}
	})
}

func BenchmarkEncode30k(b *testing.B) {
	r := rand.New(rand.NewSource(8))
	base := randBytes(r, 30000)
	tg := append(append([]byte(nil), base[:26000]...), randBytes(r, 4000)...)
	b.SetBytes(int64(len(tg)))
	for i := 0; i < b.N; i++ {
		Encode(base, tg)
	}
}
