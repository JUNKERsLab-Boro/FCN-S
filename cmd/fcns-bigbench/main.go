// Command fcns-bigbench measures the pack store at sizes that do not fit in
// the benchmark's memory (1-2 GiB): objects are generated on demand from
// their index (deterministic), keys are kept in a file and read one at a
// time, so the process RSS is the store's own. Synthetic: no Minecraft.
//
// One phase per process (the run script calls them in order):
//
//	write      Put -bytes of objects into an empty cache; Close (snapshot)
//	open       open in a fresh process with -index snapshot|scan; RSS, time;
//	           -reads random Gets (cold on Linux with -dropcache); a sample of
//	           objects regenerated and compared byte for byte
//	verify     Verify() every object; object count must match
//	capacity   reopen with half the space (eviction on open), Zipf reads,
//	           a miss stores the object again
//
// Results are JSON lines (-out). The work directory must be empty or hold a
// previous phase's cache; the run script removes it at the end.
package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"math"
	"math/rand/v2"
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

var (
	phase     = flag.String("phase", "", "write, open, verify or capacity")
	dir       = flag.String("dir", "", "work directory")
	total     = flag.String("bytes", "1GiB", "data volume (write)")
	ramFlag   = flag.String("ram", "0", "RAM cache (0 = none)")
	index     = flag.String("index", "snapshot", "open: snapshot or scan")
	reads     = flag.Int("reads", 100000, "random reads in open/capacity")
	sample    = flag.Int("sample", 2000, "open: objects regenerated and compared")
	seed      = flag.Uint64("seed", 1, "object seed")
	snapInt   = flag.Duration("snapint", time.Minute, "least time between snapshots at segment seals (write)")
	dropCache = flag.Bool("dropcache", false, "Linux: drop the cache's own files from the page cache before the phase")
	out       = flag.String("out", "", "append JSON lines here")
	in        = flag.String("in", "", "summarize: JSON lines file")
	label     = flag.String("label", "", "label")
	rep       = flag.Int("rep", 1, "repetition")
)

// Record is one measured phase.
type Record struct {
	Label, Phase, Index, PageCache, GOOS string
	Rep                                  int
	DataBytes                            int64
	Objects                              int
	Ops                                  int
	Seconds, OpsPerSec, MBps, CPUSeconds float64
	P50us, P95us, P99us, MaxUs           float64
	HitRate                              float64
	OpenMs                               float64
	OpenMode                             string
	ScannedMiB                           float64
	RSSMiB, PeakRSSMiB, HeapMiB          float64
	SwapUsedMiB                          float64
	DiskAllocMiB                         float64
	SnapshotMiB                          float64
	SnapshotWrites                       uint64
	SnapshotWriteMiB                     float64
	SnapshotSeconds                      float64
	CloseMs                              float64
	Verified, Mismatched, Missing        int
	Evictions, HotCopies                 uint64
	CacheMiB                             float64
}

type meta struct {
	N    int    `json:"n"`
	Data int64  `json:"data"`
	Seed uint64 `json:"seed"`
}

func main() {
	flag.Parse()
	if *dir == "" && *phase != "summarize" {
		fail(errors.New("-dir is required"))
	}
	var err error
	switch *phase {
	case "write":
		err = writePhase()
	case "open":
		err = openPhase()
	case "verify":
		err = verifyPhase()
	case "capacity":
		err = capacityPhase()
	case "summarize":
		err = summarize()
	default:
		err = fmt.Errorf("unknown -phase %q", *phase)
	}
	if err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "fcns-bigbench:", err)
	os.Exit(1)
}

// object returns object i: log-normal size (median 4.8 KB, as the chunk-like
// synthetic data of fcns-bench), pseudo-random content, unique.
func object(i int, s uint64) []byte {
	r := rand.New(rand.NewPCG(s, uint64(i)))
	n := max(512, min(int(math.Exp(r.NormFloat64()*0.6+math.Log(4800))), 256<<10))
	b := make([]byte, n)
	for o := 0; o+8 <= n; o += 8 {
		binary.LittleEndian.PutUint64(b[o:], r.Uint64())
	}
	binary.LittleEndian.PutUint64(b[n-8:], uint64(i)^0x9e3779b97f4a7c15)
	return b
}

func cacheDir() string { return filepath.Join(*dir, "cache") }

func storeConfig(m meta) store.Config {
	ram, err := config.ParseSize(*ramFlag)
	if err != nil {
		fail(err)
	}
	if ram == 0 {
		ram = -1
	}
	return store.Config{Dir: cacheDir(), MaxBytes: m.Data * 2, MinFreeBytes: 5 << 30, RAMCacheBytes: ram,
		SegmentBytes: min(64<<20, m.Data/2), MaxObject: 1 << 20, IndexMaxEntries: max(m.N+m.N/5, 4096), SnapshotInterval: *snapInt}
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
		return float64(ru.Maxrss) / (1 << 20)
	}
	return float64(ru.Maxrss) / 1024
}

func rssMiB() float64 {
	if b, err := os.ReadFile("/proc/self/statm"); err == nil {
		if f := strings.Fields(string(b)); len(f) > 1 {
			p, _ := strconv.ParseFloat(f[1], 64)
			return p * float64(os.Getpagesize()) / (1 << 20)
		}
	}
	o, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		return 0
	}
	kb, _ := strconv.ParseFloat(strings.TrimSpace(string(o)), 64)
	return kb / 1024
}

func swapUsedMiB() float64 {
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		var tot, free float64
		for _, l := range strings.Split(string(b), "\n") {
			f := strings.Fields(l)
			if len(f) >= 2 && f[0] == "SwapTotal:" {
				tot, _ = strconv.ParseFloat(f[1], 64)
			}
			if len(f) >= 2 && f[0] == "SwapFree:" {
				free, _ = strconv.ParseFloat(f[1], 64)
			}
		}
		return (tot - free) / 1024
	}
	o, err := exec.Command("sysctl", "-n", "vm.swapusage").Output()
	if err != nil {
		return 0
	}
	f := strings.Fields(string(o)) // total = X  used = Y  free = Z
	for i := 0; i+2 < len(f); i++ {
		if f[i] == "used" {
			v, _ := strconv.ParseFloat(strings.TrimSuffix(f[i+2], "M"), 64)
			return v
		}
	}
	return 0
}

func heapMiB() float64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return float64(m.HeapInuse) / (1 << 20)
}

func diskAllocMiB(d string) float64 {
	var a int64
	filepath.WalkDir(d, func(p string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			if fi, err := e.Info(); err == nil {
				if st, ok := fi.Sys().(*syscall.Stat_t); ok {
					a += st.Blocks * 512
				}
			}
		}
		return nil
	})
	return float64(a) / (1 << 20)
}

func pct(d []time.Duration, p float64) float64 {
	if len(d) == 0 {
		return 0
	}
	return float64(d[int(float64(len(d)-1)*p)].Nanoseconds()) / 1e3
}

func base(ph string) Record {
	pc := "warm"
	if *dropCache && pagecache.Supported {
		pc = "dropped for the cache's files"
	}
	return Record{Label: *label, Phase: ph, Rep: *rep, Index: *index, PageCache: pc, GOOS: runtime.GOOS}
}

// latencies fills the timing fields from per-operation durations.
func (r *Record) latencies(lat []time.Duration, el, cpu0 float64, bytes int64) {
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	r.Ops = len(lat)
	r.Seconds, r.CPUSeconds = el, cpuSeconds()-cpu0
	if el > 0 {
		r.OpsPerSec, r.MBps = float64(len(lat))/el, float64(bytes)/el/1e6
	}
	r.P50us, r.P95us, r.P99us, r.MaxUs = pct(lat, 0.5), pct(lat, 0.95), pct(lat, 0.99), pct(lat, 1)
}

func (r *Record) gauges() {
	r.HeapMiB, r.RSSMiB, r.PeakRSSMiB, r.SwapUsedMiB = heapMiB(), rssMiB(), peakRSSMiB(), swapUsedMiB()
	r.DiskAllocMiB = diskAllocMiB(cacheDir())
}

func emit(r Record) {
	b, _ := json.Marshal(r)
	if *out != "" {
		f, err := os.OpenFile(*out, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			fail(err)
		}
		f.Write(append(b, '\n'))
		f.Close()
	}
	fmt.Fprintf(os.Stderr, "%-9s %-8s %9.0f ops/s p50 %7.1fus p95 %7.1fus p99 %8.1fus open %7.0fms (%s, scanned %.0f MiB) rss %6.1f MiB heap %5.1f swap %6.0f MiB hit %.1f%% verified %d/%d\n",
		r.Phase, r.Index, r.OpsPerSec, r.P50us, r.P95us, r.P99us, r.OpenMs, r.OpenMode, r.ScannedMiB, r.RSSMiB, r.HeapMiB, r.SwapUsedMiB, r.HitRate*100, r.Verified, r.Verified+r.Mismatched+r.Missing)
}

// ---------- keys file ----------

type keyFile struct{ f *os.File }

func openKeys() (*keyFile, meta, error) {
	var m meta
	b, err := os.ReadFile(filepath.Join(*dir, "meta.json"))
	if err != nil {
		return nil, m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, m, err
	}
	f, err := os.Open(filepath.Join(*dir, "keys.bin"))
	if err != nil {
		return nil, m, err
	}
	if fi, _ := f.Stat(); fi.Size() != int64(m.N)*32 {
		f.Close()
		return nil, m, fmt.Errorf("keys.bin holds %d bytes for %d keys", fi.Size(), m.N)
	}
	return &keyFile{f}, m, nil
}

func (kf *keyFile) key(i int) store.Key {
	var k store.Key
	if _, err := kf.f.ReadAt(k[:], int64(i)*32); err != nil {
		fail(err)
	}
	return k
}

// ---------- phases ----------

func writePhase() error {
	vol, err := config.ParseSize(*total)
	if err != nil {
		return err
	}
	if ents, _ := os.ReadDir(*dir); len(ents) > 0 {
		return fmt.Errorf("%s is not empty", *dir)
	}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		return err
	}
	os.WriteFile(filepath.Join(*dir, ".fcns-bigbench"), nil, 0o600)
	// count objects first (sizes only), to size the index
	n, data := 0, int64(0)
	for data < vol {
		data += int64(len(object(n, *seed)))
		n++
	}
	m := meta{N: n, Data: data, Seed: *seed}
	s, err := store.OpenPack(storeConfig(m))
	if err != nil {
		return err
	}
	kf, err := os.Create(filepath.Join(*dir, "keys.bin"))
	if err != nil {
		return err
	}
	lat := make([]time.Duration, 0, n)
	var el time.Duration
	c0 := cpuSeconds()
	for i := 0; i < n; i++ {
		o := object(i, *seed)
		t := time.Now()
		k, err := s.Put(o)
		d := time.Since(t)
		if err != nil {
			return fmt.Errorf("put %d: %w", i, err)
		}
		el += d
		lat = append(lat, d)
		kf.Write(k[:])
	}
	if err := kf.Close(); err != nil {
		return err
	}
	r := base("write")
	r.DataBytes, r.Objects = data, n
	r.latencies(lat, el.Seconds(), c0, data) // seconds: time inside Put only (generation excluded)
	r.CPUSeconds = 0                         // includes generation; not meaningful here
	st := s.Stats()
	t := time.Now()
	if err := s.Close(); err != nil {
		return err
	}
	r.CloseMs = float64(time.Since(t).Microseconds()) / 1e3
	r.SnapshotWrites = st.SnapshotWrites + 1 // + the one written by Close
	r.SnapshotWriteMiB = float64(st.SnapshotBytes) / (1 << 20)
	r.SnapshotSeconds = st.SnapshotTime.Seconds()
	if fi, err := os.Stat(filepath.Join(cacheDir(), "packs", "index.fcsi")); err == nil {
		r.SnapshotMiB = float64(fi.Size()) / (1 << 20)
		r.SnapshotWriteMiB += r.SnapshotMiB
	}
	r.gauges()
	mb, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(*dir, "meta.json"), mb, 0o600); err != nil {
		return err
	}
	emit(r)
	return nil
}

func openStore(m meta, useSnapshot bool) (*store.Pack, float64, error) {
	if *dropCache {
		pagecache.DropFiles(cacheDir())
	}
	c := storeConfig(m)
	c.IndexSnapshot = &useSnapshot
	t := time.Now()
	s, err := store.OpenPack(c)
	return s, float64(time.Since(t).Microseconds()) / 1e3, err
}

func openPhase() error {
	kf, m, err := openKeys()
	if err != nil {
		return err
	}
	useSnap := *index == "snapshot"
	rss0 := rssMiB()
	s, openMs, err := openStore(m, useSnap)
	if err != nil {
		return err
	}
	st := s.Stats()
	r := base("open")
	r.DataBytes, r.Objects = m.Data, st.Objects
	r.OpenMs, r.OpenMode, r.ScannedMiB = openMs, st.OpenMode, float64(st.ScannedBytes)/(1<<20)
	r.gauges()
	r.CacheMiB = r.RSSMiB - rss0 // RSS added by opening
	if st.Objects != m.N {
		return fmt.Errorf("opened with %d objects, wrote %d", st.Objects, m.N)
	}
	emit(r)

	// cold random reads
	rng := rand.New(rand.NewPCG(*seed, 77))
	nr := min(*reads, m.N)
	lat := make([]time.Duration, 0, nr)
	var el time.Duration
	var bytes int64
	hits := 0
	c0 := cpuSeconds()
	for j := 0; j < nr; j++ {
		k := kf.key(rng.IntN(m.N))
		t := time.Now()
		d, err := s.Get(k)
		dt := time.Since(t)
		el += dt
		lat = append(lat, dt)
		if err == nil {
			hits++
			bytes += int64(len(d))
		}
	}
	r2 := base("read_random")
	r2.DataBytes, r2.Objects = m.Data, m.N
	r2.latencies(lat, el.Seconds(), c0, bytes)
	r2.HitRate = float64(hits) / float64(nr)
	// sample: regenerate and compare byte for byte (benchmark data and index agree)
	for j := 0; j < min(*sample, m.N); j++ {
		i := rng.IntN(m.N)
		want := object(i, m.Seed)
		got, err := s.Get(kf.key(i))
		switch {
		case err != nil:
			r2.Missing++
		case string(got) != string(want):
			r2.Mismatched++
		default:
			r2.Verified++
		}
	}
	r2.gauges()
	s.Close() // in scan mode IndexSnapshot is off, so the snapshot under test is kept
	emit(r2)
	if r2.Mismatched > 0 || r2.Missing > 0 {
		return fmt.Errorf("sample check: %d mismatched, %d missing", r2.Mismatched, r2.Missing)
	}
	return nil
}

func verifyPhase() error {
	_, m, err := openKeys()
	if err != nil {
		return err
	}
	s, openMs, err := openStore(m, true)
	if err != nil {
		return err
	}
	c0, t := cpuSeconds(), time.Now()
	checked, removed, err := s.Verify()
	if err != nil {
		return err
	}
	r := base("verify")
	r.DataBytes, r.Objects, r.OpenMs = m.Data, checked, openMs
	r.Ops, r.Seconds, r.CPUSeconds = checked, time.Since(t).Seconds(), cpuSeconds()-c0
	r.OpsPerSec, r.MBps = float64(checked)/r.Seconds, float64(m.Data)/r.Seconds/1e6
	r.Mismatched, r.Verified = removed, checked-removed
	r.gauges()
	s.Close()
	emit(r)
	if checked != m.N || removed != 0 {
		return fmt.Errorf("verify: %d checked (want %d), %d removed", checked, m.N, removed)
	}
	return nil
}

func capacityPhase() error {
	kf, m, err := openKeys()
	if err != nil {
		return err
	}
	if *dropCache {
		pagecache.DropFiles(cacheDir())
	}
	c := storeConfig(m)
	c.MaxBytes = m.Data / 2 // evicts about half on open
	c.SegmentBytes = min(c.SegmentBytes, c.MaxBytes/4)
	t := time.Now()
	s, err := store.OpenPack(c)
	if err != nil {
		return err
	}
	openMs := float64(time.Since(t).Microseconds()) / 1e3
	zr := newZipf(m.N, *seed)
	nr := min(*reads, m.N)
	lat := make([]time.Duration, 0, nr)
	var el time.Duration
	hits := 0
	c0 := cpuSeconds()
	for j := 0; j < nr; j++ {
		i := m.N - 1 - zr.next()
		k := kf.key(i)
		t := time.Now()
		_, err := s.Get(k)
		if err != nil {
			s.Put(object(i, m.Seed))
		} else {
			hits++
		}
		dt := time.Since(t)
		el += dt
		lat = append(lat, dt)
	}
	st := s.Stats()
	r := base("capacity")
	r.DataBytes, r.Objects, r.OpenMs = m.Data, st.Objects, openMs
	r.latencies(lat, el.Seconds(), c0, 0)
	r.HitRate = float64(hits) / float64(nr)
	r.Evictions, r.HotCopies, r.CacheMiB = st.Evictions, st.HotCopies, float64(st.DiskBytes)/(1<<20)
	r.gauges()
	s.Close()
	emit(r)
	if st.DiskBytes > c.MaxBytes {
		return fmt.Errorf("capacity: disk %d > limit %d", st.DiskBytes, c.MaxBytes)
	}
	return nil
}

// zipf draws ranks 0..n-1, rank 0 most likely (s = 1.1), from its own PCG.
type zipf struct{ z *rand.Zipf }

func newZipf(n int, s uint64) *zipf {
	return &zipf{rand.NewZipf(rand.New(rand.NewPCG(s, 99)), 1.1, 1, uint64(n-1))}
}

func (z *zipf) next() int { return int(z.z.Uint64()) }

// summarize prints the median and min-max of the main figures per phase.
func summarize() error {
	b, err := os.ReadFile(*in)
	if err != nil {
		return err
	}
	groups := map[string][]Record{}
	var order []string
	for _, l := range strings.Split(string(b), "\n") {
		var r Record
		if json.Unmarshal([]byte(l), &r) != nil {
			continue
		}
		k := r.Phase + "|" + r.Index
		if r.Phase != "open" && r.Phase != "read_random" {
			k = r.Phase
		}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], r)
	}
	med := func(rs []Record, f func(Record) float64) string {
		v := make([]float64, len(rs))
		for i, r := range rs {
			v[i] = f(r)
		}
		sort.Float64s(v)
		if len(v) == 1 {
			return fmt.Sprintf("%.1f", v[0])
		}
		return fmt.Sprintf("%.1f (%.1f–%.1f)", v[len(v)/2], v[0], v[len(v)-1])
	}
	fmt.Println("| phase | n | ops/s | p50 µs | p95 µs | p99 µs | open ms | scanned MiB | RSS MiB | heap MiB | swap MiB | disk MiB | snapshot MiB | other |")
	fmt.Println("|---|---|---|---|---|---|---|---|---|---|---|---|---|---|")
	for _, k := range order {
		rs := groups[k]
		r0 := rs[0]
		other := ""
		switch r0.Phase {
		case "write":
			other = fmt.Sprintf("%d objects, %.0f MiB; snapshot writes %s, written %s MiB in %s s, close %s ms", r0.Objects, float64(r0.DataBytes)/(1<<20),
				med(rs, func(r Record) float64 { return float64(r.SnapshotWrites) }), med(rs, func(r Record) float64 { return r.SnapshotWriteMiB }),
				med(rs, func(r Record) float64 { return r.SnapshotSeconds }), med(rs, func(r Record) float64 { return r.CloseMs }))
		case "open":
			other = "mode " + r0.OpenMode + ", RSS added by open " + med(rs, func(r Record) float64 { return r.CacheMiB }) + " MiB"
		case "read_random":
			other = fmt.Sprintf("hit %s%%, sample verified %d/%d, page cache %s", med(rs, func(r Record) float64 { return r.HitRate * 100 }), r0.Verified, r0.Verified+r0.Mismatched+r0.Missing, r0.PageCache)
		case "verify":
			other = fmt.Sprintf("%d objects, %s removed, %s MB/s", r0.Objects, med(rs, func(r Record) float64 { return float64(r.Mismatched) }), med(rs, func(r Record) float64 { return r.MBps }))
		case "capacity":
			other = fmt.Sprintf("hit %s%%, evicted %s, hot copies %s, cache %s MiB", med(rs, func(r Record) float64 { return r.HitRate * 100 }),
				med(rs, func(r Record) float64 { return float64(r.Evictions) }), med(rs, func(r Record) float64 { return float64(r.HotCopies) }), med(rs, func(r Record) float64 { return r.CacheMiB }))
		}
		name := r0.Phase
		if r0.Phase == "open" || r0.Phase == "read_random" {
			name += " (" + r0.Index + ")"
		}
		fmt.Printf("| %s | %d | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n", name, len(rs),
			med(rs, func(r Record) float64 { return r.OpsPerSec }), med(rs, func(r Record) float64 { return r.P50us }),
			med(rs, func(r Record) float64 { return r.P95us }), med(rs, func(r Record) float64 { return r.P99us }),
			med(rs, func(r Record) float64 { return r.OpenMs }), med(rs, func(r Record) float64 { return r.ScannedMiB }),
			med(rs, func(r Record) float64 { return r.RSSMiB }), med(rs, func(r Record) float64 { return r.HeapMiB }),
			med(rs, func(r Record) float64 { return r.SwapUsedMiB }), med(rs, func(r Record) float64 { return r.DiskAllocMiB }),
			med(rs, func(r Record) float64 { return r.SnapshotMiB }), other)
	}
	return nil
}
