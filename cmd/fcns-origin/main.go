// Command fcns-origin runs at home: fcns-gateway connects to it over
// WireGuard, and it relays each connection to the Minecraft server,
// replacing chunk frames the gateway already caches with references.
//
//	fcns-origin -c fcns-origin.yaml
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"fcns/internal/config"
	"fcns/internal/relay"
	"fcns/internal/statsdump"
)

func main() {
	path := flag.String("c", "fcns-origin.yaml", "configuration file")
	flag.Parse()
	if err := run(*path); err != nil {
		fmt.Fprintln(os.Stderr, "fcns-origin:", err)
		os.Exit(1)
	}
}

func run(path string) error {
	f, err := config.Load(path)
	if err != nil {
		return err
	}
	if f.Origin == nil {
		return fmt.Errorf("%s: no origin section", path)
	}
	oc := f.Origin
	key, err := config.AuthKey(oc.AuthKeyFile)
	if err != nil {
		return err
	}
	max := oc.KnownMax
	if max <= 0 {
		max = 1 << 20
	}
	known := relay.LoadKnown(oc.KnownFile, max)
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ln, err := net.Listen("tcp", oc.Listen)
	if err != nil {
		return err
	}
	o := &relay.Origin{Target: oc.TargetAddr, PSK: key, Known: known, MaxConns: oc.MaxConns, HoldMax: int(oc.HoldMax),
		MinChunk: oc.MinChunk, Idle: oc.IdleTimeout, Handshake: oc.HandshakeTimeout, Logger: logger}
	// AppIn: bytes read from the server; WireOut: bytes sent to the gateway
	statsdump.Install(logger, func() any {
		s := &o.Stats
		m := map[string]uint64{"AppIn": s.RawBytes.Load() + s.RefBytes.Load() + s.DataBytes.Load() - wantBytes(s),
			"WireOut": s.WireOut.Load(), "RawBytes": s.RawBytes.Load(), "Refs": s.Refs.Load(), "RefBytes": s.RefBytes.Load(),
			"Datas": s.Datas.Load(), "DataBytes": s.DataBytes.Load(), "Wants": s.Wants.Load(), "Conns": s.Conns.Load(),
			"Known": uint64(known.Len())}
		return relay.AddWireCounts(m, &o.Stats.Wire)
	})
	logger.Info("fcns-origin listening", "listen", ln.Addr().String(), "target", oc.TargetAddr, "known", known.Len())
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- o.Serve(ln) }()
	save := time.NewTicker(30 * time.Second)
	defer save.Stop()
	stats := time.NewTicker(time.Minute)
	defer stats.Stop()
	for {
		select {
		case <-sig:
			logger.Info("shutting down")
			return o.Close(10 * time.Second)
		case err := <-done:
			known.Save()
			return err
		case <-save.C:
			if err := known.Save(); err != nil {
				logger.Warn("saving known set", "err", err)
			}
		case <-stats.C:
			logger.Info("fcns-origin stats", "conns", o.Stats.Conns.Load(), "refs", o.Stats.Refs.Load(),
				"ref_bytes", o.Stats.RefBytes.Load(), "data", o.Stats.Datas.Load(), "data_bytes", o.Stats.DataBytes.Load(),
				"raw_bytes", o.Stats.RawBytes.Load(), "wants", o.Stats.Wants.Load(), "wire_out", o.Stats.WireOut.Load(),
				"known", known.Len(), "tracked_conns", o.Stats.TrackedConns.Load(), "passthrough_conns", o.Stats.PassthroughConns.Load(),
				"raw_off_bytes", o.Stats.RawOffBytes.Load(), "raw_nonchunk_bytes", o.Stats.RawNonChunk.Load(), "raw_smallchunk_bytes", o.Stats.RawSmallChunk.Load(),
				"hold_limited", o.Stats.HoldLimited.Load(), "mid_offs", o.Stats.MidOffs.Load(), "want_bytes", o.Stats.WantBytes.Load(), "off_reasons", fmt.Sprint(o.Stats.Reasons()))
		}
	}
}

// wantBytes: DATA resent for WANTs is counted in DataBytes but was read from
// the server only once (as the REF).
func wantBytes(s *relay.OriginStats) uint64 { return s.WantBytes.Load() }
