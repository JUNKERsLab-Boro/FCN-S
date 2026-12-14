//go:build !(libdeflate && cgo)

package zl

// Inflate decompresses a zlib stream that must be exactly want bytes long.
func Inflate(comp []byte, want int) ([]byte, error) { return inflateStd(comp, want) }
