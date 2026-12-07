# F9M3: FCN-S over a real WAN (partial result)

Date: 2026-12-07. One repetition per mode, so no percentile statistics.
This is **not** the 30-minute test: the campaign was stopped by the safety monitor
(Mac swap growth 1316 MiB > 1024 MiB) 7 minutes into the 3-player soak, and was not retried.

## Path

```
bots + Velocity   (pod "cl", k3s node k3swork, home)
   -> TCP via the controlling Mac (ssh -L, home -> VPS over the internet)
   -> fcns-gateway on the VPS (loopback listener, own directory, no public port)
   -> WireGuard wg0 (VPS -> home, the production tunnel)   <- measured
   -> fcns-origin + Paper 1.21.11 (pod "mc", k3s node k3swork)
```

* The gateway -> origin leg really crosses WireGuard (the VPS `wg0` byte counters rose by the
  tunnel traffic; connection to the origin NodePort checked from the VPS beforehand).
* The Velocity -> gateway leg is **not** WireGuard: the VPS firewall drops inbound TCP from `wg0`,
  and the VPS has no Java (512 MiB RAM), so Velocity cannot run there. That leg goes through an
  ssh forward over the internet via the Mac. Latency is therefore about one extra home<->VPS round
  trip longer than a production path (chat latency 120-145 ms is dominated by it).
* The raw baseline uses the same path with a plain TCP forwarder on the VPS instead of the gateway.
* No bandwidth limit: chunk delivery time is not the discriminating metric here (see below).
* Paper 1.21.11, Velocity 4.3.1 (Java 25), mineflayer bot, view distance 8, same world and route
  as S9M5. Builds: FCN-S wire v2 (5fff50b + test-harness commits only), Raw = no FCN.

## Results (one bot; bytes = server -> client direction, i.e. home uplink)

| step | Raw bytes | FCN-S bytes | FCN-S / Raw | chunks done Raw / FCN-S | chat p50 Raw / FCN-S |
|---|---:|---:|---:|---|---|
| F1 first login | 2,299,974 | 2,325,655 | 1.01 | 8.4 / 8.5 s | - |
| F2 re-login | 2,299,569 | 62,126 | 0.027 | 7.6 / 7.8 s | - |
| F3a new area | 2,843,593 | 2,870,957 | 1.01 | 5.8 / 5.7 s | 146 / 130 ms |
| F3b revisit | 2,263,955 | 26,806 | 0.012 | 5.8 / 5.7 s | 137 / 140 ms |
| F4 after gateway restart | 2,300,809 | 63,879 | 0.028 | 7.7 / 7.7 s | 142 / 130 ms |
| F5 after both restarts | 2,300,793 | 63,834 | 0.028 | 7.7 / 7.7 s | 140 / 133 ms |

* Reference hits: 401 of 401 chunks in F2, F3b, F4, F5; 0 misses (WANT); 0 gateway/origin warnings.
* Chat latency max: Raw 154-287 ms, FCN-S 148-223 ms. No chat timeouts.
* Cache survived gateway restart (F4) and restart of both sides (F5).
* Cross-check: VPS `wg0` received 5.93 MB during the FCN-S run (sum of the steps above plus
  handshakes) and 15.3 MB during the Raw run (six steps of about 2.3-2.8 MB, plus the warm-up).
* VPS during the run: load max 0.32, MemAvailable min 294 MiB, gateway RSS max 15.1 MiB.

Revisit bytes in F2/F4/F5 (about 62 KB) are mostly login/configuration packets that FCN-S does not
cache by design (known limitation of v1.0; see S9M5).

## 3-player join (the first minutes of the soak)

Three bots joined together: 5,495,898 bytes from home (three players, two areas; Raw would be about
6.9 MB) and 59,660 bytes toward home. The 30-minute phase and the rollback step were **not** reached.

## Not measured / limits

* 30-minute real-WAN soak, reconnects during the soak, rollback step: not run (safety stop).
* The pod/node/production-pod monitor of this run recorded no samples (a parsing bug, fixed
  afterwards in `wan-podmon.sh`); k3s load for this run is therefore known only from spot checks
  before and after (node CPU 3-12 %, memory 44 %; production Minecraft pod 1/1 Ready, 84 m CPU).
* One repetition. Tests that produced the numbers: `testbed/bench/b8x4/run.mjs --plan wan`.
