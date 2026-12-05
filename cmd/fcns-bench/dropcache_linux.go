package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// dropFromPageCache asks the kernel to drop this cache's own files from the
// page cache (POSIX_FADV_DONTNEED = 4). Other files are not affected.
func dropFromPageCache(dir string) {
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
