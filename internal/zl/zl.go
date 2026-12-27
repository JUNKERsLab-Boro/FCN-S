// Package zl inflates and (when built with the libdeflate tag) deflates
// zlib streams the way Paper does: libdeflate at level 6. Compressing the
// same bytes with the same library and level gives the same bytes, which is
// what lets FCN-S send a changed chunk as a small difference between the
// uncompressed packets and still rebuild the exact compressed frame Paper
// sent (the receiver checks the SHA-256 of the result either way).
package zl

import (
	"bytes"
	"compress/zlib"
	"errors"
	"io"
)

var (
	ErrUnavailable = errors.New("zl: libdeflate not built in")
	ErrCorrupt     = errors.New("zl: corrupt stream")
)

// inflateStd decompresses a zlib stream that must be exactly want bytes long.
func inflateStd(comp []byte, want int) ([]byte, error) {
	if want < 0 || want > 8<<20 {
		return nil, ErrCorrupt
	}
	zr, err := zlib.NewReader(bytes.NewReader(comp))
	if err != nil {
		return nil, ErrCorrupt
	}
	defer zr.Close()
	out := make([]byte, want)
	if _, err := io.ReadFull(zr, out); err != nil {
		return nil, ErrCorrupt
	}
	var one [1]byte
	if n, _ := zr.Read(one[:]); n != 0 { // longer than announced
		return nil, ErrCorrupt
	}
	return out, nil
}
