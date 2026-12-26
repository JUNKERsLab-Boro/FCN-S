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
	"fcns/internal/transport"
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
		MinChunk: oc.MinChunk, Idle: oc.IdleTimeout, Handshake: oc.HandshakeTimeout, Logger: logger,
		LineageBytes: int64(oc.LineageBytes), DeltaMaxPercent: oc.DeltaMaxPercent, MaxVersion: oc.MaxVersion}
	var qs *transport.Server
	if oc.QuicListen != "" {
		if qs, err = transport.Listen(oc.QuicListen, transport.Options{PSK: key, Congestion: oc.Congestion, Idle: oc.IdleTimeout, MaxStreams: oc.MaxConns, Logger: logger}); err != nil {
			return err
		}
		defer qs.Close()
		o.AltListener, o.ControlListener = qs.Sessions(), qs.Control()
	}
	if oc.Delta != nil && !*oc.Delta {
		o.LineageBytes = -1
	}
	var persistent *relay.Lineage
	if oc.LineageDir != "" && o.LineageBytes >= 0 {
		if o.LineageBytes == 0 {
			o.LineageBytes = 32 << 20 // the default; without this lineage_dir alone did nothing
		}
		lin := relay.NewLineage(o.LineageBytes)
		disk := int64(oc.LineageDiskBytes)
		if disk <= 0 {
			disk = 256 << 20
		}
		if err := lin.AttachLineageDisk(oc.LineageDir, disk); err != nil {
			logger.Warn("lineage disk off, memory only", "err", err)
		} else {
			persistent = lin
		}
		o.Lineage = lin
	}
	// AppIn: bytes read from the server; WireOut: bytes sent to the gateway
	statsdump.Install(logger, func() any {
		s := &o.Stats
		m := map[string]uint64{"AppIn": s.RawBytes.Load() + s.RefBytes.Load() + s.DataBytes.Load() - wantBytes(s),
			"WireOut": s.WireOut.Load(), "RawBytes": s.RawBytes.Load(), "Refs": s.Refs.Load(), "RefBytes": s.RefBytes.Load(),
			"Datas": s.Datas.Load(), "DataBytes": s.DataBytes.Load(), "Wants": s.Wants.Load(), "Conns": s.Conns.Load(),
			"Known": uint64(known.Len()), "Deltas": s.Deltas.Load(), "DeltaFrameBytes": s.DeltaFrameBytes.Load(),
			"DeltaWireBytes": s.DeltaWireBytes.Load(), "DeltaSkipped": s.DeltaSkipped.Load(), "DeltaWants": s.DeltaWants.Load(),
			"PacketDeltas": s.PacketDeltas.Load(), "PrioFrames": s.PrioFrames.Load(), "ShortRefs": s.ShortRefs.Load(), "ShortRefBytes": s.ShortRefBytes.Load(), "ProcN": s.Proc.Count(),
			"ProcP50us": uint64(s.Proc.Quantile(0.5) / time.Microsecond), "ProcP99us": uint64(s.Proc.Quantile(0.99) / time.Microsecond),
			"ProcP999us": uint64(s.Proc.Quantile(0.999) / time.Microsecond), "ProcMaxus": uint64(s.Proc.Max() / time.Microsecond)}

		for n, h := range map[string]*relay.LatHist{"Proc": &s.Proc, "ProcRef": &s.ProcRef, "ProcData": &s.ProcData, "ProcDelta": &s.ProcDelta, "ProcRaw": &s.ProcRaw} {
			m[n+"N"], m[n+"P50us"], m[n+"P95us"], m[n+"P99us"], m[n+"MaxUs"] = h.Count(), uint64(h.Quantile(0.5)/time.Microsecond), uint64(h.Quantile(0.95)/time.Microsecond), uint64(h.Quantile(0.99)/time.Microsecond), uint64(h.Max()/time.Microsecond)
		}
		if qs != nil {
			m["QuicConns"], m["QuicActive"] = uint64(qs.Conns.Load()), uint64(qs.Active())
		}
		return relay.AddWireCounts(m, &o.Stats.Wire)
	})
	logger.Info("fcns-origin listening", "listen", ln.Addr().String(), "quic", oc.QuicListen, "target", oc.TargetAddr, "known", known.Len())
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
			if persistent != nil { // else a crash loses every position since the start
				if err := persistent.Save(); err != nil {
					logger.Warn("saving lineage positions", "err", err)
				}
			}
		case <-stats.C:
			logger.Info("fcns-origin stats", "conns", o.Stats.Conns.Load(), "refs", o.Stats.Refs.Load(),
				"ref_bytes", o.Stats.RefBytes.Load(), "data", o.Stats.Datas.Load(), "data_bytes", o.Stats.DataBytes.Load(),
				"raw_bytes", o.Stats.RawBytes.Load(), "wants", o.Stats.Wants.Load(), "wire_out", o.Stats.WireOut.Load(),
				"known", known.Len(), "tracked_conns", o.Stats.TrackedConns.Load(), "passthrough_conns", o.Stats.PassthroughConns.Load(),
				"raw_off_bytes", o.Stats.RawOffBytes.Load(), "raw_nonchunk_bytes", o.Stats.RawNonChunk.Load(), "raw_smallchunk_bytes", o.Stats.RawSmallChunk.Load(),
				"hold_limited", o.Stats.HoldLimited.Load(), "mid_offs", o.Stats.MidOffs.Load(), "want_bytes", o.Stats.WantBytes.Load(),
				"deltas", o.Stats.Deltas.Load(), "delta_frame_bytes", o.Stats.DeltaFrameBytes.Load(), "delta_wire_bytes", o.Stats.DeltaWireBytes.Load(),
				"delta_skipped", o.Stats.DeltaSkipped.Load(), "delta_wants", o.Stats.DeltaWants.Load(),
				"proc_p50_us", o.Stats.Proc.Quantile(0.5).Microseconds(), "proc_p99_us", o.Stats.Proc.Quantile(0.99).Microseconds(), "proc_max_us", o.Stats.Proc.Max().Microseconds(),
				"short_refs", o.Stats.ShortRefs.Load(), "short_ref_bytes", o.Stats.ShortRefBytes.Load(), "off_reasons", fmt.Sprint(o.Stats.Reasons()))
		}
	}
}

// wantBytes: DATA resent for WANTs is counted in DataBytes but was read from
// the server only once (as the REF).
func wantBytes(s *relay.OriginStats) uint64 { return s.WantBytes.Load() }
