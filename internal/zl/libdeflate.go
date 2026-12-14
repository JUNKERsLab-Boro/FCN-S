//go:build libdeflate && cgo

package zl

/*
#cgo LDFLAGS: -ldeflate
#include <libdeflate.h>
*/
import "C"

import (
	"runtime"
	"sync"
	"unsafe"
)

// Level is the compression level Paper uses for packets (libdeflate 6).
const Level = 6

// Compressors and decompressors are expensive to create (hundreds of KB, zeroed),
// so a few are kept and reused.
type compressor struct {
	c *C.struct_libdeflate_compressor
}
type decompressor struct {
	d *C.struct_libdeflate_decompressor
}

var (
	compFree   = make(chan *compressor, 8)
	decompFree = make(chan *decompressor, 8)
	bufPool    = sync.Pool{New: func() any { b := make([]byte, 0, 256<<10); return &b }}
)

func getComp() *compressor {
	select {
	case c := <-compFree:
		return c
	default:
	}
	c := C.libdeflate_alloc_compressor(Level)
	if c == nil {
		return nil
	}
	cc := &compressor{c}
	runtime.SetFinalizer(cc, func(cc *compressor) { C.libdeflate_free_compressor(cc.c) })
	return cc
}

func putComp(c *compressor) {
	select {
	case compFree <- c:
	default:
	}
}

func getDecomp() *decompressor {
	select {
	case d := <-decompFree:
		return d
	default:
	}
	d := C.libdeflate_alloc_decompressor()
	if d == nil {
		return nil
	}
	dd := &decompressor{d}
	runtime.SetFinalizer(dd, func(dd *decompressor) { C.libdeflate_free_decompressor(dd.d) })
	return dd
}

// Available reports whether Compress works in this build.
func Available() bool { return true }

// Compress returns the zlib stream libdeflate level 6 makes of src.
func Compress(src []byte) ([]byte, error) {
	if len(src) == 0 {
		return nil, ErrCorrupt
	}
	cc := getComp()
	if cc == nil {
		return nil, ErrUnavailable
	}
	defer putComp(cc)
	bound := int(C.libdeflate_zlib_compress_bound(cc.c, C.size_t(len(src))))
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	if cap(*bp) < bound {
		*bp = make([]byte, 0, bound)
	}
	out := (*bp)[:bound]
	n := C.libdeflate_zlib_compress(cc.c, unsafe.Pointer(&src[0]), C.size_t(len(src)), unsafe.Pointer(&out[0]), C.size_t(len(out)))
	runtime.KeepAlive(cc)
	if n == 0 {
		return nil, ErrCorrupt
	}
	return append([]byte(nil), out[:n]...), nil
}

// Inflate decompresses a zlib stream that must be exactly want bytes long.
func Inflate(comp []byte, want int) ([]byte, error) {
	if want < 0 || want > 8<<20 || len(comp) == 0 {
		return nil, ErrCorrupt
	}
	if want == 0 {
		return nil, ErrCorrupt
	}
	dd := getDecomp()
	if dd == nil {
		return inflateStd(comp, want)
	}
	defer func() {
		select {
		case decompFree <- dd:
		default:
		}
	}()
	out := make([]byte, want)
	var actual C.size_t
	r := C.libdeflate_zlib_decompress(dd.d, unsafe.Pointer(&comp[0]), C.size_t(len(comp)), unsafe.Pointer(&out[0]), C.size_t(want), &actual)
	runtime.KeepAlive(dd)
	if r != C.LIBDEFLATE_SUCCESS || int(actual) != want {
		return nil, ErrCorrupt
	}
	return out, nil
}

// InflateInto is Inflate writing into dst's storage (grown if needed), so a
// caller that inflates frame after frame allocates nothing.
func InflateInto(dst, comp []byte, want int) ([]byte, error) {
	if want <= 0 || want > 8<<20 || len(comp) == 0 {
		return nil, ErrCorrupt
	}
	dd := getDecomp()
	if dd == nil {
		return inflateStd(comp, want)
	}
	defer func() {
		select {
		case decompFree <- dd:
		default:
		}
	}()
	if cap(dst) < want {
		dst = make([]byte, want)
	}
	dst = dst[:want]
	var actual C.size_t
	r := C.libdeflate_zlib_decompress(dd.d, unsafe.Pointer(&comp[0]), C.size_t(len(comp)), unsafe.Pointer(&dst[0]), C.size_t(want), &actual)
	runtime.KeepAlive(dd)
	if r != C.LIBDEFLATE_SUCCESS || int(actual) != want {
		return nil, ErrCorrupt
	}
	return dst, nil
}
