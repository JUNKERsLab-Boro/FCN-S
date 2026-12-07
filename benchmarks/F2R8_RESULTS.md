# F2R8: FCN-S on a real WAN, controlled from inside the cluster

Date: 2026-12-07. Supersedes the partial F9M3 result (same environment, but the Mac controlled it
and the soak was cut short). Raw test data is not in Git (it contains local paths).

## Setup (no Mac in the loop)

```
pod "cl"  (k3s node, home):  bots (mineflayer) + Velocity 4.3.1 (Java 25) + the test controller
   -> relay in the controller (loopback)  <-- outbound connection of wan-agent.py
   -> fcns-gateway on the VPS (loopback listener, own directory, no public port)
   -> WireGuard wg0 (the production tunnel)          <- gateway -> origin leg
   -> fcns-origin + Paper 1.21.11 (pod "mc", same k3s node)
```

* The controller (`run.mjs`) runs **inside the cluster** (container `ctl` of pod `cl`), started by a
  file in the pod's volume. The Mac only staged the files and read the results afterwards; it ran
  nothing during the tests. Logs and results were written to a volume in the cluster.
* The VPS side is one Python agent (`wan-agent.py`, started once, 6 h lifetime) that only makes
  **outbound** connections through the production WireGuard tunnel to a NodePort in the test namespace.
  Both ends authenticate each other with HMAC-SHA256 over fresh nonces and a pre-shared key (a
  random test key, never printed or committed). The agent accepts a fixed list of operations (write
  two named files, start/stop/signal the gateway, read stats, open a connection to the gateway or the raw
  target). No shell, no arbitrary paths, no listening socket of its own. **No firewall change was needed.**
* Raw baseline: the same path, but the agent connects the stream to Paper's NodePort instead of the
  gateway. Same Velocity, same bot, same world and route, same settings as S9M5.
* No bandwidth limit (real WAN). Builds: FCN-S wire v2 (Go sources unchanged since 3f7a017).

## What this path is and is not

* The gateway -> origin leg really crosses the production WireGuard tunnel (VPS `wg0` counters rose).
* Velocity runs in the cluster, not on the VPS (no Java and 462 MiB RAM there), so the Velocity ->
  gateway leg also crosses WireGuard instead of the public internet. The Velocity -> gateway leg
  therefore has about one extra home <-> VPS round trip compared with production (chat 115-140 ms here).
* VPS `wg0` counters include other (production) traffic; use the FCN-S wire counters for bytes.

## Bytes from home (origin -> gateway), two repetitions each

| step | Raw (rep1 / rep2) | FCN-S (rep1 / rep2) | FCN-S / Raw |
|---|---|---|---:|
| F1 first login | 2,299,895 / 2,298,782 | 2,325,722 / 2,324,538 | 1.01 |
| F2 re-login | 2,299,442 / 2,298,326 | 62,060 / 60,879 | 0.027 |
| F3a new area | 2,842,785 / 2,842,805 | 2,871,447 / 2,871,775 | 1.01 |
| F3b revisit | 2,263,357 / 2,263,346 | 44,399 / 26,010 | 0.012-0.020 |
| F4 after gateway restart | 2,300,721 / 2,299,611 | 70,861 / 62,459 | 0.027-0.031 |
| F5 after both restarts | 2,300,750 / 2,299,568 | 82,009 / 69,695 | 0.030-0.036 |

Chunks delivered: 401 of 401 in every step of every run. Time until the last chunk (no limit): equal
within 0.1 s (F1 8.2-8.4 s, F2 7.4-7.5 s, F3 5.6-5.7 s, F4/F5 7.5-7.7 s). Chat round trip median in
F3a/F3b/F4/F5: Raw 113-142 ms, FCN-S 119-140 ms; maxima Raw 145-490 ms, FCN-S 144-339 ms.
Reference hits 398-401 of 401 chunks on every re-login/revisit; wants 0; corrupt 0;
gateway/origin warnings 0.

## 30-minute soak: 3 players, FCN-S, real WAN

* 3 bots, view distance 8; every minute: all three walk for 10 s (new chunks), two players send 8 chat
  messages, both return to spawn. Player 3 disconnected and reconnected twice (minutes 10 and 20): both OK.
  Duration 1803 s, 30 cycles, no unexpected disconnect, 0 kicks, Paper TPS 20 (mspt 1.1 avg).
* Chat round trip, 480 samples: **median 133 ms, p95 167 ms, p99 209 ms, max 296 ms, 0 timeouts**.
* Bytes: application stream 43.45 MB; sent from home 6.68 MB (85 % less); 6,308 chunks answered by
  reference (37.9 MB), 469 new chunks sent in full (3.25 MB). Gateway cache 7.8 MiB, 432 objects.
  Gateway: 0 corrupt, 0 store errors; origin wants 0; warnings 0.
* VPS: load max 0.34, MemAvailable min 272 MiB, gateway RSS max 20.8 MiB, gateway CPU 8 s in 30 min,
  free disk 22.8 GiB (unchanged).
* Cluster (node of the test pods): CPU max 31 %, memory max 54 %. Pods: Paper+origin `mc` max
  1.07 cores / 1.6 GiB, controller+Velocity+bots `cl` max 0.8 cores / 0.7 GiB.
* Production Minecraft pod (same node): CPU 74-82 m throughout, memory 6.1 GiB unchanged, Ready, no restart.

## Rollback to the raw path (test environment)

Velocity's backend was switched from the FCN-S gateway to Paper directly (the pre-FCN-S production path),
Velocity restarted, a new player logged in: via FCN-S 401 chunks, chat 115-160 ms; after the switch
401 chunks, chat 3-14 ms, 0 timeouts. Nothing else had to be changed; FCN-S processes were not needed.

## Monitoring that was verified before the long run

VPS stats (5 s: memory, load, disk, `wg0`, gateway RSS/CPU, cache size), node and pod CPU/memory and the
production pod's CPU/memory (10 s) were recorded in every run (vps 370 and pod 178 samples in the soak).
The controller refuses to start a run if either feed is empty and stops on: VPS load > 3, MemAvailable
< 120 MB, disk < 5 GiB, node CPU > 60 %, node memory > 65 %, production pod CPU > 1.5 cores, host
load > 6, host MemAvailable < 4 GiB, loss of VPS monitoring.

## Limits and known issues

* One world, one route, one bot type; at most 3 players; 30 minutes. No more than two repetitions.
* New-area latency: with the 1 Mbps shaper of S9M5, chat stalled for seconds while chunks loaded
  (all modes, FCN-S not worse). On this unlimited WAN it did not occur (max 339 ms). Behaviour on a
  slow home uplink remains the Paper/TCP property described in S9M5.
* Velocity -> gateway leg crosses WireGuard in this test (see above); production traffic adds one more
  public-internet hop there.
* Login/configuration data (about 44 KB per login) is not cached by design (planned for v1.1).
* `go test -race` was last run on this source tree on 2026-12-06 (3f7a017); it could not be repeated
  on 2026-12-07 because free disk was below the 10 GiB the repository's rules require (9.1 GiB).
  `go vet` and `go test` (without race) pass on the same tree.
