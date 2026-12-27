package relay

import (
	"crypto/sha256"
	"testing"

	"fcns/internal/delta"
	"fcns/internal/mc"
	"fcns/internal/zl"
)

func benchFrames(b *testing.B) (base, next []byte) {
	if !zl.Available() {
		b.Skip("needs the libdeflate tag")
	}
	var err error
	if base, err = mc.Pack(append(varint(0x2c), chunkFieldsEarly(3, 4, 1)...)); err != nil {
		b.Fatal(err)
	}
	if next, err = mc.Pack(append(varint(0x2c), chunkFieldsEarly(3, 4, 2)...)); err != nil {
		b.Fatal(err)
	}
	return
}

// the origin's work for a changed chunk (unpack twice, pack once to verify, diff)
func BenchmarkOriginChangedChunk(b *testing.B) {
	base, next := benchFrames(b)
	b.SetBytes(int64(len(next)))
	for i := 0; i < b.N; i++ {
		(&Origin{}).encodeChunkDelta(base, next, nil)
	}
}

// the gateway's work for the same chunk (unpack base, apply, pack, hash)
func BenchmarkGatewayRebuildChunk(b *testing.B) {
	base, next := benchFrames(b)
	d, mode := (&Origin{}).encodeChunkDelta(base, next, nil)
	key := sha256.Sum256(next)
	b.SetBytes(int64(len(next)))
	for i := 0; i < b.N; i++ {
		if rebuildChunk(base, mode, d, key) == nil {
			b.Fatal("rebuild failed")
		}
	}
}

// the origin's work for an unchanged, known chunk (hash only)
func BenchmarkOriginKnownChunk(b *testing.B) {
	_, next := benchFrames(b)
	b.SetBytes(int64(len(next)))
	for i := 0; i < b.N; i++ {
		sha256.Sum256(next)
	}
}

func BenchmarkPartUnpack(b *testing.B) {
	base, _ := benchFrames(b)
	for i := 0; i < b.N; i++ {
		mc.Unpack(base)
	}
}
func BenchmarkPartPack(b *testing.B) {
	base, _ := benchFrames(b)
	p, _ := mc.Unpack(base)
	for i := 0; i < b.N; i++ {
		mc.Pack(p)
	}
}
func BenchmarkPartDeltaEncode(b *testing.B) {
	base, next := benchFrames(b)
	bp, _ := mc.Unpack(base)
	tp, _ := mc.Unpack(next)
	for i := 0; i < b.N; i++ {
		delta.Encode(bp, tp)
	}
}
