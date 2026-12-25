package relay

import (
	"sync"
	"time"
)

// Players who are at the same place get the same chunks at the same moment. Between the
// first DATA for a chunk and its STORED the origin would send it in full to each of them.
// On QUIC it sends a reference instead as soon as one session carries the object, and the
// gateway, which gets it from that other session, waits a moment before it asks (WANT).
// On TCP a session's DATA can sit in socket buffers for seconds, so nothing is shared there.

const (
	shareTTL  = 5 * time.Second // an object not confirmed by then is sent again
	shareWait = 3 * time.Second // how long the gateway waits for an object on its way
)

// inFlight is the origin's record of objects some session is sending.
type inFlight struct {
	mu sync.Mutex
	m  map[[32]byte]time.Time
}

func (f *inFlight) add(k [32]byte) {
	now := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.m == nil {
		f.m = map[[32]byte]time.Time{}
	}
	if len(f.m) >= 4096 { // sessions that ended leave entries behind
		for x, t := range f.m {
			if now.Sub(t) > shareTTL {
				delete(f.m, x)
			}
		}
	}
	f.m[k] = now
}

func (f *inFlight) remove(k [32]byte) { f.mu.Lock(); delete(f.m, k); f.mu.Unlock() }

func (f *inFlight) has(k [32]byte) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.m[k]
	return ok && time.Since(t) < shareTTL
}

// arrivals wakes sessions that wait for an object when any session has stored one.
type arrivals struct {
	mu sync.Mutex
	ch chan struct{} // nil: nobody waits
}

func (a *arrivals) next() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ch == nil {
		a.ch = make(chan struct{})
	}
	return a.ch
}

func (a *arrivals) notify() {
	a.mu.Lock()
	if a.ch != nil {
		close(a.ch)
		a.ch = nil
	}
	a.mu.Unlock()
}

// wait reports whether has became true within shareWait.
func (a *arrivals) wait(has func() bool) bool {
	t := time.NewTimer(shareWait)
	defer t.Stop()
	for {
		ch := a.next()
		if has() {
			return true
		}
		select {
		case <-ch:
		case <-t.C:
			return false
		}
	}
}
