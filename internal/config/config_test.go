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
