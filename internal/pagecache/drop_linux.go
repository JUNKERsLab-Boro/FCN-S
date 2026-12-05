// Package pagecache drops a directory's own files from the OS page cache, so
// a benchmark can measure cold reads without touching anything else.
package pagecache

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// Supported reports whether DropFiles has an effect on this system.
const Supported = true

// DropFiles asks the kernel to drop the regular files under dir from the
// page cache (posix_fadvise POSIX_FADV_DONTNEED = 4). Only those files are
// affected; nothing system-wide is flushed.
func DropFiles(dir string) {
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		if f, err := os.Open(p); err == nil {
			syscall.Syscall6(syscall.SYS_FADVISE64, f.Fd(), 0, 0, 4, 0, 0)
			f.Close()
		}
		return nil
	})
}
