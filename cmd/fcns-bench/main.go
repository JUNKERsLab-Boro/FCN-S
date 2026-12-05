// Command fcns-bench measures the persistent cache. It is a synthetic
// benchmark: no Minecraft connection, objects shaped like chunk packets.
//
// Modes:
//
//	run       one store and RAM setting, phases in this process:
//	          miss_empty (Get on an empty cache), put_empty, get_warm,
//	          reopen (close + open in the same process), get_reopened,
//	          capacity (half the data fits; Zipf reads, a miss re-stores)
//	reopen    open the cache a previous "run -keep" left in -dir, in a fresh
//	          process: open time, RSS, get_restarted; then remove the directory
//	summarize read JSON lines (-in) and print medians, min and max per phase
//
// Each phase prints one JSON line (to -out, appended). Objects: with -dump,
// real server->client packets of 512+ bytes from a recorded stream are used
// as templates, made unique per object; otherwise log-normal sizes (~5 KB).
//
// Page cache: reads after a reopen are still served from the OS page cache;
// "cold" disk reads are not measured on macOS (see -dropcache for Linux).
package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"fcns/internal/config"
	"fcns/internal/pagecache"
	"fcns/internal/store"
)

// Record is one measured phase.
type Record struct {
	Label      string  `json:"label"`
	Rep        int     `json:"rep"`
	Store      string  `json:"store"`
	RAM        int64   `json:"ram_bytes"`
	Phase      string  `json:"phase"`
	Ops        int     `json:"ops"`
	Bytes      int64   `json:"bytes"`
	Seconds    float64 `json:"seconds"`
	OpsPerSec  float64 `json:"ops_per_s"`
	MBps       float64 `json:"mb_per_s"`
	CPUSeconds float64 `json:"cpu_seconds"`
	P50us      float64 `json:"p50_us"`
	P95us      float64 `json:"p95_us"`
	P99us      float64 `json:"p99_us"`
	MaxUs      float64 `json:"max_us"`
	HitRate    float64 `json:"hit_rate"`
	RSSMiB     float64 `json:"rss_mib"`      // process RSS at the end of the phase (run mode: includes the test data held in memory)
	PeakRSSMiB float64 `json:"peak_rss_mib"` // process peak RSS so far
	HeapMiB    float64 `json:"heap_mib"`     // Go heap in use after GC
	DiskMiB    float64 `json:"disk_alloc_mib,omitempty"`
	Files      int     `json:"files,omitempty"`
	OpenMs     float64 `json:"open_ms,omitempty"`
	Evictions  uint64  `json:"evictions,omitempty"`
	HotCopies  uint64  `json:"hot_copies,omitempty"`
	CacheMiB   float64 `json:"cache_disk_mib,omitempty"`
	PageCache  string  `json:"page_cache"` // warm: reads may come from the OS page cache
	GOOS       string  `json:"goos"`
}

var (
	mode      = flag.String("mode", "run", "run, reopen or summarize")
	storeName = flag.String("store", "pack", "pack or files")
	ramFlag   = flag.String("ram", "16MiB", "RAM cache (0 = none)")
	total     = flag.String("bytes", "256MiB", "data volume")
	dump      = flag.String("dump", "", "recorded Minecraft stream for realistic objects")
	seed      = flag.Int64("seed", 1, "random seed (objects and read order)")
	dirFlag   = flag.String("dir", "", "working directory (default: new one under $TMPDIR)")
	keep      = flag.Bool("keep", false, "run: keep the main cache for a later reopen")
	out       = flag.String("out", "", "append JSON lines to this file (default stdout)")
	in        = flag.String("in", "", "summarize: JSON lines file")
	label     = flag.String("label", "", "label stored with every record")
	rep       = flag.Int("rep", 1, "repetition number stored with every record")
	dropCache = flag.Bool("dropcache", false, "Linux: drop this cache's files from the page cache before reopen reads (posix_fadvise)")
)

const marker = "fcns-bench-dir"

func main() {
	flag.Parse()
	var err error
	switch *mode {
	case "run":
		err = runMode()
	case "reopen":
		err = reopenMode()
	case "summarize":
		err = summarize(*in)
	default:
		err = fmt.Errorf("unknown mode %q", *mode)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fcns-bench:", err)
		os.Exit(1)
	}
}

func ramBytes() int64 {
	v, err := config.ParseSize(*ramFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fcns-bench:", err)
		os.Exit(2)
	}
	if v == 0 {
		return -1 // store.Config: negative = no RAM cache
	}
	return v
}

func openStore(c store.Config) (store.Store, error) {
	if *storeName == "files" {
		return store.OpenFiles(c)
	}
	return store.OpenPack(c)
}

func baseConfig(dir string, data int64, nobj int) store.Config {
	return store.Config{Dir: dir, MaxBytes: data * 2, MinFreeBytes: 5 << 30, RAMCacheBytes: ramBytes(),
		SegmentBytes: min(64<<20, data/2), MaxObject: 1 << 20, IndexMaxEntries: nobj * 2}
}

// ---------- objects ----------

func makeObjects(vol, seed int64) [][]byte {
	r := rand.New(rand.NewSource(seed))
	var templates [][]byte
	if *dump != "" {
		b, err := os.ReadFile(*dump)
		if err != nil {
			fmt.Fprintln(os.Stderr, "fcns-bench:", err)
			os.Exit(1)
		}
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
	}
	var objs [][]byte
	for got, i := int64(0), 0; got < vol; i++ {
		var o []byte
		if len(templates) > 0 {
			o = append([]byte(nil), templates[r.Intn(len(templates))]...)
		} else {
			n := max(512, min(int(math.Exp(r.NormFloat64()*0.6+math.Log(4800))), 256<<10))
			o = make([]byte, n)
			r.Read(o)
		}
		binary.LittleEndian.PutUint64(o[len(o)-8:], uint64(i)^0x9e3779b97f4a7c15)
		objs = append(objs, o)
		got += int64(len(o))
	}
	return objs
}

// ---------- measuring ----------

func cpuSeconds() float64 {
	var ru syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano()).Seconds()
}

func peakRSSMiB() float64 {
	var ru syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	if runtime.GOOS == "darwin" {
		return float64(ru.Maxrss) / (1 << 20) // bytes
	}
	return float64(ru.Maxrss) / 1024 // KiB on Linux
}

func rssMiB() float64 {
	if b, err := os.ReadFile("/proc/self/statm"); err == nil {
		f := strings.Fields(string(b))
		if len(f) > 1 {
			pages, _ := strconv.ParseFloat(f[1], 64)
			return pages * float64(os.Getpagesize()) / (1 << 20)
		}
	}
	o, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		return 0
	}
	kb, _ := strconv.ParseFloat(strings.TrimSpace(string(o)), 64)
	return kb / 1024
}

func heapMiB() float64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return float64(m.HeapInuse) / (1 << 20)
}

func pct(d []time.Duration, p float64) float64 {
	if len(d) == 0 {
		return 0
	}
	return float64(d[int(float64(len(d)-1)*p)].Nanoseconds()) / 1e3
}

func newRecord(phase string) Record {
	return Record{Label: *label, Rep: *rep, Store: *storeName, RAM: max(ramBytes(), 0), Phase: phase, PageCache: "warm", GOOS: runtime.GOOS}
}

// timed runs f n times; f returns whether the operation was a hit.
func timed(phase string, n int, bytes int64, f func(i int) bool) Record {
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
	r := newRecord(phase)
	r.Ops, r.Bytes, r.Seconds = n, bytes, el
	r.OpsPerSec, r.MBps, r.CPUSeconds = float64(n)/el, float64(bytes)/el/1e6, cpuSeconds()-c0
	r.P50us, r.P95us, r.P99us, r.MaxUs = pct(lat, 0.5), pct(lat, 0.95), pct(lat, 0.99), pct(lat, 1)
	r.HitRate = float64(hits) / float64(n)
	r.HeapMiB, r.RSSMiB, r.PeakRSSMiB = heapMiB(), rssMiB(), peakRSSMiB()
	return r
}

var outW *bufio.Writer

func emit(r Record) {
	if outW == nil {
		w := os.Stdout
		if *out != "" {
			f, err := os.OpenFile(*out, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
			if err != nil {
				fmt.Fprintln(os.Stderr, "fcns-bench:", err)
				os.Exit(1)
			}
			w = f
		}
		outW = bufio.NewWriter(w)
	}
	b, _ := json.Marshal(r)
	outW.Write(append(b, '\n'))
	outW.Flush()
	fmt.Fprintf(os.Stderr, "%-6s ram=%-9d %-14s %9.0f ops/s %8.1f MB/s p50 %6.1fus p99 %7.1fus hit %5.1f%% rss %6.1f MiB heap %5.1f MiB\n",
		r.Store, r.RAM, r.Phase, r.OpsPerSec, r.MBps, r.P50us, r.P99us, r.HitRate*100, r.RSSMiB, r.HeapMiB)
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

// ---------- run ----------

type meta struct {
	Store string `json:"store"`
	Data  int64  `json:"data"`
	N     int    `json:"n"`
	Seed  int64  `json:"seed"`
}

func workDir() (string, error) {
	d := *dirFlag
	if d == "" {
		return os.MkdirTemp(os.Getenv("TMPDIR"), "fcns-bench-")
	}
	if err := os.MkdirAll(d, 0o700); err != nil {
		return "", err
	}
	if ents, _ := os.ReadDir(d); len(ents) > 0 {
		return "", fmt.Errorf("%s is not empty", d)
	}
	return d, nil
}

// removeBenchDir deletes a directory only if this program marked it.
func removeBenchDir(d string) {
	if _, err := os.Stat(filepath.Join(d, marker)); err == nil {
		os.RemoveAll(d)
	}
}

func runMode() error {
	vol, err := config.ParseSize(*total)
	if err != nil {
		return err
	}
	objs := makeObjects(vol, *seed)
	var data int64
	for _, o := range objs {
		data += int64(len(o))
	}
	root, err := workDir()
	if err != nil {
		return err
	}
	os.WriteFile(filepath.Join(root, marker), nil, 0o600)
	dir := filepath.Join(root, "cache")
	c := baseConfig(dir, data, len(objs))
	keys := make([]store.Key, len(objs))
	for i, o := range objs {
		keys[i] = store.KeyOf(o)
	}
	order := rand.New(rand.NewSource(*seed + 1)).Perm(len(objs))

	s, err := openStore(c)
	if err != nil {
		return err
	}
	emit(timed("miss_empty", len(objs), 0, func(i int) bool { _, err := s.Get(keys[order[i]]); return err == nil }))
	emit(timed("put_empty", len(objs), data, func(i int) bool {
		if _, err := s.Put(objs[i]); err != nil {
			panic(err)
		}
		return true
	}))
	emit(timed("get_warm", len(objs), data, func(i int) bool { _, err := s.Get(keys[order[i]]); return err == nil }))
	if err := s.Close(); err != nil {
		return err
	}
	t0 := time.Now()
	if s, err = openStore(c); err != nil {
		return err
	}
	open := float64(time.Since(t0).Microseconds()) / 1e3
	r := timed("get_reopened", len(objs), data, func(i int) bool { _, err := s.Get(keys[order[len(objs)-1-i]]); return err == nil })
	r.OpenMs = open
	st := s.Stats()
	s.Close()
	r.DiskMiB, r.Files = func() (float64, int) { a, f := diskUsage(dir); return float64(a) / (1 << 20), f }()
	r.CacheMiB = float64(st.DiskBytes) / (1 << 20)
	emit(r)

	// capacity: half the data fits; Zipf reads favour recent objects
	c2 := c
	c2.Dir = filepath.Join(root, "capacity")
	c2.MaxBytes = data / 2
	c2.SegmentBytes = min(64<<20, c2.MaxBytes/8)
	s2, err := openStore(c2)
	if err != nil {
		return err
	}
	for _, o := range objs {
		if _, err := s2.Put(o); err != nil {
			return err
		}
	}
	z := rand.NewZipf(rand.New(rand.NewSource(*seed+2)), 1.1, 1, uint64(len(objs)-1))
	r = timed("capacity_zipf", len(objs)*2, 0, func(int) bool {
		i := len(objs) - 1 - int(z.Uint64())
		if _, err := s2.Get(keys[i]); err == nil {
			return true
		}
		s2.Put(objs[i])
		return false
	})
	st2 := s2.Stats()
	s2.Close()
	r.Evictions, r.HotCopies, r.CacheMiB = st2.Evictions, st2.HotCopies, float64(st2.DiskBytes)/(1<<20)
	if st2.DiskBytes > c2.MaxBytes {
		return fmt.Errorf("capacity phase: disk %d > limit %d", st2.DiskBytes, c2.MaxBytes)
	}
	emit(r)
	os.RemoveAll(c2.Dir)

	if *keep {
		// the keys, so the reopen process need not rebuild the test data
		kb := make([]byte, 0, len(keys)*32)
		for _, k := range keys {
			kb = append(kb, k[:]...)
		}
		if err := os.WriteFile(filepath.Join(root, "keys.bin"), kb, 0o600); err != nil {
			return err
		}
		m, _ := json.Marshal(meta{*storeName, data, len(objs), *seed})
		return os.WriteFile(filepath.Join(root, "meta.json"), m, 0o600)
	}
	removeBenchDir(root)
	return nil
}

// ---------- reopen (fresh process) ----------

func reopenMode() error {
	root := *dirFlag
	if root == "" {
		return fmt.Errorf("reopen needs -dir")
	}
	defer removeBenchDir(root)
	b, err := os.ReadFile(filepath.Join(root, "meta.json"))
	if err != nil {
		return err
	}
	var m meta
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	if m.Store != *storeName {
		return fmt.Errorf("directory holds a %s store", m.Store)
	}
	kb, err := os.ReadFile(filepath.Join(root, "keys.bin"))
	if err != nil || len(kb) != m.N*32 {
		return fmt.Errorf("keys.bin: %v (%d bytes for %d keys)", err, len(kb), m.N)
	}
	keys := make([]store.Key, m.N)
	for i := range keys {
		copy(keys[i][:], kb[i*32:])
	}
	kb = nil
	dir := filepath.Join(root, "cache")
	if *dropCache {
		pagecache.DropFiles(dir)
	}
	rss0 := rssMiB()
	t0 := time.Now()
	s, err := openStore(baseConfig(dir, m.Data, m.N))
	if err != nil {
		return err
	}
	open := float64(time.Since(t0).Microseconds()) / 1e3
	rssOpen := rssMiB()
	order := rand.New(rand.NewSource(m.Seed + 3)).Perm(len(keys))
	r := timed("get_restarted", len(keys), m.Data, func(i int) bool { _, err := s.Get(keys[order[i]]); return err == nil })
	r.OpenMs = open
	r.CacheMiB = rssOpen - rss0 // RSS added by opening (index restore); this process holds no test data
	if *dropCache {
		r.PageCache = "dropped (posix_fadvise DONTNEED before open)"
	}
	s.Close()
	emit(r)
	return nil
}

// ---------- summarize ----------

func summarize(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	groups := map[string][]Record{}
	var order []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var r Record
		if json.Unmarshal(sc.Bytes(), &r) != nil {
			continue
		}
		k := fmt.Sprintf("%s|%d|%s", r.Store, r.RAM, r.Phase)
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], r)
	}
	med := func(rs []Record, f func(Record) float64) (float64, float64, float64) {
		v := make([]float64, len(rs))
		for i, r := range rs {
			v[i] = f(r)
		}
		sort.Float64s(v)
		return v[len(v)/2], v[0], v[len(v)-1]
	}
	fmt.Println("| store | RAM cache | phase | n | ops/s median (min–max) | MB/s | p50 µs | p95 µs | p99 µs (max of runs) | CPU s | hit | RSS MiB | heap MiB | open ms |")
	fmt.Println("|---|---|---|---|---|---|---|---|---|---|---|---|---|---|")
	for _, k := range order {
		rs := groups[k]
		r0 := rs[0]
		ops, opsMin, opsMax := med(rs, func(r Record) float64 { return r.OpsPerSec })
		mb, _, _ := med(rs, func(r Record) float64 { return r.MBps })
		p50, _, _ := med(rs, func(r Record) float64 { return r.P50us })
		p95, _, _ := med(rs, func(r Record) float64 { return r.P95us })
		p99, _, p99max := med(rs, func(r Record) float64 { return r.P99us })
		cpu, _, _ := med(rs, func(r Record) float64 { return r.CPUSeconds })
		hit, _, _ := med(rs, func(r Record) float64 { return r.HitRate })
		rss, _, _ := med(rs, func(r Record) float64 { return r.RSSMiB })
		heap, _, _ := med(rs, func(r Record) float64 { return r.HeapMiB })
		open, _, _ := med(rs, func(r Record) float64 { return r.OpenMs })
		ram := "off"
		if r0.RAM > 0 {
			ram = fmt.Sprintf("%d MiB", r0.RAM>>20)
		}
		mbs := "—"
		if mb > 0 {
			mbs = fmt.Sprintf("%.0f", mb)
		}
		opens := "—"
		if open > 0 {
			opens = fmt.Sprintf("%.0f", open)
		}
		fmt.Printf("| %s | %s | %s | %d | %.0f (%.0f–%.0f) | %s | %.1f | %.1f | %.1f (%.1f) | %.2f | %.1f%% | %.0f | %.1f | %s |\n",
			r0.Store, ram, r0.Phase, len(rs), ops, opsMin, opsMax, mbs, p50, p95, p99, p99max, cpu, hit*100, rss, heap, opens)
	}
	return sc.Err()
}
