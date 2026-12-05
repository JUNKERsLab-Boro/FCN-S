package store

import "container/list"

// ramCache is a byte-bounded LRU of object contents. Not safe for concurrent
// use; the stores call it under their own lock.
type ramCache struct {
	max   int64
	bytes int64
	ll    *list.List
	byKey map[Key]*list.Element
}

type ramEntry struct {
	k    Key
	data []byte
}

func newRAMCache(max int64) *ramCache {
	return &ramCache{max: max, ll: list.New(), byKey: make(map[Key]*list.Element)}
}

func (c *ramCache) get(k Key) ([]byte, bool) {
	e, ok := c.byKey[k]
	if !ok {
		return nil, false
	}
	c.ll.MoveToFront(e)
	return e.Value.(*ramEntry).data, true
}

// add keeps data (not copied) if it fits in a quarter of the budget.
func (c *ramCache) add(k Key, data []byte) {
	if c.max <= 0 || int64(len(data)) > c.max/4 {
		return
	}
	if e, ok := c.byKey[k]; ok {
		c.ll.MoveToFront(e)
		return
	}
	c.byKey[k] = c.ll.PushFront(&ramEntry{k: k, data: data})
	c.bytes += int64(len(data))
	for c.bytes > c.max {
		last := c.ll.Back()
		c.remove(last.Value.(*ramEntry).k)
	}
}

func (c *ramCache) remove(k Key) {
	if e, ok := c.byKey[k]; ok {
		c.bytes -= int64(len(e.Value.(*ramEntry).data))
		c.ll.Remove(e)
		delete(c.byKey, k)
	}
}
