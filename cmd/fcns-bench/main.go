// Command fcns-bench measures the persistent cache (synthetic benchmark: no
// Minecraft connection). Objects are shaped like Minecraft chunk packets:
// with -dump, real server->client packets of at least 512 bytes from a
// recorded stream are used as templates (made unique per object); without
// it, sizes follow a log-normal distribution around 5.7 KB.
//
// For each store (pack, files) it measures: Put throughput, Get latency,
// restart (index restore) time and memory, disk usage (allocated blocks and
// file count), and, with a disk limit of half the data, the hit rate of
// Zipf-distributed reads with eviction. It works in a new directory under
// $TMPDIR and removes it afterwards.
package main

import (
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"fcns/internal/config"
	"fcns/internal/store"
)

type phase struct {
	Ops        int     `json:"ops"`
	Seconds    float64 `json:"seconds"`
	MBps       float64 `json:"mb_per_s"`
	OpsPerSec  float64 `json:"ops_per_s"`
	CPUSeconds float64 `json:"cpu_seconds"`
	P50us      float64 `json:"p50_us,omitempty"`
	P95us      float64 `json:"p95_us,omitempty"`
	P99us      float64 `json:"p99_us,omitempty"`
	MaxUs      float64 `json:"max_us,omitempty"`
	HitRate    float64 `json:"hit_rate,omitempty"`
}

type result struct {
	Store            string      `json:"store"`
	Objects          int         `json:"objects"`
	DataBytes        int64       `json:"data_bytes"`
	Put              phase       `json:"put"`
	GetWarm          phase       `json:"get_warm"`
	OpenVerifyMs     float64     `json:"open_verify_ms"`
	OpenNoVerifyMs   float64     `json:"open_noverify_ms"`
	HeapAfterOpenMiB float64     `json:"heap_after_open_mib"`
	GetAfterRestart  phase       `json:"get_after_restart"`
	DiskApparentMiB  float64     `json:"disk_apparent_mib"`
	DiskAllocatedMiB float64     `json:"disk_allocated_mib"`
	Files            int         `json:"files"`
	Evict            phase       `json:"evict_zipf"`
	EvictStats       store.Stats `json:"evict_stats"`
}

func main() {
	dump := flag.String("dump", "", "recorded Minecraft stream (FCN testbed dump) for realistic objects")
	total := flag.String("bytes", "256MiB", "data volume")
	stores := flag.String("store", "pack,files", "stores to measure")
	ram := flag.String("ram", "16MiB", "RAM cache")
	seed := flag.Int64("seed", 1, "random seed")
	out := flag.String("out", "", "write JSON results to this file")
	flag.Parse()
	vol, err := config.ParseSize(*total)
	check(err)
	ramB, err := config.ParseSize(*ram)
	check(err)
	objs := makeObjects(*dump, vol, *seed)
	var data int64
	for _, o := range objs {
		data += int64(len(o))
	}
	fmt.Printf("objects: %d, %.1f MiB, mean %.0f B (%s)\n", len(objs), float64(data)/(1<<20), float64(data)/float64(len(objs)), map[bool]string{true: "templates from " + filepath.Base(*dump), false: "synthetic"}[*dump != ""])
	root, err := os.MkdirTemp(os.Getenv("TMPDIR"), "fcns-bench-")
	check(err)
	defer os.RemoveAll(root) // the directory this run created
	var results []result
	for _, name := range strings.Split(*stores, ",") {
		r := bench(name, filepath.Join(root, name), objs, data, ramB, *seed)
		results = append(results, r)
		printResult(r)
		os.RemoveAll(filepath.Join(root, name))
	}
	if *out != "" {
		b, _ := json.MarshalIndent(map[string]any{"go": runtime.Version(), "os": runtime.GOOS + "/" + runtime.GOARCH,
			"cpus": runtime.NumCPU(), "dump": filepath.Base(*dump), "results": results}, "", " ")
		check(os.WriteFile(*out, b, 0o644))
	}
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "fcns-bench:", err)
		os.Exit(1)
	}
}

// makeObjects builds unique objects totalling vol bytes.
func makeObjects(dump string, vol, seed int64) [][]byte {
	r := rand.New(rand.NewSource(seed))
	var templates [][]byte
	if dump != "" {
		b, err := os.ReadFile(dump)
		check(err)
		for o := 0; o < len(b); {
			l, n := binary.Uvarint(b[o:])
			if n <= 0 || o+n+int(l) > len(b) {
				break
			}
			if l >= 512 {
				templates = append(templates, b[o:o+n+int(l)])
			}
			o += n + int(l)
		}
		if len(templates) == 0 {
			check(fmt.Errorf("no packets of 512+ bytes in %s", dump))
		}
	}
	var objs [][]byte
	for got, i := int64(0), 0; got < vol; i++ {
		var o []byte
		if templates != nil {
			o = append([]byte(nil), templates[r.Intn(len(templates))]...)
		} else {
			n := int(math.Exp(r.NormFloat64()*0.6 + math.Log(4800)))
			n = max(512, min(n, 256<<10))
			o = make([]byte, n)
			r.Read(o)
		}
		binary.LittleEndian.PutUint64(o[len(o)-8:], uint64(i)^0x9e3779b97f4a7c15) // unique
		objs = append(objs, o)
		got += int64(len(o))
	}
	return objs
}

func cpuSeconds() float64 {
	var ru syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano()).Seconds()
}

func pct(d []time.Duration, p float64) float64 {
	if len(d) == 0 {
		return 0
	}
	return float64(d[int(float64(len(d)-1)*p)].Nanoseconds()) / 1e3
}

func timed(n int, bytes int64, f func(i int) bool) phase {
	lat := make([]time.Duration, 0, n)
	hits := 0
	c0, t0 := cpuSeconds(), time.Now()
	for i := 0; i < n; i++ {
		s := time.Now()
		if f(i) {
			hits++
		}
		lat = append(lat, time.Since(s))
	}
	el := time.Since(t0).Seconds()
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	return phase{Ops: n, Seconds: el, MBps: float64(bytes) / el / 1e6, OpsPerSec: float64(n) / el, CPUSeconds: cpuSeconds() - c0,
		P50us: pct(lat, 0.5), P95us: pct(lat, 0.95), P99us: pct(lat, 0.99), MaxUs: pct(lat, 1), HitRate: float64(hits) / float64(n)}
}

func open(name string, c store.Config) store.Store {
	var s store.Store
	var err error
	if name == "files" {
		s, err = store.OpenFiles(c)
	} else {
		s, err = store.OpenPack(c)
	}
	check(err)
	return s
}

func heapMiB() float64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return float64(m.HeapInuse) / (1 << 20)
}

func diskUsage(dir string) (alloc int64, files int) {
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				if st, ok := fi.Sys().(*syscall.Stat_t); ok {
					alloc += st.Blocks * 512
				}
				files++
			}
		}
		return nil
	})
	return
}

func bench(name, dir string, objs [][]byte, data, ram, seed int64) result {
	r := result{Store: name, Objects: len(objs), DataBytes: data}
	c := store.Config{Dir: dir, MaxBytes: data * 2, MinFreeBytes: 5 << 30, RAMCacheBytes: ram,
		SegmentBytes: min(64<<20, data/2), MaxObject: 1 << 20, IndexMaxEntries: len(objs) * 2}
	s := open(name, c)
	keys := make([]store.Key, len(objs))
	r.Put = timed(len(objs), data, func(i int) bool {
		k, err := s.Put(objs[i])
		check(err)
		keys[i] = k
		return true
	})
	rng := rand.New(rand.NewSource(seed))
	order := rng.Perm(len(objs))
	r.GetWarm = timed(len(objs), data, func(i int) bool { _, err := s.Get(keys[order[i]]); return err == nil })
	check(s.Close())
	base := heapMiB()
	t0 := time.Now()
	s = open(name, c)
	r.OpenVerifyMs = float64(time.Since(t0).Microseconds()) / 1e3
	r.HeapAfterOpenMiB = heapMiB() - base
	order = rng.Perm(len(objs))
	r.GetAfterRestart = timed(len(objs), data, func(i int) bool { _, err := s.Get(keys[order[i]]); return err == nil })
	r.DiskApparentMiB = float64(s.Stats().DiskBytes) / (1 << 20)
	check(s.Close())
	off := false
	c2 := c
	c2.VerifyOnOpen = &off
	t0 = time.Now()
	s = open(name, c2)
	r.OpenNoVerifyMs = float64(time.Since(t0).Microseconds()) / 1e3
	check(s.Close())
	alloc, files := diskUsage(dir)
	r.DiskAllocatedMiB, r.Files = float64(alloc)/(1<<20), files
	os.RemoveAll(dir)

	// eviction: half the data fits; Zipf reads over all objects (recent ones
	// more popular), a miss stores the object again
	c3 := c
	c3.Dir = dir + "-evict"
	c3.MaxBytes = data / 2
	c3.SegmentBytes = min(64<<20, c3.MaxBytes/8)
	s = open(name, c3)
	for i := range objs {
		_, err := s.Put(objs[i])
		check(err)
	}
	z := rand.NewZipf(rng, 1.1, 1, uint64(len(objs)-1))
	n := len(objs) * 2
	r.Evict = timed(n, 0, func(int) bool {
		i := len(objs) - 1 - int(z.Uint64())
		if _, err := s.Get(keys[i]); err == nil {
			return true
		}
		s.Put(objs[i])
		return false
	})
	r.EvictStats = s.Stats()
	check(s.Close())
	os.RemoveAll(c3.Dir)
	return r
}

func printResult(r result) {
	fmt.Printf("\n== %s: %d objects, %.1f MiB\n", r.Store, r.Objects, float64(r.DataBytes)/(1<<20))
	p := func(n string, x phase) {
		fmt.Printf("  %-18s %8.0f ops/s %8.1f MB/s  cpu %.2fs  p50 %.1fus p95 %.1fus p99 %.1fus max %.0fus", n, x.OpsPerSec, x.MBps, x.CPUSeconds, x.P50us, x.P95us, x.P99us, x.MaxUs)
		if x.HitRate > 0 && x.HitRate < 1 {
			fmt.Printf("  hit %.1f%%", x.HitRate*100)
		}
		fmt.Println()
	}
	p("put", r.Put)
	p("get (warm)", r.GetWarm)
	p("get after restart", r.GetAfterRestart)
	p("zipf, half fits", r.Evict)
	fmt.Printf("  open: %.0f ms (verify CRC) / %.0f ms (no verify), heap after open %.1f MiB\n", r.OpenVerifyMs, r.OpenNoVerifyMs, r.HeapAfterOpenMiB)
	fmt.Printf("  disk: %.1f MiB apparent, %.1f MiB allocated, %d files\n", r.DiskApparentMiB, r.DiskAllocatedMiB, r.Files)
	e := r.EvictStats
	fmt.Printf("  eviction: %d evicted, %d hot copies, disk %.1f MiB, objects %d\n", e.Evictions, e.HotCopies, float64(e.DiskBytes)/(1<<20), e.Objects)
}
