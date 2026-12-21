// Package statsdump logs a process's counters and Go runtime figures on
// SIGUSR1 as one line, msg="stats dump" tunnel=<JSON> runtime=<JSON>, the
// format the B8X4 test bed reads (it was introduced by FCN; this is FCN-S's
// own implementation).
package statsdump

import (
	"encoding/json"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"syscall"
)

// Runtime is the subset of runtime.MemStats a benchmark needs.
type Runtime struct {
	NumGC      uint32
	TotalAlloc uint64
	Mallocs    uint64
	HeapInuse  uint64
	Sys        uint64
	PauseNs    uint64
	HeapAlloc  uint64
	HeapObjs   uint64
	Goroutines int
}

// Install starts a goroutine that logs counters() and the runtime on SIGUSR1.
func Install(logger *slog.Logger, counters func() any) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGUSR1)
	go func() {
		for range ch {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			tj, _ := json.Marshal(counters())
			rj, _ := json.Marshal(Runtime{m.NumGC, m.TotalAlloc, m.Mallocs, m.HeapInuse, m.Sys, m.PauseTotalNs, m.HeapAlloc, m.HeapObjects, runtime.NumGoroutine()})
			logger.Info("stats dump", "tunnel", string(tj), "runtime", string(rj))
		}
	}()
}
