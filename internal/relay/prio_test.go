package relay

import (
	"bytes"
	"sort"
	"testing"
)

// With the priority connection every frame still arrives exactly once, intact.
func TestPrioConnectionIntegrity(t *testing.T) {
	r := newRig(t)
	r.stopGateway()
	r.stopOrigin()
	r.originLn = nil
	r.prio = true
	r.startOrigin()
	r.startGateway()
	sc := serverScript{keepalives: true, chunks: [][3]int{{0, 0, 1}, {1, 0, 1}, {0, 1, 1}, {1, 1, 1}}}
	r.srv.setScript(sc)
	for round := 0; round < 20; round++ {
		a, b := splitFrames(t, r.login()), splitFrames(t, sc.bytes())
		sort.Slice(a, func(i, j int) bool { return bytes.Compare(a[i], a[j]) < 0 })
		sort.Slice(b, func(i, j int) bool { return bytes.Compare(b[i], b[j]) < 0 })
		if len(a) != len(b) {
			t.Fatalf("round %d: %d frames, want %d", round, len(a), len(b))
		}
		for i := range a {
			if !bytes.Equal(a[i], b[i]) {
				t.Fatalf("round %d: frame %d differs", round, i)
			}
		}
	}
	t.Logf("keep alives over the priority connection: %d of %d", r.gw.Stats.PrioWrites.Load(), r.origin.Stats.PrioFrames.Load())
	if r.gw.Stats.PrioWrites.Load() == 0 || r.gw.Stats.Errors.Load() != 0 {
		t.Fatalf("prio writes %d, errors %d", r.gw.Stats.PrioWrites.Load(), r.gw.Stats.Errors.Load())
	}
}
