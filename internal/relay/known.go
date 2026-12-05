package relay

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"fcns/internal/wire"
)

// Known is the origin's record of which objects the gateway confirmed it
// cached (STORED), for one gateway cache (epoch). The origin sends a
// reference only for these; if the gateway lost one meanwhile it asks for
// the data (WANT), so a stale entry costs a round trip, never wrong data.
// Entries are 16-byte key prefixes (the gateway checks the full key).
//
// File (atomic replace): "FCSK" | version u32 | epoch [16] | count u32 |
// prefixes [16]*count | CRC-32C u32.
type Known struct {
	mu    sync.Mutex
	epoch [16]byte
	m     map[[16]byte]struct{}
	max   int
	path  string
	dirty bool
}

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// LoadKnown reads path (missing or unusable: start empty). max bounds the
// number of entries (oldest are not tracked; a random one is dropped).
func LoadKnown(path string, max int) *Known {
	k := &Known{m: make(map[[16]byte]struct{}), max: max, path: path}
	if path == "" {
		return k
	}
	b, err := os.ReadFile(path)
	if err != nil || len(b) < 4+4+16+4+4 || string(b[:4]) != "FCSK" || binary.BigEndian.Uint32(b[4:]) != 1 {
		return k
	}
	body, sum := b[:len(b)-4], binary.BigEndian.Uint32(b[len(b)-4:])
	n := int(binary.BigEndian.Uint32(b[24:]))
	if crc32.Checksum(body, castagnoli) != sum || len(body) != 28+16*n {
		return k
	}
	copy(k.epoch[:], b[8:24])
	for i := 0; i < n && i < max; i++ {
		var p [16]byte
		copy(p[:], body[28+16*i:])
		k.m[p] = struct{}{}
	}
	return k
}

// Epoch switches to the gateway cache identified by e; a different cache
// starts from nothing.
func (k *Known) Epoch(e [16]byte) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if e != k.epoch {
		k.epoch = e
		k.m = make(map[[16]byte]struct{})
		k.dirty = true
	}
}

func (k *Known) Has(key [32]byte) bool {
	var p [16]byte
	copy(p[:], key[:16])
	k.mu.Lock()
	defer k.mu.Unlock()
	_, ok := k.m[p]
	return ok
}

func (k *Known) Add(key [32]byte) {
	var p [16]byte
	copy(p[:], key[:16])
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, ok := k.m[p]; ok {
		return
	}
	if len(k.m) >= k.max {
		for x := range k.m { // drop one; the gateway may have evicted it anyway
			delete(k.m, x)
			break
		}
	}
	k.m[p] = struct{}{}
	k.dirty = true
}

// Forget drops a key the gateway reported missing.
func (k *Known) Forget(key [32]byte) {
	var p [16]byte
	copy(p[:], key[:16])
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.m, p)
	k.dirty = true
}

func (k *Known) Len() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.m)
}

// Save writes the set atomically if it changed.
func (k *Known) Save() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.path == "" || !k.dirty {
		return nil
	}
	tmp := k.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	crc := crc32.New(castagnoli)
	w := bufio.NewWriter(io.MultiWriter(f, crc))
	var h [28]byte
	copy(h[:4], "FCSK")
	binary.BigEndian.PutUint32(h[4:], 1)
	copy(h[8:24], k.epoch[:])
	binary.BigEndian.PutUint32(h[24:], uint32(len(k.m)))
	w.Write(h[:])
	for p := range k.m {
		w.Write(p[:])
	}
	if err := w.Flush(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	f.Write(binary.BigEndian.AppendUint32(nil, crc.Sum32()))
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	f.Close()
	if err := os.Rename(tmp, k.path); err != nil {
		os.Remove(tmp)
		return err
	}
	if d, err := os.Open(filepath.Dir(k.path)); err == nil {
		d.Sync()
		d.Close()
	}
	k.dirty = false
	return nil
}

var errClosed = errors.New("relay: closed")

// wireNames names message types for counters.
var wireNames = map[int]string{wire.TRaw: "Raw", wire.TRef: "Ref", wire.TData: "Data", wire.TAck: "Ack",
	wire.TWant: "Want", wire.TStored: "Stored", wire.TClose: "Close"}

// AddWireCounts adds the per-type tunnel byte counters to m as Wire<Type>.
func AddWireCounts(m map[string]uint64, c *[wire.TypeCount]atomic.Uint64) map[string]uint64 {
	for t := range c {
		if v := c[t].Load(); v > 0 {
			name, ok := wireNames[t]
			if !ok {
				name = fmt.Sprint(t)
			}
			m["Wire"+name] = v
		}
	}
	return m
}
