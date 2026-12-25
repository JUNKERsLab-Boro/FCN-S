// Command fcns-gateway runs on the VPS: Velocity connects to it, and it
// relays each connection to fcns-origin over WireGuard, answering cached
// chunk references from its persistent disk cache.
//
//	fcns-gateway -c fcns-gateway.yaml
package main

import (
	"cmp"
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
	path := flag.String("c", "fcns-gateway.yaml", "configuration file")
	flag.Parse()
	if err := run(*path); err != nil {
		fmt.Fprintln(os.Stderr, "fcns-gateway:", err)
		os.Exit(1)
	}
}

func run(path string) error {
	f, err := config.Load(path)
	if err != nil {
		return err
	}
	if f.Gateway == nil {
		return fmt.Errorf("%s: no gateway section", path)
	}
	gc := f.Gateway
	key, err := config.AuthKey(gc.AuthKeyFile)
	if err != nil {
		return err
	}
	if f.Cache.Store == "files" {
		return fmt.Errorf("the gateway needs the pack store")
	}
	st, err := f.Cache.Open()
	if err != nil {
		return err
	}
	defer st.Close() // writes the index snapshot
	epoch, err := relay.LoadEpoch(f.Cache.Dir)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ln, err := net.Listen("tcp", gc.Listen)
	if err != nil {
		return err
	}
	var pln net.Listener
	if gc.DownlinkAutoListen != "" {
		if pln, err = net.Listen("tcp", gc.DownlinkAutoListen); err != nil {
			return err
		}
	}
	g := &relay.Gateway{PacedListener: pln, OriginAddr: gc.OriginAddr, PSK: key, Store: st, Epoch: epoch, MaxConns: gc.MaxConns,
		QueueMax: int(gc.QueueMax), Idle: gc.IdleTimeout, Handshake: gc.HandshakeTimeout, Logger: logger, MaxVersion: gc.MaxVersion,
		DownlinkRate: int64(gc.DownlinkRate), DownlinkQueue: int(gc.DownlinkQueue),
		DownlinkAuto: gc.DownlinkAuto, DownlinkMin: int64(gc.DownlinkMin), DownlinkMax: int64(gc.DownlinkMax), DownlinkTotal: int64(gc.DownlinkTotal), DownlinkMaxWait: gc.DownlinkMaxWait}
	var qc *transport.Client
	if gc.Transport == "quic" {
		co := transport.ClientOptions{Options: transport.Options{PSK: key, Congestion: gc.Congestion, Idle: gc.IdleTimeout, MaxStreams: gc.MaxConns, Logger: logger},
			Addr: gc.QuicAddr, Conns: *gc.QuicConnections, Control: *gc.ControlStream, Timeout: gc.QuicTimeout}
		if co.Addr == "" {
			co.Addr = gc.OriginAddr
		}
		if gc.TCPFallback == nil || *gc.TCPFallback {
			co.Fallback = &transport.TCP{Addr: gc.OriginAddr}
		}
		if qc, err = transport.NewClient(co); err != nil {
			return err
		}
		defer qc.Close()
		g.Dialer = qc
	}
	statsdump.Install(logger, func() any {
		gs, cs := &g.Stats, st.Stats()
		m := map[string]uint64{"Conns": gs.Conns.Load(), "RefHits": gs.RefHits.Load(), "RefHitBytes": gs.RefHitBytes.Load(),
			"RefMisses": gs.RefMisses.Load(), "SharedRefs": gs.SharedRefs.Load(), "Datas": gs.Datas.Load(), "DataBytes": gs.DataBytes.Load(), "Stored": gs.Stored.Load(),
			"StoreErrors": gs.StoreErrors.Load(), "Corrupt": gs.Corrupt.Load(), "ToClient": gs.ToClient.Load(),
			"FromClient": gs.FromClient.Load(), "Deltas": gs.Deltas.Load(), "DeltaBytes": gs.DeltaBytes.Load(), "DeltaFails": gs.DeltaFails.Load(),
			"PacketDeltas": gs.PacketDeltas.Load(), "PrioWrites": gs.PrioWrites.Load(), "Probes": gs.Probes.Load(), "ProbeReplies": gs.ProbeReplies.Load(), "RateDecreases": gs.RateDecreases.Load(), "RateIncreases": gs.RateIncreases.Load(), "ProbeRTTp50us": uint64(gs.ProbeRTT.Quantile(0.5) / time.Microsecond), "ProbeRTTp99us": uint64(gs.ProbeRTT.Quantile(0.99) / time.Microsecond), "L2Hits": gs.L2Hits.Load(), "L3Hits": gs.L3Hits.Load(), "ShortHits": gs.ShortHits.Load(), "ShortMisses": gs.ShortMisses.Load(), "ProcN": gs.Proc.Count(),
			"ProcP50us": uint64(gs.Proc.Quantile(0.5) / time.Microsecond), "ProcP99us": uint64(gs.Proc.Quantile(0.99) / time.Microsecond),
			"ProcP999us": uint64(gs.Proc.Quantile(0.999) / time.Microsecond), "ProcMaxus": uint64(gs.Proc.Max() / time.Microsecond), "CacheObjects": uint64(cs.Objects), "CacheDiskBytes": uint64(cs.DiskBytes)}

		for n, h := range map[string]*relay.LatHist{"Proc": &gs.Proc, "ProcL1": &gs.ProcL1, "ProcL2": &gs.ProcL2, "ProcL3": &gs.ProcL3, "ProcDelta": &gs.ProcDelta} {
			m[n+"N"], m[n+"P50us"], m[n+"P95us"], m[n+"P99us"], m[n+"MaxUs"] = h.Count(), uint64(h.Quantile(0.5)/time.Microsecond), uint64(h.Quantile(0.95)/time.Microsecond), uint64(h.Quantile(0.99)/time.Microsecond), uint64(h.Max()/time.Microsecond)
		}
		if qc != nil {
			m["QuicSessions"], m["QuicDials"], m["QuicDialErrors"] = qc.Sessions.Load(), qc.Dials.Load(), qc.DialErrors.Load()
			m["QuicOutages"], m["TcpFallbacks"] = qc.Outages.Load(), qc.Fallbacks.Load()
		}
		return relay.AddWireCounts(m, &g.Stats.Wire)
	})
	s := st.Stats()
	logger.Info("fcns-gateway listening", "listen", ln.Addr().String(), "origin", gc.OriginAddr, "transport", cmp.Or(gc.Transport, "tcp"),
		"cache_objects", s.Objects, "cache_mib", s.DiskBytes>>20, "open_mode", s.OpenMode, "open", s.OpenDuration)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- g.Serve(ln) }()
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-sig:
			logger.Info("shutting down")
			g.Close(10 * time.Second)
			<-done
			return nil
		case err := <-done:
			return err
		case <-tick.C:
			cs := st.Stats()
			logger.Info("fcns-gateway stats", "conns", g.Stats.Conns.Load(), "ref_hits", g.Stats.RefHits.Load(),
				"ref_hit_bytes", g.Stats.RefHitBytes.Load(), "ref_misses", g.Stats.RefMisses.Load(), "data", g.Stats.Datas.Load(),
				"stored", g.Stats.Stored.Load(), "deltas", g.Stats.Deltas.Load(), "delta_fails", g.Stats.DeltaFails.Load(),
				"proc_p50_us", g.Stats.Proc.Quantile(0.5).Microseconds(), "proc_p99_us", g.Stats.Proc.Quantile(0.99).Microseconds(), "proc_max_us", g.Stats.Proc.Max().Microseconds(),
				"short_hits", g.Stats.ShortHits.Load(), "short_misses", g.Stats.ShortMisses.Load(), "store_errors", g.Stats.StoreErrors.Load(), "corrupt", g.Stats.Corrupt.Load(),
				"cache_objects", cs.Objects, "cache_mib", cs.DiskBytes>>20)
		}
	}
}
