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

// Gateway configures fcns-gateway (VPS).
type Gateway struct {
	Listen           string        `yaml:"listen"`      // where the proxy (Velocity) connects, e.g. 127.0.0.1:25587
	OriginAddr       string        `yaml:"origin_addr"` // fcns-origin over WireGuard
	AuthKeyFile      string        `yaml:"auth_key_file"`
	MaxConns         int           `yaml:"max_conns"`
	QueueMax         Size          `yaml:"queue_max"`
	IdleTimeout      time.Duration `yaml:"idle_timeout"`
	HandshakeTimeout time.Duration `yaml:"handshake_timeout"`
	MaxVersion       int           `yaml:"max_version"` // cap on the tunnel version (0: newest); 2 pins the older protocol
	// Transport to the origin: tcp (default) or quic (UDP). QuicAddr is the origin's
	// quic_listen (default: origin_addr, that is the same port number over UDP).
	Transport string `yaml:"transport"`
	QuicAddr  string `yaml:"quic_addr"`
	// QuicConnections: n: all players share n QUIC connections (default 1); 0: one per player.
	QuicConnections *int `yaml:"quic_connections"`
	// ControlStream sends Keep Alives on their own prioritized stream (quic only; default true).
	ControlStream *bool `yaml:"control_stream"`
	// Congestion for what the gateway sends: bbr (default) or reno (quic only).
	Congestion string `yaml:"congestion"`
	// TCPFallback (default true): new sessions use TCP to origin_addr while QUIC fails;
	// QuicTimeout is how long a session tries QUIC first (default 3s).
	TCPFallback *bool         `yaml:"tcp_fallback"`
	QuicTimeout time.Duration `yaml:"quic_timeout"`
	// DownlinkRate paces each player's downstream to this many bytes per
	// second and lets Keep Alives overtake queued bulk (default 0: off, e.g. 400KiB).
	DownlinkRate  Size `yaml:"downlink_rate"`
	DownlinkQueue Size `yaml:"downlink_queue"`
	// DownlinkAuto adapts each player's rate to its line from measured round trips
	// (downlink_rate is then the starting rate, default 100KiB); downlink_min and
	// downlink_max bound it, downlink_total is shared among the players with bulk queued.
	DownlinkAuto bool `yaml:"downlink_auto"`
	// DownlinkAutoListen is a second address (e.g. 127.0.0.1:25588) whose connections are
	// paced with downlink_auto while the main listener stays unpaced: route only the
	// lines that need it there. Empty (default): none.
	DownlinkAutoListen string `yaml:"downlink_auto_listen"`
	DownlinkMin        Size   `yaml:"downlink_min"`
	DownlinkMax        Size   `yaml:"downlink_max"`
	DownlinkTotal      Size   `yaml:"downlink_total"`
	// DownlinkMaxWait: queued data is worked off in about this long even when the
	// controller wants a lower rate (default 0: off; a floor lets the queue on a slow line grow).
	DownlinkMaxWait time.Duration `yaml:"downlink_max_wait"`
}

// Origin configures fcns-origin (home).
type Origin struct {
	Listen           string        `yaml:"listen"`      // the WireGuard address only
	TargetAddr       string        `yaml:"target_addr"` // Paper, e.g. 127.0.0.1:25565
	QuicListen       string        `yaml:"quic_listen"` // UDP address for gateways with transport: quic; empty (default): off
	Congestion       string        `yaml:"congestion"`  // for what the origin sends over QUIC: bbr (default) or reno
	AuthKeyFile      string        `yaml:"auth_key_file"`
	KnownFile        string        `yaml:"known_file"` // what the gateway confirmed it cached
	KnownMax         int           `yaml:"known_max"`
	MaxConns         int           `yaml:"max_conns"`
	HoldMax          Size          `yaml:"hold_max"`
	MinChunk         int           `yaml:"min_chunk"`
	IdleTimeout      time.Duration `yaml:"idle_timeout"`
	HandshakeTimeout time.Duration `yaml:"handshake_timeout"`
	// Delta sends a changed chunk as the difference to the previous packet of
	// the same chunk (default true). LineageBytes is the memory for those
	// previous packets (default 32MiB); DeltaMaxPercent the largest delta, as a
	// share of the full packet, worth sending (default 85).
	Delta           *bool `yaml:"delta"`
	LineageBytes    Size  `yaml:"lineage_bytes"`
	DeltaMaxPercent int   `yaml:"delta_max_percent"`
	// LineageDir keeps those packets on disk (pack store, LineageDiskBytes
	// bound, default 256MiB) so a restarted origin still deltas. Empty: memory only.
	LineageDir       string `yaml:"lineage_dir"`
	LineageDiskBytes Size   `yaml:"lineage_disk_bytes"`
	MaxVersion       int    `yaml:"max_version"`
}

// File is the whole configuration file. A gateway uses cache + gateway, an
// origin uses origin; fcns-cache uses cache.
type File struct {
	Cache   Cache    `yaml:"cache"`
	Gateway *Gateway `yaml:"gateway"`
	Origin  *Origin  `yaml:"origin"`
}

// AuthKey reads a pre-shared key file: at least 16 bytes (surrounding
// whitespace ignored), not readable by group or others.
func AuthKey(path string) ([]byte, error) {
	if path == "" {
		return nil, fmt.Errorf("auth_key_file is required")
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s: permissions %v allow group/other access; use 0600", path, fi.Mode().Perm())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	k := []byte(strings.TrimSpace(string(b)))
	if len(k) < 16 {
		return nil, fmt.Errorf("%s: key shorter than 16 bytes", path)
	}
	return k, nil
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
	if f.Cache.Dir == "" && (f.Gateway != nil || f.Origin == nil) {
		return nil, fmt.Errorf("%s: cache.dir is required", path)
	}
	if g := f.Gateway; g != nil && (g.Listen == "" || g.OriginAddr == "") {
		return nil, fmt.Errorf("%s: gateway.listen and gateway.origin_addr are required", path)
	}
	if g := f.Gateway; g != nil {
		if g.Transport != "" && g.Transport != "tcp" && g.Transport != "quic" {
			return nil, fmt.Errorf("%s: gateway.transport must be tcp or quic", path)
		}
		if g.QuicConnections != nil && *g.QuicConnections < 0 {
			return nil, fmt.Errorf("%s: gateway.quic_connections must not be negative", path)
		}
		if g.Transport != "quic" && (g.ControlStream != nil || g.QuicConnections != nil) {
			return nil, fmt.Errorf("%s: control_stream and quic_connections need transport: quic", path)
		}
		if g.Transport == "quic" { // measured best, docs/experiments/F9A9.md
			if g.QuicConnections == nil {
				g.QuicConnections = new(int)
				*g.QuicConnections = 1
			}
			if g.ControlStream == nil {
				g.ControlStream = new(bool)
				*g.ControlStream = true
			}
		}
	}
	if o := f.Origin; o != nil && (o.Listen == "" || o.TargetAddr == "") {
		return nil, fmt.Errorf("%s: origin.listen and origin.target_addr are required", path)
	}
	if f.Cache.Store != "" && f.Cache.Store != "pack" && f.Cache.Store != "files" {
		return nil, fmt.Errorf("%s: cache.store must be pack or files", path)
	}
	var cc []string
	if f.Gateway != nil {
		cc = append(cc, f.Gateway.Congestion)
	}
	if f.Origin != nil {
		cc = append(cc, f.Origin.Congestion)
	}
	for _, c := range cc {
		if c != "" && c != "bbr" && c != "reno" {
			return nil, fmt.Errorf("%s: congestion must be bbr or reno", path)
		}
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
