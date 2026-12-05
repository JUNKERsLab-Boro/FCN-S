//go:build !linux

package pagecache

// Supported is false: macOS cannot drop the page cache without root.
const Supported = false

// DropFiles does nothing here; reads stay page-cache warm.
func DropFiles(string) {}
