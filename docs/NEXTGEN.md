# FCN-S next generation (tunnel v3): design, results, limits

Status: on main since F9A11; developed and tested in an isolated environment (k3s test namespace, no production
change). Everything below says whether it is **measured** or **not measured**.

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

One bot, single development builds of 2026-12-14; the number of runs was not recorded. "v1.0.0-rc1" is that version in the same test, **not a measurement in production**. Newer, repeated
measurements with the release binaries, and what production really saves: [PERFORMANCE.md](PERFORMANCE.md).

| Case | v1.0.0-rc1 | next generation |
|---|---|---|
| first join (cold) | -1.1 % (all DATA) | -1.1 % |
| rejoin (warm) | 96.9 % | 96.9 % |
| revisit on one connection | 98.7 % | **99.5 %** |
| moving back and forth (8.9 MB) | 94.0 % | **99.3 %** |
| after a Paper restart (every chunk's bytes changed) | -1.1 % | **95.6 % of the session, 99.6 % of the chunk bytes**; measured again on 2026-12-29: 77 to 83 % at the first restart a cache sees, 95 % at later ones, about 0 % for newly generated terrain |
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
- Adaptive pacing: built in F9C9 (section 6); validated only in emulation and against Gate's source, not against a live Gate or a real line.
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

## 5. Latency after optimisation (F9C9; FCN-S alone, replay of 658 real chunk frames x 21 sessions)

Optimisations: the delta encoder no longer indexes repeated windows twice and compares equal-length packets side by side (6.5 ms -> 84 us
p50 on real packets); the tracker inflates a chunk packet once with libdeflate (173 us -> 64 us) and the delta path reuses it; compressors
and decompressors are kept in a free list; the verification re-compression is sampled (the gateway still checks every result).

| Stage | n | p50 | p95 | p99 |
|---|---|---|---|---|
| origin, known chunk (REF) | 5.9k | 112 us | 160 us | 192 us |
| origin, new chunk (DATA) | 0.7k | 192 us | 256 us | 320 us |
| origin, changed chunk (DELTA) | 5.3k | 320 us | 768 us | 896 us |
| gateway, L1 short reference | - | 20 us | 96 us | 160 us (soak) |
| gateway, L2 (RAM) | 2.8k | 20 us | 48 us | 64 us |
| gateway, L3 (disk) | 3.1k | 80 us | 112 us | 160 us |
| gateway, DELTA rebuild | 5.3k | 640 us | 896 us | 1.02 ms |

(In this workload 44 % of the chunks are deltas; a real session has far fewer.) With three or six CPU hogs sharing the 3-CPU pod (standing in for Paper)
p50 stays the same and p99 rises to 10-25 ms: Origin needs a guaranteed CPU request (about 0.5 core) so that Paper cannot starve it.

65-minute soak with Paper (4 bots, one Paper restart; a second test pod pair was running on the same node, so this is a contended figure):
805 MB -> 53.6 MB (93.3 % of the session, includes 2,736 cold chunks); WANT 0, corrupt 0, delta failures 0, short-reference misses 0, kicks 3 (the planned Paper restart);
hits: L1 36,366, L2 (RAM) 119,022, L3 (disk) 21,150; RSS origin 23 -> 50 MB, gateway 24 -> 58 MB; CPU 2.4 % / 2.2 % of a core.
Contended latency in that run: origin REF p99 224 us, DATA p99 3.6 ms, DELTA p99 16 ms; gateway L1 p99 160 us, L2 80 us, L3 224 us, DELTA 4.1 ms.
**p99 <= 1 ms holds for known chunks on every tier and for deltas on an unloaded core; it does not hold for deltas under CPU contention.**

## 6. Adaptive pacing (F9C9)

Per player, off by default (`downlink_auto: true` at the gateway):
- The gateway sends a Ping packet (the play-state Ping of the player's protocol version, IDs from minecraft-data; 26.1 and newer are left out) every
  250 ms and reads the Pong, which it removes from the stream before the server sees it (the origin announces the IDs and the compression
  threshold with `TProbe`). The Pong filter splits the player-to-server stream into frames from its first byte, so it is always on a frame boundary
  (tested with random read sizes; any parse failure switches it off for good).
- Control: queue delay = probe round trip - minimum round trip over about 30 s. Signals: the probe round trip; the rate the path drains at (bytes
  written between two probes over the spacing of their answers); the age of a probe that has not come back (a deep queue is noticed before any answer).
  Slow start (doubling) from 100 KiB/s, decrease x0.85 (x0.6 for a large delay) at most every 250 ms and never above 0.9 x the seen drain rate,
  increase x1.12 only while the pacer really sends at the current rate; at the ceiling (64 MiB/s) the limit switches off. The delay target grows
  on very slow lines (one 4 KiB burst alone takes 100 ms at 40 KB/s). A shared `downlink_total` is split equally among the players that have bulk queued.
- Only Keep Alive and the gateway's own Pings may overtake queued bulk; everything else keeps its order. The pacer queue (16 MiB) pulls the join
  burst out of the tunnel at once so a Keep Alive arriving behind it can overtake.
- Gate: its source forwards play-state packets it does not know in both directions (`session_backend_play.go`), and the play Ping/Pong are not
  registered by Gate (only the configuration-state one is), so probes should pass. **Not tested against a running Gate; test before enabling in production.**

Model tests (4 MiB hidden buffer): a 40 KB/s line is found (40 KB/s), steady round trips under 0.8 s; a 10x faster line is followed (to 337 KB/s); a 20 MB/s line ends unlimited.

Emulated lines (k3s pod pair, `tc netem` 32 ms + loss + 5 Mbit/400 ms token bucket; a Go proxy with 8 MiB buffers between the gateway and the player stands in for
Gate and nginx; fake server = 12.9 MB join burst at 350 KB/s, Keep Alive every second):

| Line | pacing off | adaptive |
|---|---|---|
| 13 % loss, 60 s x2-3 | **kicked at 41-42 s** (2/2) | survived 4/4: Keep Alive p50 0.16-0.20 s, p95 0.58-1.16 s, max 0.9-1.9 s |
| 13 % loss, 30 min | kicked at 42 s | **survived 1800 s**: p50 0.03 s, p95 0.32 s, max 2.4 s |
| 5 % loss, 60 s | p50 4.7-7.1 s, p95 13-15 s, max 14.5-16.6 s | p50 0.09-0.11 s, p95 0.36-0.62 s, max 0.48-0.96 s (3 runs) |
| clean 5 Mbit | p95 12.6 s, max 13.6 s; join 21.6 s | p95 0.24-0.27 s, max 1.1 s; **join 27.1 s (+25 %)** |
| no limit (fast line) | 0.03 s, join 2.8 s | 0.03-0.04 s, join 2.8 s (not throttled) |
| 5 % loss, 2 players | p95 17-18 s, max 18.7-19.5 s; joins 56.7 / 57.5 s | p95 0.36-0.44 s, max 0.79 / 1.82 s; joins 85.6 / 96.8 s |
| 13 % loss for 60 s, then clean (120 s) | - | survived, max 0.96 s; join done at 71.7 s (the rate recovered after the line improved) |

Cost: on a bufferbloated line the join takes 25-70 % longer than unpaced TCP (the unpaced join is faster only because it fills the queue the Keep Alives then wait
behind). Not measured: a real line, a live Gate/nginx, Bedrock players on the same VPS uplink, more than 2 players.

## 7. Bedrock (F9C9; isolated Geyser 2.12.2, no production change)

Findings:
- Production Geyser runs `transport: both`: RakNet on UDP 19132 (NodePort 30054) and **NetherNet (WebRTC: ICE + DTLS + SCTP) on UDP 19133**
  (NodePort 30055, advertised as the VPS public address on port 30055), plus built-in signaling on TCP 19132. The disconnect log lines `juice: Lost connectivity`
  (libdatachannel) that coincide with `CONNECTION_LOST` are WebRTC ICE connectivity losses, i.e. a **NetherNet** problem (ICE consent checks unanswered for ~30 s),
  not RakNet time-outs. In 72 h: 8 `CONNECTION_LOST`, 7 ICE `Lost connectivity`, 10 ICE `Send failed, errno=101` (an unreachable candidate address, harmless noise).
- RakNet MTU, measured against a Geyser with the production settings (OpenConnectionRequest1 of 576-1472 bytes): Geyser answers with
  min(request, `mtu`); with `mtu: 1400` every request of 1372 bytes or more gets 1400, smaller ones get their own size. By RakNet's convention the
  datagram payload is MTU - 28 = 1372 bytes, i.e. an IP packet of 1400 bytes, which fits WireGuard's 1420. **No MTU/fragmentation problem was found on the RakNet path**
  (only the client's oversized first probes of 1464-1472 bytes need fragmenting on the VPS; they get an answer). Lowering `mtu` to 1360 works the same way.
  Not verified under traffic: a full Bedrock session (Geyser validates the Xbox login chain, so no offline bot can join).
- WireGuard path VPS to home: 40 pings 0 % loss, RTT 53-89 ms (mean 62.7, mdev 7.7); a 10-minute run at 5 pings/s: 3000 sent, 3000 received (0 % loss), RTT 46.7 / 58.8 / 141.5 ms (min / mean / max, mdev 8.9); no outage in that window.
- Java and Bedrock at the same time through FCN-S: not testable here (see above). Bedrock never passes through FCN-S, so the only interaction is
  Geyser -> Paper on the LAN; the Java path is unchanged.
- Recommendations (not applied): watch the ICE state (log `Lost connectivity` with player and time); for WebRTC check that the VPS nginx UDP proxy
  keeps one upstream socket per client for the whole session (`proxy_timeout 1h` is set; `proxy_responses` unset) and that port 30055 is not also used by
  another stream; capture UDP 30055 on the VPS (needs root) around a loss to see whether STUN consent replies stop.


## 8. F9D3: final verification (2026-12-15, isolated k3s only, production unchanged)

Setup: Paper 1.21.11 build 133 (sha256 checked), Minekube Gate v0.84.4 (release checksum checked, forwarding `none`),
the two FCN-S binaries built static with libdeflate, mineflayer 4 as the client. Chain: client -> `tc netem/tbf` -> Gate -> FCN-S Gateway -> Origin -> a recording
tee -> Paper. The tee hashes every play packet leaving Paper; the client hashes every play packet it receives; the two sequences are aligned with a longest-common-subsequence
diff (Keep Alive and the Gateway's own probe Pings are left out because they are allowed to move or are added).

### 8.1 Origin with 500m CPU (6 busy loops pinned to the same 2 cores as Origin and Gateway, replay of 527 real chunk frames x 21 sessions)

| Origin CPU request | per-frame p50 | p95 | p99 | max | runs |
|---|---|---|---|---|---|
| 500m, no busy loops | 192 us | 640 us | 1.0 ms | 7.8 ms | 1 |
| 50m, with loops | 160-192 us | 1.0-1.5 ms | 4.1 / 5.1 / 7.2 ms | 15.7-21.5 ms | 3 |
| 500m, with loops | 160 us | 0.77 ms | 3.6 / 3.6 ms | 5.9 / 7.3 ms | 2 |
| 1000m, with loops | 160 us | 0.64-0.77 ms | 3.1 / 2.6 ms | 7.1 / 8.3 ms | 2 |

500m cuts the Origin p99 by about a third and the worst case by about two thirds versus 50m; the median does not move. Reduction and exactness were not affected
(wants 0, delta fails 0, corrupt 0 in every run). Run-to-run spread is large (the node also runs other work), so read this as a trend from 2-3 runs per row.

### 8.2 Adaptive pacing through a real Gate

| Case (60-90 s, 1 player) | Keep Alive gap, pacing off | pacing on | Notes |
|---|---|---|---|
| clean line | 1.09 s max (27 Keep Alives) | 1.05 s | 0 rate decreases, so nothing is throttled; 116 of 117 probes answered through Gate |
| 5 Mbit, 32 ms | 1.08 s | 1.07 s | line is not the bottleneck for a 3 MB join |
| 1 Mbit, 32 ms | 3.65 s | 1.43 s | 49 decreases / 130 increases |
| 13% loss, 32 ms | 4.71 s | 2.27 s | on: 36% fewer packets delivered in the same 90 s (bulk is held back) |

Packet order: in all 6 comparisons made with Keep Alive left out (1 Mbit off/on, 13% loss off/on, the two 30-minute players), the packets that reach the client are the Paper packets in the same order. (Two earlier comparisons that still counted Keep Alive reported a violation caused only by Keep Alive moving forward; the 5 Mbit and clean-line runs were not compared packet by packet.) Differences are only (a) Gate's own rewrite of 3 packets per
join (`clear_titles`, `server_data`, `declare_commands`) and (b) the tail still in flight when the client left. Keep Alive is the one packet moved forward by design.
Chunk packets: 13 of 329 chunk packets differ between two joins even without FCN-S (Paper itself), so exact chunk equality was checked on the packet stream above, not by comparing two joins.

### 8.3 suRaN-type long run

2 players walking (chunk loading continues), 13% loss + 32 ms, pacing on, 30 minutes, through Gate: both players stayed connected for 1800 s
(Keep Alive gap max 2.78 s and 2.72 s), 770,000 and 886,000 packets compared with the Paper side, order preserved, corrupt 0, 14,381 of 14,387 probes answered.
An earlier attempt ended at 7.5 and 25.5 minutes because Paper's anti-fly check kicked the bots (`floating too long`, a test artifact); it was repeated with `allow-flight=true`.
Not run: the same 30 minutes with pacing off (earlier 13%-loss runs without pacing were kicked at about 42 s with the synthetic server; with a real Paper and Gate a 90 s run survived).

### 8.4 Bedrock and UDP 30055

Read-only facts from the VPS (no root, no capture): nginx has one worker (1 CPU) with `worker_connections 768`; UDP 30032-30063 uses `proxy_timeout 1h`; `wg0` MTU 1420;
`wg0` TX dropped 771 of 55 M packets; IP reassembly 364,265 datagrams OK, 0 failures; UDP receive-buffer errors 347 of 164 M. At the time of the check only 43 UDP sockets were open.
The Velocity pod's log (since the last pod start, 2.8 days) has one `juice: Lost connectivity` and the other Bedrock disconnects are `Bedrock client disconnected` (client side).
This does not identify a cause. What would: a header-only capture of UDP 30055 on the VPS around a loss (needs root, so it needs the owner's approval), and the nginx error log (not readable without root).

Java + Bedrock at the same time was attempted: standalone Geyser 2.12.2 (build 1335, checksum checked) in offline mode plus `bedrock-protocol` with the native RakNet backend built in the pod.
Geyser did not answer RakNet pings or handshakes in this setup (cause not found), so no Bedrock session was established and nothing about Bedrock was measured through FCN-S. Bedrock does not pass through FCN-S anyway.

### 8.5 F9D4: header-only capture of UDP 30055 (2026-12-15, 30 minutes allowed, one session caught)

Method: `tcpdump -nn -q` text output (addresses, ports, lengths, times only; no payload written, no pcap file), on `eth0` (client side) and `wg0` (upstream side) at the same time, capped at 40 MB and 30 minutes, run at low priority; no configuration change, no restart. The capture files were deleted from the VPS afterwards; the client address is kept out of this repository.

Only one Bedrock session fell into the window (123 s, 11,511 packets per interface).

- **Nothing was lost or delayed at the VPS.** Packet count and size per direction are identical on `eth0` and `wg0` (4,512 up, 6,999 down, every length equal); the time between the two is 0.01-4.3 ms (median 0.12 ms).
- **The client stopped sending first.** Up to 100 s the session ran normally (about 40 packets/s up, 60/s down). At 100 s the client's upstream fell to 0 and never resumed. The server kept sending for another 23 s, small packets with growing gaps (0.8 s up to 4.4 s).
- **Geyser then logged `Bedrock client timed out` at 123 s** (about 20 s after the last client packet).

So for this session the correlation is: client silence, then ICE/consent timeout; the VPS (nginx stream, `wg0`) shows no loss or delay in either direction. It does not show *why* the client stopped sending (its network, NAT rebinding, or the app); one session is not enough to say that all earlier `Lost connectivity` events have this cause. A longer capture needs a window with more Bedrock players.

Common base: the capture ran at low priority (load average 0.00 when it started; not sampled during it) and Java play was not touched; FCN-S does not carry Bedrock, and nothing in this branch changes nginx, WireGuard or the Bedrock pod.

### 8.6 F9E2: Velocity modern forwarding, paced route (2026-12-16, k3s only; production untouched)

Chain: mineflayer -> `tc netem` -> Minekube Gate v0.84.4 with `forwarding.mode: velocity` -> FCN-S Gateway -> Origin -> tee -> Paper 1.21.11 with `proxies.velocity.enabled: true`. The secret was generated inside the pod and never printed or saved. The paced route is the new `downlink_auto_listen` (Gate has two servers, `main` on the plain listener and `paced`; the player is sent to `paced`).

| Check | Result |
|---|---|
| Direct join to Paper without Gate | refused: "This server requires you to connect with Velocity." |
| Join through Gate + FCN-S, forwarding secret correct | joins; Paper logs the player with the forwarded address; order OK |
| Gate with a different secret | kicked at login, never joins (FCN-S does not bypass the check) |
| Clean line, pacing off vs paced route (40 s, same world) | spawn 1.91 s / 1.91 s, Keep Alive max 1.07 s / 1.05 s, 0 rate decreases, 156 of 156 probes answered, order OK, corrupt 0 |
| 13% loss + 32 ms, 2 players, 90 s: off | Keep Alive max 5.89 s and 4.41 s |
| same, paced route | Keep Alive max 2.61 s and 3.00 s, 707 of 709 probes answered, 13 decreases / 107 increases, order OK, corrupt 0 |

In this run the paced and unpaced players received about the same number of packets (46-47k vs 45k each), so the 36% throughput loss seen earlier in one run is not a fixed cost; it needs more runs before it is quoted either way.
Not tested: the production Gate's own build and config (unknown to this branch), real consumer lines.

### 8.7 Bedrock disconnects in the Velocity log (2026-12-12 to 12-16, read-only)

68 Bedrock sessions: 58 ended by the client, 7 `CONNECTION_LOST`, 2 `Bedrock client timed out`, 1 rate-limit kick. The abnormal ones are 9 events on 3 players.
Two of them are the same second: two players with sessions of 3.8 h and 6.8 h both dropped at 13:50:59 UTC, and two more fell within 32 s of each other (08:07:37 and 08:08:09). Simultaneous drops of unrelated players point to a shared cause on the path (WireGuard link, home uplink or the Bedrock pod's host), not to individual clients, and the 3.8-6.8 h lifetimes rule out the 1 h nginx `proxy_timeout` as a cause (it is an idle timeout). The single session captured in 8.5 was a client-side silence, so more than one cause exists. Next step needs your approval: log `wg` latest-handshake and packet counters on the VPS every 10 s (counters only, no capture) so that the next simultaneous drop can be matched with the link state.

### 8.8 F9E2: Gate 0.83.4 and Paper `velocity.online-mode: true` (production's versions, 2026-12-16)

Same chain as 8.6 with Gate 0.83.4 (checksum verified) and Paper settings read from the production report (`network-compression-threshold=256`, view 8 / simulation 6, velocity online-mode true).
Clean line, 45 s: pacing off spawn 2.45 s, Keep Alive max 1.09 s; paced route spawn 2.50 s, Keep Alive max 1.07 s, 173 of 173 probes answered, order OK, corrupt 0.
13% loss + 32 ms, 60 s, 2 players, paced route: Keep Alive max 1.82 s and 1.43 s, 424 of 426 probes answered, order OK, corrupt 0. **Throughput cost seen again:** player 2 (spawn 7.5 s) had received only 4,152 of the 34,481 packets the Paper side sent by the end of the 60 s (player 1: 34,723 of 34,746), because bulk is held back while the line is judged bad. The player stays connected, but the world loads slowly. Paced-route lines should therefore be chosen for "would otherwise disconnect", not for general use.
Not checked: how Gate 0.83.4 changes Paper-side compression (F9S7 reports the chunk packets arrive uncompressed through Gate); that belongs to the production diagnostic build.

### 8.9 F9E5: why paced players load slowly on a lossy line, and what was changed (2026-12-16)

Rig: Gate 0.83.4 (velocity forwarding) + Paper (threshold 256, view 8) in k3s, 13% loss + 32 ms on the player side, 2 players, fixed world (no walking), 60 s, 4 repetitions (8 players per row; medians; spawn/t100/t250/last are seconds to join, to the 100th and 250th chunk, to the last of 329 chunks). The line is not stable: join time alone swings between 3 s and 18 s in every row, RAW included, so differences under about 20% are noise.

| | spawn | t100 | t250 | last chunk | KiB received | Keep Alive max (median / worst) |
|---|---|---|---|---|---|---|
| RAW (Gate -> Paper) | 7.8 | 13.9 | 23.4 | 37.6 | 12,387 | 4.95 / 5.88 s |
| FCN-S v1.0.0-rc1 build (Dec 7) | 3.9 | 10.9 | 20.0 | 34.7 | 12,043 | 5.51 / 7.06 s |
| NextGen, pacing off | 14.3 | 20.8 | 29.7 | 37.6 | 11,883 | 5.78 / 6.89 s |
| NextGen, pacing on, rc1 logic | 11.9 | 20.2 | 35.6 | 52.4 | 12,101 | 2.38 / 4.84 s |
| NextGen, pacing on, this branch | 9.7 | 20.6 | 32.3 | 48.3 | 11,874 | 1.98 / 3.12 s |
| same, `downlink_max_wait: 15s` (3 reps) | 13.9 | 20.5 | 31.9 | 41.9 | 11,915 | 2.31 / 3.02 s |

(One of eight players on "pacing on, rc1 logic" had not finished by 60 s; all others in all rows did. Bytes are equal because every player gets the same world; the cost of pacing is time, not data.)

What the per-connection trace (`pace trace` log line, new) shows:
- The whole initial chunk burst (about 1.5-1.6 MiB per player) sits in the pacer queue: peak backlog 1.5-1.65 MiB, queue wait mean 9-17 s, worst 20-42 s. Memory is not a concern (about 1.6 MiB per player, queue limit 16 MiB).
- The controller's rate swings between its 20 KiB/s floor and about 130 KiB/s with a mean of 45-60 KiB/s; the same line carries about 95 KiB/s without pacing. Probes that arrive late because a segment was lost are read as a queue; that is the over-restraint. "Tick" decreases (a probe unanswered for ~350 ms) are a third to a half of all decreases.
- The 4,152 of 34,481 packets seen earlier is the same thing caught at 60 s: a backlog still draining at too low a rate. In these runs the two players of one run differed by up to 1.5x in time to the last chunk, not 8x; with no `downlink_total` set there is no cross-player sharing, so each controller reacts to its own loss luck. One run of the earlier size was not reproduced in 14 further paced runs.
- Healthy line (earlier runs, 40-45 s): no difference in Keep Alive (1.05-1.09 s) and time to join; chunk-load times were within noise except one first-minute run of the paced route (t100 9.1 s vs 5.0 s), consistent with the slow start of the rate.

Changes on this branch (tests pass in k3s; tag `v1.1.0-rc1` is untouched and does NOT contain them):
1. `pace trace` diagnostics per paced connection: bytes written, peak backlog, queue wait, rate min/mean, decrease counts, a rate/backlog/written series.
2. After a decrease made because a probe stayed unanswered, the old rate is restored if the answers then arrive in a bunch (a stall that ended), instead of staying low. This fired 0-1 times per run, so **its effect is not demonstrated**; the improvement from 52.4 to 48.3 s above is within noise. It can be removed without loss.
3. New option `downlink_max_wait` (default off): the rate never falls below backlog / that time. With 15 s the last chunk arrives at 41.9 s instead of 48.3 s and Keep Alive stays at 3.0 s worst. Default off because on a truly slow line it lets the queue grow (it failed the slow-line unit test at 10 s).

What was not changed: the starting rate, the 20 KiB/s floor, fairness across players (`downlink_total` unchanged), and the Origin side. Open: NextGen with pacing off joined slower than RAW and the rc1 build in this rig (median 14.3 s against 7.8 s and 3.9 s, bimodal); cause not found, may be extra round trips of the v3 hello on a lossy line, needs its own runs. Compression state of the production path (F9S7's diagnostic build) is not yet in; the delta design is unchanged until it is.

### 8.10 F9E6: is NextGen with pacing off slow to join? (2026-12-19)

Question from 8.9: with pacing off, NextGen joined slower than RAW and the rc1 build in 13% loss runs (median 14.3 s against 7.8 s and 3.9 s). The 8.9 runs always ran the conditions in the same order. Repeated here with the order shuffled in every repetition (Gate 0.83.4 velocity forwarding, Paper threshold 256, k3s, each FCN-S run starts with an empty cache; `w` = the same run again after Gateway and Origin were restarted with the cache and known-file copied over).

| line | players | cond | n | join (median / p95 s) | 100th chunk | 250th chunk | Keep Alive max (median / worst) |
|---|---|---|---|---|---|---|---|
| 13% loss + 32 ms | 1 | RAW | 5 | 12.5 / 14.0 | 17.1 | 24.8 | 3.96 / 4.70 |
| | | rc1 | 5 | 8.2 / 18.6 | 13.8 | 21.2 | 5.21 / 5.96 |
| | | NextGen off | 5 | 12.5 / 18.0 | 16.9 | 25.9 | 4.87 / 5.58 |
| | | NextGen on | 5 | 8.1 / 23.0 | 15.3 | 23.8 | 1.89 / 2.91 |
| 13% loss + 32 ms | 2 | RAW | 6 | 9.1 / 13.8 | 13.8 | 22.0 | 4.36 / 6.70 |
| | | rc1 | 6 | 8.6 / 14.9 | 13.3 | 22.4 | 4.91 / 6.33 |
| | | NextGen off | 6 | 5.0 / 8.8 | 9.8 | 16.2 | 5.18 / 19.08 |
| | | NextGen on | 6 | 13.9 / 24.4 | 20.0 | 34.9 | 2.37 / 3.73 (1 of 6 unfinished at 45 s) |
| clean | 1 | all seven rows (RAW, rc1, rc1 restarted, off, off restarted, on, on restarted; 3 each) | 3 | 2.0-2.5 | 3.7-4.1 | 5.7-6.1 | 1.06-1.08 |
| 1 Mbit | 1 | same seven | 2 | 2.0-2.3 | 5.7-7.1 | 12.0-13.7 (only "on" is slower, 13.7) | 3.1-3.4 (on: 1.4-1.5) |

Result: **no join delay from NextGen with pacing off was found.** With the order shuffled, off is not slower than RAW or rc1 (with 2 players it was faster); the 8.9 difference was an ordering/noise effect. Join time on a lossy line is a lottery of lost handshake packets (3 s to 24 s in every row, RAW included), so rows closer than about 2x are not distinguishable at n = 5-6. Warm (restarted with cache) and cold runs join equally fast on clean and 1 Mbit lines; the warm runs sent 16 KB to 4 KB of stored objects and served 260-924 objects from the cache.
Pacing on: the known cost (8.9) shows again with 2 players (join 13.9 s, 250th chunk 34.9 s against 16-22 s) and 1 Mbit (+1.7 s to the 250th chunk, Keep Alive 1.4 s against 3.3 s).
One worrying value for pacing **off**: a Keep Alive gap of 19.1 s in one of six 2-player 13%-loss runs (a client kicks at 30 s). Not seen in the other 5 or in the 8.9 runs; the pacer can not be the cause (off has none), so it is plain TCP stalling under loss. It is the case pacing exists for.

Server-side cost (Gateway `stats dump`, one run each): per-chunk processing p50 2-24 us, p99 128-224 us, worst 0.7-6.4 ms; L3 p99 192 us; delta apply p99 1.0-1.3 ms (8-10 deltas). Against joins of seconds this is not where time goes. Corrupt 0, delta fails 0, packet order matched in every run compared. With pacing off the Gateway starts no pacer, probe sender or rate controller (Probes 0 in every off run).

Added for diagnosis: `join trace` (Debug level) per connection: tunnel handshake time, first byte up/down, bytes sent to the player at 1, 2, 5, 10 s. Not measured: Paper restart (Paper's own start time dominates), cold-disk effects, a CPU/disk-I/O profile of the Origin, WAN byte totals on a real line, F9S7's compression diagnostics (not received).

### 8.11 F9E7: traffic reduction, restarts, CPU/disk and a 27-minute run (2026-12-19)

Rig: k3s, clean line (no netem), Gate 0.83.4 velocity forwarding, Paper (threshold 256, creative, view 8), one player per join, 3 repetitions (each repetition: fresh Gateway/Origin, NextGen then rc1 build of Dec 7), the same Paper world. "WAN" is what the Origin wrote to the tunnel during the join (`WireOut`), i.e. the traffic that would cross the WireGuard link. Ranges are the three repetitions; medians in the table. The client byte counts (12-15 MiB) are not comparable between rows (the bot loads a few more or fewer chunks), so they are not used.

| join | rc1 WAN KiB (3 runs) | NextGen WAN KiB (3 runs) | NextGen CPU Origin / Gateway (s) | time to 250th chunk rc1 / NextGen (s) |
|---|---|---|---|---|
| cold (empty cache) | 2,602 (median) | 2,661 (median) | 0.4 / 0.4 | 6.2 / 6.1 |
| warm (second join, same processes) | 895 / 1,267 / 1,411 | 603 / 629 / 783 | 0.4 / 0.4 | 5.8 / 5.7 |
| after the player dug 2,000+ blocks (edit) | 800 / 1,188 / 1,189 | 435 / 498 / 547 | 0.9 / 1.0 | 5.7 / 5.7 |
| edited world, joined again | 1,058 (median) | 465 (median) | 0.4 / 0.4 | 6.1 / 6.0 |
| after Paper restart (Paper start 18.5-19.1 s, separate) | 1,338 / 2,390 / 2,484 | 580 / 595 / 675 | 0.4 / 0.4 | 8.7 / 8.7 |
| after Gateway and Origin restart, cache kept | 926 / 1,063 / 1,117 | 994 / 1,016 / 1,077 | 0.4 / 0.4 | 6.1 / 6.4 |

- Warm joins send 45-55% less over the tunnel than rc1, edited-world joins 55-60% less, after a Paper restart 55-75% less (rc1 varies a lot there). Cold joins are equal (nothing to reuse).
- **After a Gateway/Origin restart NextGen has no advantage over rc1** (1,016 against 1,063 KiB): the cache and the known-file survive, but the delta bases (the Origin's Lineage, 32 MiB, in memory) do not, so no packet deltas are made until the world has been seen again. A restart costs about one join's worth of the saving. Persisting the Lineage or rebuilding it from the known objects is the way to remove this; not done.
- Paper's own start (18.5-19.1 s) and the first join after it (spawn 4.4 s on both builds, 250th chunk 8.7 s) are Paper's chunk work; FCN-S added nothing measurable (join with warm FCN-S cache after the restart: the same as rc1).
- CPU per join is 0.4 s for each of Origin and Gateway (about 7 ticks of 100 Hz of one core a second over 6 s), 0.9-1.0 s on the edit join (delta generation). Disk: the Gateway writes 0.7-2.3 MiB per join (cold 2.2 MiB, warm about 0.9 MiB); the Origin wrote about 0.1 MiB in total; reads after a restart 1.5 MiB (cache reload). Cold and warm joins and edit joins are not slowed by this at the 6 s level.
- Packet-delta correctness: `delta_fails` 0 and `Corrupt` 0 in all runs; packet order was checked in the 8.x runs, not repeated here.

27-minute run (30 min planned; the two bot clients were killed by their pod's 512 MiB limit at 28 min, not FCN-S): 2 walking players, empty cache at the start, NextGen, no pacing.
- Gateway memory 14 -> 42 MiB RSS (about 1 MiB a minute, not yet flat), Origin 15 -> 23 MiB. The cache on disk grew 2 -> 15 MiB with the area the bots explored (known-file 34 KiB). Open file descriptors constant (13). CPU about 1 s a minute for each process (about 1.6% of a core for two players).
- 27 minutes cannot show whether the Gateway's growth levels off or leaks; a run of several hours with a fixed explored area is needed (not done). Gateway stats at the end: 8,236 REF hits (54.6 MB served from cache), 1,443 deltas, 0 failed deltas, 0 REF misses.

Not done in this round, and why: a real WAN path comparison (needs the production route, not approved); the production compression and RAW breakdown (F9S7's diagnostic results had not arrived in the records when this was written); further Adaptive Pacing work (treated as independent, no change this round; 8.9 and 8.10 stand); release-candidate re-cut (tag `v1.1.0-rc1` is unchanged; this branch has the later trace/pacing changes).
