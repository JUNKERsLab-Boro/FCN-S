# FCN-S next generation (tunnel v3): design, results, limits

Status: developed and tested in an isolated environment (k3s test namespace, no production
change). Branch `nextgen`. Everything below says whether it is **measured** or **not measured**.

## 1. Cache tiers

| Tier | Where | What it holds | Lost on |
|---|---|---|---|
| L1 | per tunnel connection, both ends, `wire.L1Slots` = 1024 | the objects sent in full on this connection, numbered in stream order (no extra messages) | connection end |
| L2 | gateway: RAM tier of the store (W-TinyLFU: window + probation/protected SLRU + count-min sketch, `ram_cache_bytes`); origin: *lineage*, the latest packet of each chunk position (`lineage_bytes`), the base of deltas | hot objects; the previous version of each chunk | process restart |
| L3 | gateway: pack store on disk (`max_bytes`, CRC + SHA-256 on every read, index snapshot); origin: `known.fcsk` (which keys the gateway confirmed) | everything cacheable that fits | nothing (survives restarts) |

Every tier holds content-addressed bytes (key = SHA-256 of the frame). A tier may lose or evict
anything at any time; the consequence is a WANT and a full resend, never different bytes.

### Messages (wire v3, version negotiated, v2 peers still work)
- `REF key len` (37 B in a batch) -> **short REF** `slot + 4-byte tag` (about 7 B) when the object was already sent on this connection.
  A wrong or unknown slot is answered with WANT, never with another object (tag check).
- `DATA` unchanged. **`DELTA`** new: the chunk at the same position was sent before and the gateway holds it; the origin
  sends `base key | mode | delta`. Mode 1 (packet level) diffs the *uncompressed* packets; the gateway inflates the base, applies the
  delta and compresses again with libdeflate level 6 - the compressor Paper uses - so the frame is byte-identical;
  mode 0 diffs the frame bytes (no libdeflate in the build).
- Keep Alive frames are tagged `PRIO` by the origin; the gateway may write them ahead of queued bulk (only with pacing on).
- The negotiated version is bound into the handshake MAC.

### Exactness
The gateway delivers a rebuilt object only if its SHA-256 equals the key the origin computed from the frame Paper sent. On any
mismatch (missing/corrupt base, damaged delta, different compressor) it sends WANT and the origin resends the full frame. Only chunk
packets are ever cached (login, configuration and every player-specific packet are not). Tested: byte-exact sessions, missing and
corrupt bases, a hostile origin sending bad deltas and slots, concurrent sessions with changing chunks, v2 peers, race detector.

## 2. Measured (isolated environment, Paper 1.21.11, compression 256, view distance 8, 329 chunks per join)

| Case | RC1 (production) | next generation |
|---|---|---|
| first join (cold) | -1.1 % (all DATA) | -1.1 % |
| rejoin (warm) | 96.9 % | 96.9 % |
| revisit on one connection | 98.7 % | **99.5 %** |
| moving back and forth (8.9 MB) | 94.0 % | **99.3 %** |
| after a Paper restart (every chunk's bytes changed) | -1.1 % | **95.6 % of the session, 99.6 % of the chunk bytes** |
| after a block edit (`/fill`), rejoin | - | 96.7-96.9 %; the client sees exactly the edited blocks |

The session figure includes about 42 KB per join of non-cacheable packets (login, registries, entities); the chunk-only figure
excludes them. Both are reported on purpose.

Soak (65 min, 4 bots, one Paper restart): 785 MB -> 42.3 MB (94.6 %, including 2,737 cold chunks of newly generated terrain),
WANT 0, corrupt 0, delta failures 0, RSS origin 23 -> 56 MB and gateway 22 -> 58 MB (flat in the second half).

### Targets
- warm chunk reduction 98-99 %: **met** (99.3-99.6 %); session-wide: 95-97 %, below 98 % because of the non-cacheable part.
- origin-gateway total reduction >= 90 %: **met** in the soak (94.6 %) and in warm cases; **not** for cold terrain (by definition).
- added latency p99 <= 1 ms: **not met in the soak** (origin p99 8 ms on a 1-core pod shared with Paper's chunk generation; gateway p99 1.3 ms).
  Component timings on real chunks (unloaded): inflate 64 us, deflate 409 us (p99 638 us), diff 76 us -> origin ~0.2-0.6 ms, gateway ~0.5-0.8 ms
  per changed chunk. Known chunks cost one SHA-256 (about 0.13 ms for 40 KB). Not re-measured after the optimisations.
- memory controllable: `ram_cache_bytes`, `index_max_entries`, `lineage_bytes`, `hold_max`, `queue_max`, `downlink_queue`.
- 100 % exact restoration: by construction and by test; no mismatch was observed (corrupt/WANT counters 0 in the soak).

## 3. Not done / not measured
- Real lines: only an emulated slow/lossy link was tested (section 4). Nothing was measured on suRaN's line.
- Java + Bedrock at the same time: Bedrock does not pass through FCN-S (see the AI-Memory note); no automated Bedrock client was available.
- 26.2 / 26.3 clients (protocol 776/777) are not cached (packet IDs unknown); 26.1 has no Keep Alive priority (ID unknown).
- Persisting the lineage across origin restarts (the first change after an origin restart is a full resend).
- Adaptive pacing (rate estimated from probes): designed, not built (section 4).
- Production: nothing was deployed. Rollout order if approved: origin first (v3 origin speaks v2 to the old gateway), then gateway; rollback = previous binary, or `max_version: 2`.

## 4. suRaN-type lines (emulated, not measured on a real line)

Tool: `cmd/fcns-lagtest` (a fake server that sends a 12.9 MB join burst at 350 KB/s, then a Keep Alive every second that must be echoed within
30 s, and a fake player), run through the real gateway and origin in a k3s pod pair; the gateway-to-player path is shaped with `tc netem`
(32 ms delay, loss) plus a 5 Mbit token bucket with a 400 ms queue. 60 s runs, 3 runs per case. The kernel is the only buffer on the path
(no Velocity/Gate or nginx), and the cap is static.

| Line | Pacing | Result (3 runs) | Keep Alive round trip (p50 / p95 / max) |
|---|---|---|---|
| 13 % loss | off | **kicked** (after 41, 44, 44 s) | - |
| 13 % loss | 40 KB/s | survived 3/3 | 0.16-0.22 s / 0.64-1.09 s / 0.9-1.8 s |
| 13 % loss | 100 KB/s | survived 3/3 | 0.51-0.63 s / 1.6-2.2 s / 2.1-4.6 s |
| 5 % loss | off | survived 3/3, but slow | 6-10.6 s / 13.5-19.5 s / 14-20.8 s |
| 5 % loss | 100 KB/s | survived 3/3 | 0.09 s / 0.2 s / 0.26-0.5 s |
| 5 % loss | 300 KB/s | survived 3/3 | 0.27-0.37 s / 0.6-0.9 s / 1.0-1.2 s |
| clean 5 Mbit | off / 450 KB/s | survived | 0.03 s both (one run each) |

What it shows: the 13 %-loss line reproduces suRaN's symptom (kick at about 30-45 s) and a cap below what the line sustains prevents it;
a cap above the sustainable rate still survives but with multi-second Keep Alive delays. What it does not show: a fixed cap is wrong for
other players and other times of day (it throttles a healthy line), so it can only be switched on per deployment for a known-bad player;
the rate would have to be adapted from measurements (probe pings answered by the client, or the Keep Alive round trip itself), which is
**not built**. Packets other than Keep Alive keep strict order, so they still wait behind queued chunks; only Keep Alive overtakes. Mid-path
buffers (nginx, Gate, kernel autotuning) hold more than this lab's path does, so real-line results may differ.
Paper's `player-max-chunk-send-rate` and a smaller view distance for that player remain the cheapest first fixes.
