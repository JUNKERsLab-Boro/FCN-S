package relay

import (
	"math/bits"
	"sync/atomic"
	"time"
)

// LatHist is a lock-free latency histogram: 4 buckets per octave starting at
// 1 µs (about 19% resolution), for measuring the time FCN-S itself adds.
type LatHist struct {
	b   [4 * 40]atomic.Uint64
	max atomic.Int64 // ns
}

func latIndex(d time.Duration) int {
	us := uint64(d / time.Microsecond)
	if us < 1 {
		return 0
	}
	oct := bits.Len64(us) - 1
	frac := 0
	if oct >= 2 {
		frac = int(us>>(oct-2)) & 3
	} else if oct == 1 {
		frac = int(us&1) << 1
	}
	i := oct*4 + frac
	if i >= 4*40 {
		i = 4*40 - 1
	}
	return i
}

// latUpper is the upper bound of bucket i.
func latUpper(i int) time.Duration {
	oct, frac := i/4, i%4
	base := uint64(1) << oct
	step := base / 4
	if step == 0 {
		step = 1
	}
	return time.Duration(base+uint64(frac+1)*step) * time.Microsecond
}

// Observe records one sample.
func (h *LatHist) Observe(d time.Duration) {
	h.b[latIndex(d)].Add(1)
	for {
		m := h.max.Load()
		if int64(d) <= m || h.max.CompareAndSwap(m, int64(d)) {
			return
		}
	}
}

// Count is the number of samples.
func (h *LatHist) Count() uint64 {
	var n uint64
	for i := range h.b {
		n += h.b[i].Load()
	}
	return n
}

// Quantile returns an upper bound of the q-quantile (0 with no samples).
func (h *LatHist) Quantile(q float64) time.Duration {
	n := h.Count()
	if n == 0 {
		return 0
	}
	want := uint64(float64(n)*q + 0.999999)
	if want < 1 {
		want = 1
	}
	var c uint64
	for i := range h.b {
		c += h.b[i].Load()
		if c >= want {
			return latUpper(i)
		}
	}
	return time.Duration(h.max.Load())
}

// Max is the largest sample.
func (h *LatHist) Max() time.Duration { return time.Duration(h.max.Load()) }
