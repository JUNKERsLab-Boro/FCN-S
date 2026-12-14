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

type compressor struct {
	c *C.struct_libdeflate_compressor
}

var pool = sync.Pool{New: func() any {
	c := C.libdeflate_alloc_compressor(Level)
	if c == nil {
		return nil
	}
	cc := &compressor{c}
	runtime.SetFinalizer(cc, func(cc *compressor) { C.libdeflate_free_compressor(cc.c) })
	return cc
}}

// Available reports whether Compress works in this build.
func Available() bool { return true }

// Compress returns the zlib stream libdeflate level 6 makes of src.
func Compress(src []byte) ([]byte, error) {
	if len(src) == 0 {
		return nil, ErrCorrupt
	}
	v := pool.Get()
	if v == nil {
		return nil, ErrUnavailable
	}
	cc := v.(*compressor)
	defer pool.Put(cc)
	out := make([]byte, int(C.libdeflate_zlib_compress_bound(cc.c, C.size_t(len(src)))))
	n := C.libdeflate_zlib_compress(cc.c, unsafe.Pointer(&src[0]), C.size_t(len(src)), unsafe.Pointer(&out[0]), C.size_t(len(out)))
	runtime.KeepAlive(cc)
	if n == 0 {
		return nil, ErrCorrupt
	}
	return out[:n], nil
}
