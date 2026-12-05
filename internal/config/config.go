// Package config reads FCN-S configuration files (YAML).
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"fcns/internal/store"
)

// Size is a byte count written as an integer or with a unit: "16MiB", "2GiB",
// "512KiB" (binary units) or "5GB" (decimal).
type Size int64

func (s *Size) UnmarshalYAML(n *yaml.Node) error {
	v, err := ParseSize(n.Value)
	if err != nil {
		return err
	}
	*s = Size(v)
	return nil
}

// ParseSize parses a Size.
func ParseSize(v string) (int64, error) {
	v = strings.TrimSpace(v)
	units := []struct {
		suffix string
		mult   int64
	}{{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"TiB", 1 << 40},
		{"KB", 1e3}, {"MB", 1e6}, {"GB", 1e9}, {"TB", 1e12}, {"B", 1}}
	for _, u := range units {
		if strings.HasSuffix(v, u.suffix) {
			n, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(v, u.suffix)), 64)
			if err != nil || n < 0 {
				return 0, fmt.Errorf("bad size %q", v)
			}
			return int64(n * float64(u.mult)), nil
		}
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("bad size %q", v)
	}
	return n, nil
}

// Cache configures the persistent cache.
type Cache struct {
	Dir             string  `yaml:"dir"`
	Store           string  `yaml:"store"` // pack (default) or files
	MaxBytes        Size    `yaml:"max_bytes"`
	MinFreeBytes    Size    `yaml:"min_free_bytes"`
	SegmentBytes    Size    `yaml:"segment_bytes"`
	MaxObject       Size    `yaml:"max_object"`
	RAMCacheBytes   Size    `yaml:"ram_cache_bytes"`
	IndexMaxEntries int     `yaml:"index_max_entries"`
	HotCopyFraction float64 `yaml:"hot_copy_fraction"`
	Sync            string  `yaml:"sync"`
	VerifyHash      *bool   `yaml:"verify_hash"`
	VerifyOnOpen    *bool   `yaml:"verify_on_open"`
	// IndexSnapshot / SnapshotInterval: pack index snapshot (default on, 1m)
	IndexSnapshot    *bool         `yaml:"index_snapshot"`
	SnapshotInterval time.Duration `yaml:"snapshot_interval"`
}

// File is the whole configuration file.
type File struct {
	Cache Cache `yaml:"cache"`
}

// Load reads and checks a configuration file.
func Load(path string) (*File, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f File
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if f.Cache.Dir == "" {
		return nil, fmt.Errorf("%s: cache.dir is required", path)
	}
	if f.Cache.Store != "" && f.Cache.Store != "pack" && f.Cache.Store != "files" {
		return nil, fmt.Errorf("%s: cache.store must be pack or files", path)
	}
	return &f, nil
}

// StoreConfig converts the cache section for the store package.
func (c Cache) StoreConfig() store.Config {
	return store.Config{
		Dir: c.Dir, MaxBytes: int64(c.MaxBytes), MinFreeBytes: int64(c.MinFreeBytes),
		SegmentBytes: int64(c.SegmentBytes), MaxObject: int(c.MaxObject),
		RAMCacheBytes: int64(c.RAMCacheBytes), IndexMaxEntries: c.IndexMaxEntries,
		HotCopyFraction: c.HotCopyFraction, Sync: c.Sync,
		VerifyHash: c.VerifyHash, VerifyOnOpen: c.VerifyOnOpen,
		IndexSnapshot: c.IndexSnapshot, SnapshotInterval: c.SnapshotInterval,
	}
}

// Open opens the configured store.
func (c Cache) Open() (store.Store, error) {
	if c.Store == "files" {
		return store.OpenFiles(c.StoreConfig())
	}
	return store.OpenPack(c.StoreConfig())
}
