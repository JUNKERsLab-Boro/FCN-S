// Package store is FCN-S's persistent, content-addressed object cache.
//
// Objects are byte strings identified by the SHA-256 of their content (Key).
// Two implementations share the Store interface:
//
//   - Pack (default): append-only segment files ("packs") with an in-memory
//     open-addressing index; eviction drops whole segments, giving recently
//     used objects a second chance by copying them forward.
//   - Files: one file per object, for comparison.
//
// Both bound disk usage (MaxBytes and a free-space floor, MinFreeBytes),
// bound RAM (index entries and a byte-bounded LRU of hot objects), survive
// restarts, detect corruption (CRC-32C per record plus SHA-256 of the
// content on every read) and are safe for concurrent use.
//
// CRC-32C only detects accidental corruption. Authenticity of keys comes from
// the authenticated FCN-S protocol that tells the cache what to store; the
// SHA-256 check on read guarantees that Get(k) returns content whose hash is
// k or nothing.
package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// Cache tiers reported by GetTier.
const (
	TierRAM  = 2
	TierDisk = 3
)

// TierGetter is implemented by stores that can say where a hit came from.
type TierGetter interface {
	GetTier(k Key) ([]byte, int, error)
}

// Key is the SHA-256 of an object's content.
type Key [32]byte

// KeyOf returns the key of data.
func KeyOf(data []byte) Key { return sha256.Sum256(data) }

func (k Key) String() string { return hex.EncodeToString(k[:]) }

// ParseKey parses a 64-digit hex key.
func ParseKey(s string) (Key, error) {
	var k Key
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != len(k) {
		return k, fmt.Errorf("store: bad key %q", s)
	}
	copy(k[:], b)
	return k, nil
}

var (
	ErrNotFound = errors.New("store: not found")
	ErrCorrupt  = errors.New("store: object corrupt (removed from the cache)")
	ErrTooLarge = errors.New("store: object larger than MaxObject")
	// ErrNoSpace: storing would break MaxBytes or MinFreeBytes even after
	// eviction. Callers treat the object as not cached (pass-through).
	ErrNoSpace = errors.New("store: no space within limits")
	ErrClosed  = errors.New("store: closed")
	ErrLocked  = errors.New("store: directory in use by another process")
)

// Sync policies for the pack store.
const (
	SyncSeal   = "seal"   // fsync when a segment is sealed and on Close (default)
	SyncAlways = "always" // fsync after every Put
	SyncNever  = "never"  // rely on recovery after a crash
)

// Config bounds a store. Zero values mean the defaults below.
type Config struct {
	Dir          string // cache directory (created if missing); only files the store created inside it are ever deleted
	MaxBytes     int64  // disk bytes for objects (default 2 GiB)
	MinFreeBytes int64  // keep at least this much free on the filesystem (default 5 GiB)
	MaxObject    int    // largest object (default 8 MiB, Minecraft's packet limit)

	SegmentBytes int64 // pack: segment size before sealing (default 64 MiB, at most MaxBytes/4)
	// IndexMaxEntries bounds the in-memory index (32-byte slots, grown as
	// needed up to IndexMaxEntries/0.85 slots). Default: MaxBytes/4096, at
	// least 4096.
	IndexMaxEntries int
	RAMCacheBytes   int64   // hot objects kept in RAM (default 16 MiB; 0 after defaults means off is not possible, use -1)
	HotCopyFraction float64 // pack: share of an evicted segment that may be copied forward (default 0.25)
	Sync            string  // pack: SyncSeal, SyncAlways or SyncNever
	VerifyHash      *bool   // check SHA-256 on every read (default true)
	VerifyOnOpen    *bool   // pack: check every scanned record's CRC when opening (default true)
	// IndexSnapshot: pack: save the index (packs/index.fcsi) on Close and on
	// segment seals, and start from it (default true).
	IndexSnapshot *bool
	// SnapshotInterval: pack: least time between snapshots written at seals
	// (default 1 minute; negative: only on Close).
	SnapshotInterval time.Duration

	// FreeSpace reports free bytes on the filesystem holding Dir. Tests
	// replace it; nil means statfs.
	FreeSpace func(dir string) (int64, error)
	// FreeCheckInterval: how long a free-space reading is reused (default 1 s).
	FreeCheckInterval time.Duration
}

const (
	defaultMaxBytes = 2 << 30
	defaultMinFree  = 5 << 30
	defaultMaxObj   = 8 << 20
	defaultSegment  = 64 << 20
	defaultRAM      = 16 << 20
)

func boolOr(p *bool, d bool) bool {
	if p == nil {
		return d
	}
	return *p
}

// withDefaults fills zero fields and checks the rest.
func (c Config) withDefaults() (Config, error) {
	if c.Dir == "" {
		return c, errors.New("store: Dir is required")
	}
	if c.MaxBytes == 0 {
		c.MaxBytes = defaultMaxBytes
	}
	if c.MinFreeBytes == 0 {
		c.MinFreeBytes = defaultMinFree
	}
	if c.MaxObject == 0 {
		c.MaxObject = defaultMaxObj
	}
	if c.SegmentBytes == 0 {
		c.SegmentBytes = min(int64(defaultSegment), c.MaxBytes/4)
	}
	if c.IndexMaxEntries == 0 {
		c.IndexMaxEntries = int(max(c.MaxBytes/4096, 4096))
	}
	if c.RAMCacheBytes == 0 {
		c.RAMCacheBytes = defaultRAM
	}
	if c.RAMCacheBytes < 0 {
		c.RAMCacheBytes = 0
	}
	if c.HotCopyFraction == 0 {
		c.HotCopyFraction = 0.25
	}
	if c.Sync == "" {
		c.Sync = SyncSeal
	}
	if c.SnapshotInterval == 0 {
		c.SnapshotInterval = time.Minute
	}
	if c.FreeCheckInterval == 0 {
		c.FreeCheckInterval = time.Second
	}
	if c.FreeSpace == nil {
		c.FreeSpace = statfsFree
	}
	switch {
	case c.MaxBytes < 1<<20:
		return c, errors.New("store: MaxBytes must be at least 1 MiB")
	case c.MinFreeBytes < 0:
		return c, errors.New("store: MinFreeBytes must not be negative")
	case c.MaxObject < 1 || int64(c.MaxObject) > c.SegmentBytes-recordHeaderLen:
		return c, fmt.Errorf("store: MaxObject must be 1..%d (segment size minus header)", c.SegmentBytes-recordHeaderLen)
	case c.SegmentBytes > c.MaxBytes/4:
		return c, errors.New("store: SegmentBytes must be at most MaxBytes/4")
	case c.HotCopyFraction < 0 || c.HotCopyFraction > 0.5:
		return c, errors.New("store: HotCopyFraction must be 0..0.5")
	case c.Sync != SyncSeal && c.Sync != SyncAlways && c.Sync != SyncNever:
		return c, fmt.Errorf("store: unknown Sync %q", c.Sync)
	}
	return c, nil
}

// Stats are cumulative since Open, except the gauges at the end.
type Stats struct {
	Hits, Misses   uint64 // Get results (a corrupt object counts as a miss)
	RAMHits        uint64 // hits answered from the RAM cache
	Puts, PutBytes uint64 // objects newly stored
	Duplicates     uint64 // Put of an object already present
	Rejected       uint64 // Put refused (ErrNoSpace, ErrTooLarge)
	Deletes        uint64
	Evictions      uint64 // objects dropped to respect a limit
	EvictedBytes   uint64
	HotCopies      uint64 // objects copied forward when their segment was evicted
	Corrupt        uint64 // objects found corrupt (on read or when opening)
	RecoveredBytes uint64 // bytes cut from torn segment tails when opening
	OpenDuration   time.Duration
	// pack: how the last open restored the index
	OpenMode         string // "snapshot" or "scan"
	SnapshotSegments int    // segments trusted from the snapshot
	ScannedBytes     uint64 // segment bytes read while opening
	// pack: snapshot writes since open
	SnapshotWrites    uint64
	SnapshotBytes     uint64 // total bytes written to snapshots
	LastSnapshotBytes int64
	SnapshotTime      time.Duration
	SnapshotErrors    uint64

	// gauges
	Objects   int
	DiskBytes int64 // bytes in segment/object files
	LiveBytes int64 // payload bytes of indexed objects
	Segments  int
	IndexCap  int   // index slots
	RAMBytes  int64 // payload bytes in the RAM cache
}

// HitRate is Hits/(Hits+Misses), or 0.
func (s Stats) HitRate() float64 {
	if s.Hits+s.Misses == 0 {
		return 0
	}
	return float64(s.Hits) / float64(s.Hits+s.Misses)
}

// Store is a bounded, persistent, content-addressed cache.
type Store interface {
	// Put stores data (copied) and returns its key. Storing an object that
	// is already present only refreshes its recency.
	Put(data []byte) (Key, error)
	// Get returns the content of k. The returned slice must not be modified.
	Get(k Key) ([]byte, error)
	// Has reports whether k is indexed (it may still turn out corrupt on Get).
	Has(k Key) bool
	// Delete removes k (an invalidation); it is not an error if k is absent.
	Delete(k Key) error
	Stats() Stats
	// Verify reads every indexed object, checks its CRC and SHA-256 and
	// removes the ones that fail. It returns the numbers checked and removed.
	Verify() (checked, removed int, err error)
	Close() error
}

// KeyPutter is a Store that can skip hashing an object whose key was just verified.
type KeyPutter interface {
	PutKey(k Key, data []byte) (Key, error)
}
