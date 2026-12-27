package store

import (
	"container/list"
	"encoding/binary"
)

// ramCache is the byte-bounded RAM tier (L2) in front of the disk store. It
// is a W-TinyLFU cache: a small admission window (LRU), then a main area
// split into a probation and a protected segment (SLRU). A key leaving the
// window is admitted to the main area only if a count-min sketch says it was
// requested more often than the key it would replace, so a burst of
// never-again chunks (a player flying over new terrain) cannot push out the
// chunks many players come back to. Recency still decides within a segment,
// and the sketch is halved regularly so old popularity fades.
//
// Not safe for concurrent use; the stores call it under their own lock.
type ramCache struct {
	max   int64
	bytes int64 // total bytes held

	win, prob, prot       *list.List
	winB, probB, protB    int64
	winMax, protMax       int64
	byKey                 map[Key]*list.Element
	sk                    sketch
	Hits, Misses, Rejects uint64 // counters (tests, stats)
}

type ramEntry struct {
	k    Key
	data []byte
	seg  *list.List // which list the element is in
}

func newRAMCache(max int64) *ramCache {
	c := &ramCache{max: max, win: list.New(), prob: list.New(), prot: list.New(), byKey: make(map[Key]*list.Element)}
	c.winMax = max / 100
	if c.winMax < 1 {
		c.winMax = 1
	}
	c.protMax = (max - c.winMax) * 8 / 10
	c.sk.init(int(max / 2048))
	return c
}

func (c *ramCache) get(k Key) ([]byte, bool) {
	c.sk.touch(k)
	e, ok := c.byKey[k]
	if !ok {
		c.Misses++
		return nil, false
	}
	c.Hits++
	en := e.Value.(*ramEntry)
	switch en.seg {
	case c.win:
		c.win.MoveToFront(e)
	case c.prot:
		c.prot.MoveToFront(e)
	case c.prob: // second use: promote
		c.prob.Remove(e)
		c.probB -= int64(len(en.data))
		en.seg = c.prot
		c.byKey[k] = c.prot.PushFront(en)
		c.protB += int64(len(en.data))
		for c.protB > c.protMax { // demote the least recent protected key
			last := c.prot.Back()
			d := last.Value.(*ramEntry)
			c.prot.Remove(last)
			c.protB -= int64(len(d.data))
			d.seg = c.prob
			c.byKey[d.k] = c.prob.PushFront(d)
			c.probB += int64(len(d.data))
		}
	}
	return en.data, true
}

// add keeps data (not copied) if it fits in a quarter of the budget.
func (c *ramCache) add(k Key, data []byte) {
	if c.max <= 0 || int64(len(data)) > c.max/4 {
		return
	}
	c.sk.touch(k)
	if e, ok := c.byKey[k]; ok {
		en := e.Value.(*ramEntry)
		if en.seg == c.win {
			c.win.MoveToFront(e)
		}
		return
	}
	en := &ramEntry{k: k, data: data, seg: c.win}
	c.byKey[k] = c.win.PushFront(en)
	c.winB += int64(len(data))
	c.bytes += int64(len(data))
	c.rebalance()
}

func (c *ramCache) rebalance() {
	for c.winB > c.winMax && c.win.Len() > 1 {
		last := c.win.Back()
		cand := last.Value.(*ramEntry)
		c.win.Remove(last)
		c.winB -= int64(len(cand.data))
		cand.seg = c.prob
		c.byKey[cand.k] = c.prob.PushFront(cand)
		c.probB += int64(len(cand.data))
	}
	// over budget: the key that would be evicted (probation's oldest) competes
	// with the newest probation entry (the one just admitted from the window)
	for c.bytes > c.max {
		victim := c.prob.Back()
		if victim == nil { // nothing in probation: shrink the window or protected
			if last := c.prot.Back(); last != nil {
				c.drop(last)
			} else if last := c.win.Back(); last != nil {
				c.drop(last)
			} else {
				return
			}
			continue
		}
		newest := c.prob.Front()
		if newest != victim && c.sk.freq(newest.Value.(*ramEntry).k) < c.sk.freq(victim.Value.(*ramEntry).k) {
			c.Rejects++
			c.drop(newest) // the newcomer is less popular than the oldest resident
		} else {
			c.drop(victim)
		}
	}
}

func (c *ramCache) drop(e *list.Element) {
	en := e.Value.(*ramEntry)
	n := int64(len(en.data))
	switch en.seg {
	case c.win:
		c.winB -= n
	case c.prob:
		c.probB -= n
	case c.prot:
		c.protB -= n
	}
	en.seg.Remove(e)
	delete(c.byKey, en.k)
	c.bytes -= n
}

func (c *ramCache) remove(k Key) {
	if e, ok := c.byKey[k]; ok {
		c.drop(e)
	}
}

// sketch is a count-min sketch of 4-bit-saturating counters (kept in bytes
// for simplicity), 4 rows, halved every 10*width increments.
type sketch struct {
	rows  [4][]uint8
	mask  uint64
	adds  int
	reset int
}

func (s *sketch) init(width int) {
	w := 1024
	for w < width {
		w <<= 1
	}
	for i := range s.rows {
		s.rows[i] = make([]uint8, w)
	}
	s.mask = uint64(w - 1)
	s.reset = 10 * w
}

func (s *sketch) idx(k Key, row int) uint64 {
	return binary.LittleEndian.Uint64(k[row*8:]) & s.mask
}

func (s *sketch) touch(k Key) {
	for i := range s.rows {
		if c := &s.rows[i][s.idx(k, i)]; *c < 15 {
			*c++
		}
	}
	if s.adds++; s.adds >= s.reset {
		s.adds = 0
		for i := range s.rows {
			for j := range s.rows[i] {
				s.rows[i][j] >>= 1
			}
		}
	}
}

func (s *sketch) freq(k Key) uint8 {
	m := uint8(255)
	for i := range s.rows {
		if c := s.rows[i][s.idx(k, i)]; c < m {
			m = c
		}
	}
	return m
}
