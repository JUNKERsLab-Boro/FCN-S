//go:build !(libdeflate && cgo)

package zl

// Inflate decompresses a zlib stream that must be exactly want bytes long.
func Inflate(comp []byte, want int) ([]byte, error) { return inflateStd(comp, want) }

// InflateInto is Inflate (without libdeflate it does not reuse dst).
func InflateInto(dst, comp []byte, want int) ([]byte, error) { return inflateStd(comp, want) }
