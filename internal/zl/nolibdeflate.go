//go:build !(libdeflate && cgo)

package zl

// Level is the compression level Paper uses for packets (libdeflate 6).
const Level = 6

// Available reports whether Compress works in this build.
func Available() bool { return false }

// Compress is unavailable without the libdeflate build tag.
func Compress([]byte) ([]byte, error) { return nil, ErrUnavailable }
