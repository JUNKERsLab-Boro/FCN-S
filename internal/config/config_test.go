package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"16MiB": 16 << 20, "2GiB": 2 << 30, "5GB": 5e9, "4096": 4096, "1.5KiB": 1536, "0": 0} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("%s: %d, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "x", "-1", "1XB", "-2MiB"} {
		if _, err := ParseSize(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestExampleConfigLoads(t *testing.T) {
	f, err := Load(filepath.Join("..", "..", "fcns.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	c := f.Cache
	if c.MaxBytes != 2<<30 || c.MinFreeBytes != 5<<30 || c.RAMCacheBytes != 16<<20 || c.Store != "pack" ||
		c.IndexSnapshot == nil || !*c.IndexSnapshot || c.SnapshotInterval != time.Minute {
		t.Fatalf("%+v", c)
	}
}

func TestUnknownKeyRejected(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(p, []byte("cache:\n  dir: /x\n  max_byte: 1GiB\n"), 0o600)
	if _, err := Load(p); err == nil {
		t.Fatal("typo in a key accepted")
	}
}

func TestExampleGatewayOriginLoad(t *testing.T) {
	g, err := Load(filepath.Join("..", "..", "fcns-gateway.example.yaml"))
	if err != nil || g.Gateway == nil || g.Gateway.OriginAddr == "" || g.Cache.RAMCacheBytes != 8<<20 {
		t.Fatalf("gateway example: %v %+v", err, g)
	}
	o, err := Load(filepath.Join("..", "..", "fcns-origin.example.yaml"))
	if err != nil || o.Origin == nil || o.Origin.HoldMax != 4<<20 || o.Origin.IdleTimeout != 90*time.Second {
		t.Fatalf("origin example: %v %+v", err, o)
	}
}

func TestAuthKeyChecks(t *testing.T) {
	d := t.TempDir()
	short := filepath.Join(d, "short")
	os.WriteFile(short, []byte("tooshort\n"), 0o600)
	if _, err := AuthKey(short); err == nil {
		t.Fatal("short key accepted")
	}
	open := filepath.Join(d, "open")
	os.WriteFile(open, []byte("0123456789abcdef0123\n"), 0o644)
	if _, err := AuthKey(open); err == nil {
		t.Fatal("world-readable key accepted")
	}
	good := filepath.Join(d, "good")
	os.WriteFile(good, []byte("0123456789abcdef0123\n"), 0o600)
	if k, err := AuthKey(good); err != nil || string(k) != "0123456789abcdef0123" {
		t.Fatalf("good key: %q %v", k, err)
	}
}

func TestTransportKeys(t *testing.T) {
	load := func(extra string) (*File, error) {
		p := filepath.Join(t.TempDir(), "c.yaml")
		os.WriteFile(p, []byte("cache:\n  dir: /x\ngateway:\n  listen: a\n  origin_addr: b\n"+extra), 0o600)
		return Load(p)
	}
	for _, ok := range []string{"", "  transport: tcp\n", "  transport: quic\n  quic_connections: 2\n  control_stream: true\n  tcp_fallback: false\n"} {
		if _, err := load(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	if f, err := load("  transport: quic\n"); err != nil || *f.Gateway.QuicConnections != 1 || !*f.Gateway.ControlStream {
		t.Errorf("quic defaults: %v", err)
	}
	if f, err := load("  transport: quic\n  quic_connections: 0\n  control_stream: false\n"); err != nil || *f.Gateway.QuicConnections != 0 || *f.Gateway.ControlStream {
		t.Errorf("explicit zero values were overridden: %v", err)
	}
	for _, bad := range []string{"  transport: udp\n", "  control_stream: true\n", "  quic_connections: 1\n", "  transport: quic\n  quic_connections: -1\n", "  transport: quic\n  congestion: cubic\n"} {
		if _, err := load(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
