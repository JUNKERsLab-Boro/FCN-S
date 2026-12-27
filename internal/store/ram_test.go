package store

import (
	"container/list"
	"math/rand"
	"testing"
)

// lruRef is the previous policy, kept to measure the new one against.
type lruRef struct {
	max, bytes int64
	ll         *list.List
	m          map[Key]*list.Element
}
type lruEnt struct {
	k Key
	n int
}

func newLRURef(max int64) *lruRef {
	return &lruRef{max: max, ll: list.New(), m: map[Key]*list.Element{}}
}
func (c *lruRef) get(k Key) bool {
	if e, ok := c.m[k]; ok {
		c.ll.MoveToFront(e)
		return true
	}
	return false
}
func (c *lruRef) add(k Key, n int) {
	if _, ok := c.m[k]; ok {
		return
	}
	c.m[k] = c.ll.PushFront(&lruEnt{k, n})
	c.bytes += int64(n)
	for c.bytes > c.max {
		l := c.ll.Back()
		c.bytes -= int64(l.Value.(*lruEnt).n)
		delete(c.m, l.Value.(*lruEnt).k)
		c.ll.Remove(l)
	}
}

func keyN(i int) Key { return KeyOf([]byte{byte(i), byte(i >> 8), byte(i >> 16), byte(i >> 24), 'k'}) }

func TestRAMCacheBoundsAndRemove(t *testing.T) {
	c := newRAMCache(100 << 10)
	r := rand.New(rand.NewSource(1))
	for i := 0; i < 20000; i++ {
		k := keyN(r.Intn(5000))
		if _, ok := c.get(k); !ok {
			c.add(k, make([]byte, 1000+r.Intn(3000)))
		}
		if i%7 == 0 {
			c.remove(keyN(r.Intn(5000)))
		}
		if c.bytes > c.max {
			t.Fatalf("over budget: %d > %d", c.bytes, c.max)
		}
		if i%1000 == 0 {
			var sum int64
			for _, e := range c.byKey {
				sum += int64(len(e.Value.(*ramEntry).data))
			}
			if sum != c.bytes || sum != c.winB+c.probB+c.protB {
				t.Fatalf("accounting: sum %d bytes %d segs %d", sum, c.bytes, c.winB+c.probB+c.protB)
			}
		}
	}
	// huge objects are refused
	c.add(keyN(1), make([]byte, 60<<10))
	if _, ok := c.get(keyN(1)); ok {
		t.Fatal("object over a quarter of the budget cached")
	}
}

// A popular working set plus a long scan of one-time keys: the sketch keeps the
// popular keys; plain LRU loses them to the scan.
func TestRAMCacheResistsScans(t *testing.T) {
	const obj = 2000
	budget := int64(300 * obj)
	nc, lru := newRAMCache(budget), newLRURef(budget)
	r := rand.New(rand.NewSource(2))
	zipf := rand.NewZipf(r, 1.2, 1, 199) // 200 popular keys
	var ncHit, lruHit, reads int
	scanKey := 1000000
	for i := 0; i < 200000; i++ {
		var k Key
		if i%3 == 2 { // one third of the traffic is a scan of never-repeated keys
			scanKey++
			k = keyN(scanKey)
		} else {
			k = keyN(int(zipf.Uint64()))
		}
		reads++
		if _, ok := nc.get(k); ok {
			ncHit++
		} else {
			nc.add(k, make([]byte, obj))
		}
		if lru.get(k) {
			lruHit++
		} else {
			lru.add(k, obj)
		}
	}
	t.Logf("hit rate: W-TinyLFU %.1f%%  LRU %.1f%%  (rejects %d)", 100*float64(ncHit)/float64(reads), 100*float64(lruHit)/float64(reads), nc.Rejects)
	if ncHit <= lruHit {
		t.Fatalf("no better than LRU under a scan: %d vs %d", ncHit, lruHit)
	}
}

// With no scan and a working set that fits, nothing is lost compared to LRU.
func TestRAMCacheFittingSetKeepsEverything(t *testing.T) {
	c := newRAMCache(1 << 20)
	for i := 0; i < 100; i++ {
		c.add(keyN(i), make([]byte, 2000))
	}
	for i := 0; i < 100; i++ {
		if _, ok := c.get(keyN(i)); !ok {
			t.Fatalf("key %d lost with plenty of room", i)
		}
	}
}
