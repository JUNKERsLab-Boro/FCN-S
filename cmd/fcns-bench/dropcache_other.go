//go:build !linux

package main

// dropFromPageCache is not available here (macOS needs root to purge the
// page cache); reads after reopen stay page-cache warm.
func dropFromPageCache(string) {}
