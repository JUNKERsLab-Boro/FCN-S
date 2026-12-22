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

## Not yet done
- Phase 1 compile and test in the lab; Phase 2 standalone benchmark; Phase 3 integration choice; Phase 4 reliability layer; Phase 5–10 measurements. Nothing measured for A2F yet.
