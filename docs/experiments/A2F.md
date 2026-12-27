# FCN-S over A2F: experiment log

> The Rust sidecar and its scripts and raw data (`experiments/a2f-fcn`, `benchmarks/a2f`) are not on main. They stay in the history: the sidecar up to commit 418d7d8, the data up to commit 6d0b3c1.

Branch `experiment/fcns-over-a2f` (worktree `/Users/yuma/FCN-S-a2f`), base `nextgen` cdc9154.
Upstream A2F pinned at `fb76835fca61f26249ec31a90c076264cbe73a80` (kcjsa/a2f, Apache-2.0, crate 0.4.0 per README). Not vendored; clone kept in scratchpad.

## Phase 1: A2F static analysis (done, read of source; not yet compiled or run)

Scope read: `src/lib.rs`, `src/config.rs`, `src/error.rs`, `src/crypto/multilayer.rs`, `src/protocol/{packet,buffer}.rs`, `src/shuffle/scheduler.rs`. No `cargo` on the Mac; compile planned in k3s pod.

### What A2F is
- Not a transport. It is a message layer: `Packet{session_id, seq, timestamp, payload_type, payload}` serialized with `bincode`. No socket, no MTU handling, no fragmentation, no ACK, no retransmission, no congestion or flow control.
- Encryption: per message random 96-bit nonce, AES-256-GCM for data. Session key is random 32 B per key packet, wrapped by AES-256-GCM inside ChaCha20-Poly1305 with keys HKDF-derived from one static 32-byte master key.
- Pairing: key and data packets are matched by the receiver; out-of-order arrival is buffered.
- Replay: sliding window on a sequence number.
- Dummy and heartbeat packets exist, but nothing emits them automatically. `ShuffleScheduler` probabilities (`key_probability`, `dummy_probability`, `max_burst`) are not used by `send_*`.

### Overhead (from source; to verify by bytes in Phase 2)
- Data packet: bincode header (session_id 8, seq 8, timestamp 8, enum tag 4, length 8 = 36 B) + nonce 12 + tag 16 + payload.
- Key packet: header 36 + 24 (two nonces) + 48 (AES-wrapped key: 32+16 tag) + 16 (ChaCha tag) = about 124 B.
- A 1 MiB chunk therefore becomes one datagram of about 1 MiB. Any UDP use must add fragmentation.

### Findings
Issues found during review are kept in a private report, not in this public repository.

### Missing for FCN-S use
- Fragmentation/reassembly for MTU, retransmission (selective), ACK, RTT estimate, flow and congestion control, bounded send/receive buffers, session resume/reconnect, and a per-stream API. All must come from elsewhere (the existing FCN-S/A2F plan: reuse proven designs).

### Licence
Apache-2.0 (LICENSE file present). Redistribution allowed with notice; not yet vendored.

## Phase 2: unmodified A2F, standalone
Raw data `benchmarks/a2f/original-fb76835.txt` (3 runs, k3s pod, QEMU CPU **with AES-NI but without PCLMULQDQ**, so GHASH is software and throughput is far below real hardware). One key packet and one data packet per message.

| payload | encrypt MB/s | decrypt MB/s | wire overhead | dec p99 us |
|---|---|---|---|---|
| 64 B | 28 | 9 | 294% | 24 |
| 1 KiB | 137 | 81 | 18% | 31 |
| 64 KiB | 167 | 147 | 0.3% | 570 |
| 1 MiB | 132 | 137 | 0.02% | 8501 |

12 allocations per message; RSS about 3-4 MB; 3 threads scale to about 2.6x at 1 KiB. Key packet 124 B, dummy packet 36 B (nothing emits dummies by itself).

## Phase 3: integration
FCN-S reaches the tunnel in two places only (`Origin.Serve(net.Listener)` and the Gateway's `DialTimeout`). Chosen: a Rust sidecar (`experiments/a2f-fcn`, removed in F9A9; last in commit 418d7d8), so **no Go code changes** and the default TCP path is untouched. FFI would save the loopback copy but couples two runtimes; a Go port would be a new implementation of an unreviewed design.

```
Gateway -> a2f-fcn client ==(tcp | quic | kcp)== a2f-fcn server -> Origin
```
Switch on by pointing the Gateway's `origin_addr` at the client sidecar. Options: `--transport tcp|quic|kcp`, `--crypto none|a2f|orig`, `--psk-file`, `--cert`.

- `a2f` (A2F-FCN Experimental): Noise `NNpsk0_25519_ChaChaPoly_SHA256` handshake (`snow`), then A2F's key-record plus data-record structure with per-direction keys. It is an experiment, **not a reviewed cryptographic product**.
- `orig`: unmodified A2F over a length-prefixed stream, for comparison only.
- `none`: lab only. TCP and KCP are then unencrypted; QUIC keeps its own TLS.
- Reliability, ordering, congestion and flow control come from the transport. A2F's out-of-order tolerance has no role on an ordered stream.
- Stream per player connection; chunks and Keep Alive of one player still share one stream (no separate control stream: it would break FCN-S ordering).

## Phase 5-6: transport comparison (synthetic join, netem)
`benchmarks/a2f/netbench.py`: origin streams 2 MiB in 8 KiB frames, client pings every 0.5 s behind it. netem on loopback (MTU 1500, offloads off), only the sidecar-sidecar (or direct) port. 210 runs, all finished, every ping answered. Full tables with ranges: `net-sidecar.md`. No WireGuard; one flow; synthetic bytes, not Minecraft. An earlier run that dropped late pongs is kept as `net-sidecar-pingbiased.*` and must not be used for latency.

Seconds to receive 2 MiB:

| condition | tcp-none | tcp-a2f | quic-none | quic-a2f | kcp-none | kcp-a2f |
|---|---|---|---|---|---|---|
| rtt30 | 0.31 | 0.34 | 0.32 | 0.35 | 0.29 | 0.20 |
| rtt30-1mbit | 18.00 | 18.24 | 18.05 | 18.22 | 24.51 | 31.26 |
| rtt30-loss13 | 26.50 | 24.65 | 6.24 | 9.66 | 0.76 | 0.76 |
| rtt400 | 3.61 | 4.41 | 3.92 | 4.34 | 2.25 | 2.03 |
| rtt30-burst | 4.14 | 3.89 | 0.38 | 2.77 | 0.41 | 0.45 |
| bloat-1mbit | 18.00 | 18.20 | 18.00 | 18.16 | 36.54 | 48.04 |
| rtt30-outage3s | 8.00 | 8.05 | 6.42 | 6.43 | 7.89 | 8.01 |

Worst ping (ms):

| condition | tcp-none | tcp-a2f | quic-none | quic-a2f | kcp-none | kcp-a2f |
|---|---|---|---|---|---|---|
| rtt30 | 62 | 92 | 66 | 96 | 33 | 62 |
| rtt30-1mbit | 17499 | 12740 | 17548 | 17536 | 21560 | 27753 |
| rtt30-loss13 | 26000 | 15942 | 4736 | 9154 | 261 | 264 |
| rtt400 | 2708 | 2705 | 3400 | 3312 | 1748 | 1122 |
| rtt30-burst | 3640 | 2452 | 66 | 2261 | 33 | 62 |
| bloat-1mbit | 17501 | 12618 | 17494 | 17656 | 33970 | 44032 |
| rtt30-outage3s | 7498 | 6648 | 5919 | 5932 | 7383 | 7382 |

Wire KiB (IP headers included):

| condition | tcp-none | tcp-a2f | quic-none | quic-a2f | kcp-none | kcp-a2f |
|---|---|---|---|---|---|---|
| rtt30 | 2180 | 2183 | 2185 | 2200 | 3582 | 2907 |
| rtt30-1mbit | 2194 | 2216 | 2198 | 2217 | 2312 | 2294 |
| rtt30-loss13 | 2209 | 2232 | 2190 | 2211 | 2826 | 3081 |
| rtt400 | 2170 | 2200 | 2186 | 2203 | 4333 | 2705 |
| rtt30-burst | 2183 | 2187 | 2187 | 2205 | 3129 | 3010 |
| bloat-1mbit | 2194 | 2216 | 2198 | 2219 | 6762 | 6613 |
| rtt30-outage3s | 2194 | 2208 | 2189 | 2204 | 2745 | 2839 |

```mermaid
xychart-beta
  title "rtt30-loss13: seconds to receive 2 MiB (median of 3)"
  x-axis ["tcp-none", "tcp-a2f", "quic-none", "quic-a2f", "kcp-none", "kcp-a2f"]
  y-axis "s" 0 --> 31
  bar [26.50, 24.65, 6.24, 9.66, 0.76, 0.76]
```
```mermaid
xychart-beta
  title "rtt30-1mbit: seconds to receive 2 MiB (median of 3)"
  x-axis ["tcp-none", "tcp-a2f", "quic-none", "quic-a2f", "kcp-none", "kcp-a2f"]
  y-axis "s" 0 --> 36
  bar [18.00, 18.24, 18.05, 18.22, 24.51, 31.26]
```
```mermaid
xychart-beta
  title "bloat-1mbit: seconds to receive 2 MiB (median of 3)"
  x-axis ["tcp-none", "tcp-a2f", "quic-none", "quic-a2f", "kcp-none", "kcp-a2f"]
  y-axis "s" 0 --> 56
  bar [18.00, 18.20, 18.00, 18.16, 36.54, 48.04]
```

Reading:
- **A2F changes nothing about network behaviour.** Within each transport, `none`, `orig` and `a2f` overlap. What differs is the transport.
- At 13% loss KCP finishes in under 1 s, QUIC in 6-10 s, TCP in about 26 s. The KCP setting used (`fastest`, no congestion control) buys this by sending more: about 3x the bytes under bufferbloat, and twice the time of TCP at 1 Mbit. It is not fair to other traffic.
- QUIC is about 4x faster than TCP at 13% loss and equal elsewhere, with TCP-like wire bytes.
- A2F's cost over `none`: 1-2% more bytes; one extra round trip at setup on TCP and QUIC; CPU differences are hundredths of a second.
- n=3; several cells (burst, loss) have wide ranges. Do not read small differences.

## Phase 7: real Minecraft traffic
Join, cold and warm cache, through direct, tcp+a2f, tcp+orig, quic+a2f and kcp+a2f: all logged in, loaded 329+ chunks, packet order matched, `Corrupt` 0, `DeltaFails` 0, `RefMisses` 0; warm joins served from cache (REF hits) on every link.

Gate 0.83.4, Paper, FCN-S NextGen, one player, 13% loss + 15 ms each way on the Gateway-Origin link only; 3 runs, median [min-max] seconds. kaN shows Keep Alives received in 40 s.

| link | spawn s | 250th chunk s | Keep Alive max gap s |
|---|---|---|---|
| base | 2.89 [2.06-3.10] | 20.09 [17.73-20.65] | 6.36 [5.92-6.98] |
| tcp-a2f | 2.42 [2.39-6.31] | 22.01 [19.39-22.39] | 6.44 [5.03-6.98] |
| quic-none | 3.52 [2.14-3.84] | 8.74 [7.42-11.29] | 1.72 [1.68-2.58] |
| quic-a2f | 2.63 [2.24-3.59] | 8.18 [6.65-11.07] | 2.42 [1.56-2.87] |
| kcp-a2f | 2.04 [2.03-2.12] | 5.92 [5.85-5.95] | 1.22 [1.08-1.23] |

## Phase 10: 30-minute reconnect run (quic+a2f)
33 sequential joins, nothing restarted (`soak-quic-a2f-30min.log`). All 33 spawned and loaded 329 chunks; `delta_fails` 0, `ref_misses` 0. Sidecar RSS 4.1-4.3 MB and fds 8/9, flat. Origin RSS 12 to 15 MB, Gateway 12 to 18 MB, still rising at the end (cache growth or leak not separated; see NEXTGEN.md on the same question). The server sidecar logs `connection lost: closed by peer: 0` once per session: the QUIC client drops the connection on close without draining, so the last bytes of a session can be lost. The client now waits for the peer to close (`linger`).

## Verdict after F9A3 (superseded by the F9A5 verdict)
- **Do not adopt A2F.** It gives no measured network benefit; QUIC alone already includes reviewed encryption and is faster than TCP under loss.
- Worth continuing: **FCN-S over QUIC** (without A2F). KCP only if congestion control is turned on and measured again.

## F9A5: hybrid redesign study

Question: can any A2F-derived idea make FCN-S over QUIC clearly and reproducibly better? QUIC keeps its own TLS in every variant.

### Where A2F and QUIC/FCN-S overlap
- A2F is a message layer. Encryption, ordering, loss recovery, congestion control and connection setup are already done by QUIC, so those parts of A2F add nothing on top of it.
- The one idea QUIC does not have built in: A2F sends two related pieces separately and joins them at the receiver.
- FCN-S already has a similar split: a short reference (REF) or the body (DATA), with WANT/HAVE to fetch what is missing. A content-addressed cache can recover a body by hash, independently of transport retransmission.

### Architectures
| # | design | what it takes from A2F | state |
|---|---|---|---|
| 1 | Split each record into two halves plus XOR parity on 3 QUIC streams; any 2 rebuild it (`quicpar`) | separate delivery, join at receiver | prototyped, measured |
| 2 | Keep transport queues short (64 KiB) so FCN-S `ItemPrio` can let Keep Alive overtake chunks (`bq`) | nothing | prototyped, measured |
| 3 | BBR instead of CUBIC (`bbr`) | nothing | prototyped, measured. quinn marks its BBR "Experimental! Use at your own risk." |
| 4 | Separate high-priority stream for Keep Alive and chat, with a sequence barrier so play packets are not reordered against chunks | nothing | design only |
| 5 | REF and control on a reliable stream; chunk bodies on QUIC DATAGRAM with FEC; a lost body is requested again with WANT by hash; delivery to the client stays in original order | key/data split mapped to ref/body | design only |
| 6 | Turn parity on only when measured loss and spare bandwidth justify it | separate delivery | design only |
| 7 | Fast resume: TLS session tickets plus a persisted known-hash set. 0-RTT data can be replayed, so only idempotent messages may use it | the idea of a long-lived shared key, replaced by QUIC's reviewed resumption | design only |

A2F's custom cryptography is used in none of the new designs. No source for "A2F-EL" was found in the pinned repository.

### Measurement
`benchmarks/a2f/netbench.py`, same synthetic join as above (2 MiB, netem on loopback, one QEMU pod). 5 repetitions for 8 conditions, 3 for 256 kbit/s and the fairness runs; 489 runs, all finished with a matching SHA-256 of the whole stream (integrity and order). Variant order randomised per repetition. Raw: `hybrid-main.jsonl`, `hybrid-slow.jsonl`, `hybrid-fair.jsonl`; median and min-max of every cell, including fairness: `hybrid-raw.md`.

### Relative scores
Rules were committed before the run (`score.py`, commit ff1000d). Weights: chunk speed 30, Keep Alive and chat delay 25, WAN bytes 20, outage recovery 15, CPU and memory 10. Per-condition ratios are clipped to [1/3, 3]; the unclipped total shows how much the clipping hides.

### Score A: FCN-S over TCP = 100

| variant | speed /30 | latency /25 | wan /20 | recovery /15 | cpu+mem /10 | total [95% CI] | unclipped total | unfinished runs |
|---|---|---|---|---|---|---|---|---|
| quic-none-bbr | 50.6 | 40.2 | 20.1 | 13.3 | 5.1 | 129.2 [126.9-138.9] | 325.9 | 0 |
| quic-none | 46.9 | 38.2 | 20.1 | 19.0 | 4.8 | 129.1 [121.4-136.7] | 132.7 | 0 |
| quic-none-bbr-bq | 34.9 | 48.4 | 20.0 | 18.1 | 5.2 | 126.6 [125.8-135.3] | 284.2 | 0 |
| quic-orig | 45.2 | 37.6 | 19.8 | 19.0 | 4.3 | 125.9 [120.0-133.2] | 127.9 | 0 |
| quic-a2f | 44.6 | 35.3 | 19.9 | 19.3 | 4.4 | 123.4 [119.6-131.2] | 125.1 | 0 |
| quic-none-bq | 32.7 | 47.4 | 19.9 | 17.9 | 4.8 | 122.7 [121.3-130.9] | 165.0 | 0 |
| quicpar-none-bbr | 42.5 | 35.4 | 13.4 | 14.6 | 3.7 | 109.7 [106.7-117.9] | 320.6 | 0 |
| quicpar-none | 35.4 | 28.8 | 13.4 | 20.8 | 3.4 | 101.8 [94.0-107.7] | 101.8 | 0 |
| tcp-none | 30.0 | 25.0 | 20.0 | 15.0 | 10.0 | 100 (reference) | 100.0 | 0 |

### Score B: FCN-S over QUIC (no A2F) = 100

| variant | speed /30 | latency /25 | wan /20 | recovery /15 | cpu+mem /10 | total [95% CI] | unclipped total | unfinished runs |
|---|---|---|---|---|---|---|---|---|
| quic-none-bbr | 50.0 | 41.2 | 20.0 | 10.5 | 10.5 | 132.1 [130.6-135.8] | 219.2 | 0 |
| quic-none-bbr-bq | 35.0 | 49.5 | 19.9 | 14.2 | 10.8 | 129.4 [127.0-130.2] | 194.8 | 0 |
| quic-none-bq | 21.2 | 46.4 | 19.8 | 14.1 | 10.0 | 111.5 [107.3-116.1] | 120.0 | 0 |
| quicpar-none-bbr | 42.0 | 36.2 | 13.4 | 11.5 | 7.6 | 110.8 [108.7-116.2] | 211.7 | 0 |
| quic-none | 30.0 | 25.0 | 20.0 | 15.0 | 10.0 | 100 (reference) | 100.0 | 0 |
| quic-orig | 28.4 | 24.1 | 19.7 | 15.0 | 8.9 | 96.1 [91.9-103.6] | 96.1 | 0 |
| quic-a2f | 28.0 | 22.5 | 19.8 | 15.2 | 9.1 | 94.6 [91.9-101.1] | 94.6 | 0 |
| tcp-none | 19.2 | 16.4 | 19.9 | 11.8 | 20.8 | 88.0 [85.6-92.3] | 86.6 | 0 |
| quicpar-none | 21.8 | 18.0 | 13.4 | 16.4 | 7.0 | 76.5 [71.9-83.2] | 76.5 | 0 |

**Disqualified regardless of score:** `quic-orig` (unmodified A2F), because of the security issues recorded in the private report. No ordering or corruption failure was seen in any variant.

### Contribution of A2F-derived technology (against plain QUIC)
- A2F-FCN record layer (`quic-a2f`): 94.6 [91.9-101.1]. Unmodified A2F (`quic-orig`): 96.1 [91.9-103.6]. No gain.
- Parity split alone (`quicpar-none`): 76.5 [71.9-83.2]. Worse: +50% bytes, 50% slower at 1 Mbit/s and 256 kbit/s.
- Parity split on top of BBR (`quicpar-none-bbr`) against BBR alone: 110.8 against 132.1. Median times at 13-20% loss are slightly better or equal (0.60/0.89 s, 2.75/3.30 s, 1.42/1.43 s) but the ranges overlap, and it costs +50% bytes and +50% time when bandwidth is the limit. Not a reproducible improvement.
- Possible reason (not verified): the three streams share one QUIC connection, so one lost packet can carry pieces of several shards, and one congestion window limits all three.

### What did improve, and what it costs
- BBR (not from A2F): at 13% loss and 30 ms RTT, 2 MiB takes 0.89 s [0.41-1.41] against 9.14 s [7.38-14.81]; at 200 ms RTT 3.3 s against 40.8 s; at 20% loss 1.4 s against 17.3 s.
- BBR is worse after a 10 s outage: 24.1 s against 13.5 s. The 3 s outage is slightly worse (6.8 against 6.4 s).
- The bounded queue (`bq`) cuts p95 ping behind a bulk transfer at 1 Mbit/s from 17 s to 3.5 s (256 kbit/s: 67 s to 14 s), but the fixed 64 KiB window makes transfers 3-4x slower at high RTT (400 ms: 14.7 s against 3.9 s). It needs a window that follows bandwidth x RTT before it could be used.
- TCP stays the cheapest in CPU and memory (about 3.4 MB against 6.5 MB peak RSS per sidecar).

### Fairness (two flows, one link; 3 repetitions)
At 2 Mbit/s and at 1% loss, BBR against a TCP flow looks like CUBIC QUIC against TCP (11.3/18.1 s and 10.8/18.0 s): QUIC finishes first in both, TCP is not starved. Many players, deep queues and real competing traffic were not tested.

### Limits of these numbers
Synthetic bytes, loopback netem with random loss, no WireGuard, one pod. BBR is expected to look good under random loss that is not caused by congestion; real links may differ. Chat was not measured separately (it shares the ping path). WAN savings from FCN-S deduplication are the same for every transport and are not part of the WAN item. Reconnect traffic was not measured apart from the outage runs. Short fast transfers carry only one or a few pings. CPU is read in 10 ms ticks.

### Minecraft check (FCN-S NextGen, Gate 0.83.4, Paper, one player, 13% loss + 15 ms each way on the sidecar link, 60 s)
Median [min-max] of 3 runs.

| link | spawn s | 250th chunk s | Keep Alive max gap s |
|---|---|---|---|
| direct (no sidecar) | 3.38 [2.40-12.78] | 17.68 [13.97-46.37] | 4.73 [4.19-5.59] |
| quic-none | 3.85 [2.41-3.97] | 8.85 [8.18-11.61] | 2.42 [1.92-2.54] |
| quic-none + BBR | 2.79 [2.58-3.66] | 7.52 [6.66-9.36] | 1.15 [1.15-1.17] |

All 9 joins stayed connected, packet order matched (`ORDER_OK`), `Corrupt` 0, `DeltaFails` 0, `RefMisses` 0; the sidecar logs were empty, so the earlier close-time "closed by peer" message is gone. The server sent some packets the client had not received when the 60 s run ended (38-123 per run; assumed to be the tail in flight, not verified). BBR clearly shortens the longest Keep Alive gap; on the 250th chunk the ranges overlap. Loaded chunk counts differ between runs (329-1093), so only the early milestones are compared. A first batch of runs was discarded: the harness had Velocity forwarding off and every join was refused.

### Verdict (F9A5)
- **No A2F-derived design is adopted.** None is clearly and reproducibly better than plain FCN-S over QUIC.
- The large gain under loss comes from BBR, which is a standard congestion controller and unrelated to A2F. It is a candidate, not a default: quinn labels it experimental and it recovered worse from a 10 s outage. Next checks would be real lossy links, competing traffic and many players.
- Not prototyped: designs 4-7. Design 5 (cache-based recovery) is the one that uses something TCP and QUIC cannot know, the content hash.

## Security
Treat both A2F and A2F-FCN Experimental as unreviewed. Review findings are kept in a private report. The sidecar limits sessions (256) and record sizes; `orig` and `none` modes must never face a public network.

## Known limits
Single-threaded sidecar (upstream `A2FSender` is not `Send`). QUIC client accepts one pinned self-signed certificate written by the server (copy it by hand). No reconnect of a broken tunnel: the Gateway redials per player as before. KCP close handling not tested under failure. Not done: payload-size speed of the modified record layer, A2F-EL (no source found in the pinned repository), WireGuard-inside runs, the rest of the loss/RTT/bandwidth/jitter/reorder grid, 2-32 players, restarts of Paper/Gateway/Origin/sidecar, 1 h and 2 h endurance.

## Reproduce
In a disposable pod with `NET_ADMIN` (`rust:1-trixie`; `apt-get install iproute2 ethtool python3`):
```
cd experiments/a2f-fcn && cargo test --release && cargo build --release
cd benchmarks/a2f && BIN=../../experiments/a2f-fcn/target/release/a2f-fcn python3 netbench.py > net.jsonl && python3 summarize.py net.jsonl
```

Follow-up study: [F9A6](F9A6.md).
