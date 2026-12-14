package relay

import (
	"testing"
	"time"
)

func TestLatHist(t *testing.T) {
	var h LatHist
	if h.Quantile(0.99) != 0 {
		t.Fatal("empty")
	}
	for i := 0; i < 990; i++ {
		h.Observe(100 * time.Microsecond)
	}
	for i := 0; i < 10; i++ {
		h.Observe(5 * time.Millisecond)
	}
	p50, p99, p999 := h.Quantile(0.5), h.Quantile(0.99), h.Quantile(0.999)
	if p50 < 100*time.Microsecond || p50 > 130*time.Microsecond {
		t.Fatalf("p50 %v", p50)
	}
	if p99 > 130*time.Microsecond {
		t.Fatalf("p99 %v should still be the fast samples", p99)
	}
	if p999 < 5*time.Millisecond || p999 > 6500*time.Microsecond {
		t.Fatalf("p99.9 %v", p999)
	}
	if h.Max() != 5*time.Millisecond || h.Count() != 1000 {
		t.Fatalf("max %v count %d", h.Max(), h.Count())
	}
	for _, d := range []time.Duration{0, 1, time.Microsecond, 3 * time.Microsecond, time.Hour} {
		h.Observe(d) // no panic at the edges
	}
}
