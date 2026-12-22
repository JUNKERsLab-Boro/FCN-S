# FCN-S over A2F: experiment log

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
FCN-S reaches the tunnel in two places only (`Origin.Serve(net.Listener)` and the Gateway's `DialTimeout`). Chosen: a Rust sidecar (`experiments/a2f-fcn`), so **no Go code changes** and the default TCP path is untouched. FFI would save the loopback copy but couples two runtimes; a Go port would be a new implementation of an unreviewed design.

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
33 sequential joins, nothing restarted (`soak-quic-a2f-30min.log`). All 33 spawned and loaded 329 chunks; `delta_fails` 0, `ref_misses` 0. Sidecar RSS 4.1-4.3 MB and fds 8/9, flat. Origin RSS 12 to 15 MB, Gateway 12 to 18 MB, still rising at the end (cache growth or leak not separated; see NEXTGEN.md on the same question). The server sidecar logs `connection lost: closed by peer: 0` once per session: the QUIC client drops the connection on close without draining, so the last bytes of a session can be lost. Fix before any further use.

## Verdict (so far)
- **Do not adopt A2F.** It gives no measured network benefit; QUIC alone already includes reviewed encryption and is faster than TCP under loss.
- Worth continuing: **FCN-S over QUIC** (without A2F). KCP only if congestion control is turned on and measured again.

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
