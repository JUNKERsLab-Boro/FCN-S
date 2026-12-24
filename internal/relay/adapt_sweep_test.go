package relay

import (
	"math"
	"math/rand"
	"os"
	"slices"
	"testing"
	"time"
)

type sweepResult struct {
	floor, util, cv, q1, q3, drain3, recover, floor2, afterStall float64
}

// sweepRun: 30 s on a 40 KB/s line, then 400 KB/s for 20 s, then 40 KB/s for 20 s,
// judged over the whole time series in 100 ms steps.
func sweepRun(tune rateTune, every, jit time.Duration, seed int64) (res sweepResult) {
	ctl := newRateControl(100_000, 20<<10, 64<<20)
	ctl.tune = tune
	v := &virtualLine{ctl: ctl, now: time.Unix(1000, 0), lineRate: 40_000, offered: 500_000,
		jitter: rand.New(rand.NewSource(seed)), jitterMax: jit, every: every}
	var rates, q1, q3 []float64
	res.drain3 = 20
	atFloor, atFloor2 := 0, 0
	res.recover = 20
	for i := 0; i < 900; i++ {
		switch i {
		case 300:
			v.lineRate = 400_000
		case 500:
			v.lineRate = 40_000
		case 700: // 3 s with nothing getting through
			v.lineRate = 0
		case 730:
			v.lineRate = 40_000
		}
		before := v.drained
		for _, d := range v.run(100 * time.Millisecond) {
			switch {
			case i >= 100 && i < 300:
				q1 = append(q1, d.Seconds())
			case i >= 500 && i < 700:
				q3 = append(q3, d.Seconds())
				if d < time.Second && res.drain3 == 20 && i > 520 {
					res.drain3 = float64(i-500) / 10
				}
			}
		}
		r := v.ctl.Rate()
		low := r > 0 && r <= 25_000
		if i < 300 {
			if low {
				atFloor++
			}
			if i >= 100 {
				rates = append(rates, r)
			}
		}
		if i >= 500 && i < 700 && low {
			atFloor2++
		}
		if i >= 730 {
			res.afterStall += (v.drained - before) / (40_000 * 17)
		}
		if i >= 300 && i < 500 && res.recover == 20 && v.drained-before >= 15_000 {
			res.recover = float64(i-299) / 10
		}
		if i == 299 {
			res.util = v.drained / (40_000 * 30)
		}
	}
	mean, sq := 0.0, 0.0
	for _, r := range rates {
		mean += r / float64(len(rates))
	}
	for _, r := range rates {
		sq += (r - mean) * (r - mean) / float64(len(rates))
	}
	slices.Sort(q1)
	slices.Sort(q3)
	res.floor, res.floor2 = float64(atFloor)/10, float64(atFloor2)/10
	res.cv = math.Sqrt(sq) / mean
	p95 := func(x []float64) float64 {
		if len(x) == 0 {
			return 99
		}
		return x[len(x)*95/100]
	}
	res.q1, res.q3 = p95(q1), p95(q3)
	return
}

// Compares controller settings; reports only. FCNS_SWEEP=1.
func TestAdaptiveSweep(t *testing.T) {
	if os.Getenv("FCNS_SWEEP") == "" {
		t.Skip("set FCNS_SWEEP=1")
	}
	const ms = time.Millisecond
	for _, c := range []struct {
		name  string
		tune  rateTune
		every time.Duration
	}{
		{"old", rateTune{0, 0 * ms, 250 * ms, 1.12}, 250 * ms},
		{"floor0.5", rateTune{0.5, 0 * ms, 250 * ms, 1.12}, 250 * ms},
		{"floor0.7", rateTune{0.7, 0 * ms, 250 * ms, 1.12}, 250 * ms},
		{"floor0.85 (default)", rateTune{0.85, 0 * ms, 250 * ms, 1.12}, 250 * ms},
		{"floor0.95", rateTune{0.95, 0 * ms, 250 * ms, 1.12}, 250 * ms},
		{"hold1s", rateTune{0, 1000 * ms, 250 * ms, 1.12}, 250 * ms},
		{"gap1s", rateTune{0, 0 * ms, 1000 * ms, 1.12}, 250 * ms},
		{"up1.05", rateTune{0, 0 * ms, 250 * ms, 1.05}, 250 * ms},
		{"up1.25", rateTune{0, 0 * ms, 250 * ms, 1.25}, 250 * ms},
		{"probe500ms", rateTune{0, 0 * ms, 250 * ms, 1.12}, 500 * ms},
		{"floor0.85+gap1s", rateTune{0.85, 0 * ms, 1000 * ms, 1.12}, 250 * ms},
		{"floor0.85+hold1s", rateTune{0.85, 1000 * ms, 250 * ms, 1.12}, 250 * ms},
		{"floor0.85+up1.25", rateTune{0.85, 0 * ms, 250 * ms, 1.25}, 250 * ms},
	} {
		var sum sweepResult
		worstFloor, worstRec, n := 0.0, 0.0, 0.0
		for _, jit := range []time.Duration{0, 10 * ms, 30 * ms} {
			for seed := int64(1); seed <= 10; seed++ {
				r := sweepRun(c.tune, c.every, jit, seed)
				sum.floor += r.floor
				sum.floor2 += r.floor2
				sum.util += r.util
				sum.afterStall += r.afterStall
				sum.cv += r.cv
				sum.q1 += r.q1
				sum.q3 += r.q3
				sum.drain3 += r.drain3
				sum.recover += r.recover
				worstFloor, worstRec, n = max(worstFloor, r.floor), max(worstRec, r.recover), n+1
			}
		}
		t.Logf("%-22s floor %4.1f/30s (worst %4.1f) after-drop %4.1f/20s util %.2f cv %.2f rtt95 slow %.2fs after-drop %.2fs drained-in %4.1fs recover %4.1fs (worst %.1f) util-after-stall %.2f",
			c.name, sum.floor/n, worstFloor, sum.floor2/n, sum.util/n, sum.cv/n, sum.q1/n, sum.q3/n, sum.drain3/n, sum.recover/n, worstRec, sum.afterStall/n)
	}
}

// On a slow line the rate must not swing down to the minimum, over the whole series.
func TestAdaptiveDoesNotCollapse(t *testing.T) {
	for _, jit := range []time.Duration{0, 10 * time.Millisecond, 30 * time.Millisecond} {
		for seed := int64(1); seed <= 5; seed++ {
			r := sweepRun(defaultTune, 0, jit, seed)
			if r.floor > 0.5 || r.recover > 6 {
				t.Errorf("jitter %v seed %d: %.1f s at the floor, recovered in %.1f s", jit, seed, r.floor, r.recover)
			}
		}
	}
}
