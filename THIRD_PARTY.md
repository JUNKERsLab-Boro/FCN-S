# What is FCN-S's own and what is not

FCN-S is MIT licensed ([LICENSE](LICENSE)). This page lists everything in the repository or in its binaries that comes from somewhere else. Release archives carry the full licence texts in
`THIRD-PARTY-LICENSES.txt`. Audited 2026-12-29 (method and limits at the end). What exactly is in the binaries is collected from each build and compared with a register: [docs/LICENSING.md](docs/LICENSING.md).

## Own work

| Part | Where |
|---|---|
| Replacing chunk packets by references, the tunnel protocol and its authentication, ordering, resends | `internal/wire`, `internal/relay` |
| Packet-level deltas: inflate, compare with the last packet of the same chunk, rebuild and compress again to Paper's exact bytes, checked by SHA-256 | `internal/relay`, `internal/delta`, `internal/zl` |
| Persistent pack-file cache | `internal/store` |
| Reading the Minecraft stream | `internal/mc` |
| The QUIC layout: one shared connection, control stream for Keep Alives, keys from the pre-shared key, per-player limits, reconnecting | `internal/transport` |
| Programs, tests, benchmarks | `cmd`, `benchmarks`, `scripts/release-*` |

"Own" means written for this project. The ideas below it are not new, and FCN-S does not claim them: content addressing, copy/add deltas (as in VCDIFF, RFC 3284), W-TinyLFU cache admission
(Einziger, Friedman, Manes), count-min sketches, HMAC, HKDF.

**Not own: QUIC, BBR, TLS, compression.** FCN-S uses them; how well they work on a bad line is the merit of the projects below.

## Code copied into this repository

| Where | From | Licence | Changes |
|---|---|---|---|
| `internal/bbr` (all files) | [Hysteria 2](https://github.com/apernet/hysteria) `core/v2.14.1` (commit `9e099131`), `core/internal/congestion/bbr` and `common/pacer.go`. Copyright 2023 Toby | MIT, `internal/bbr/LICENSE` | One package, own imports; `cmp.Ordered` and a written-out constraint instead of `golang.org/x/exp`; test without testify. Five of the nine files are identical apart from the notice. **The algorithm and its parameters are unchanged** |
| of these: `bbr_sender`, `bandwidth_sampler`, `packet_number_indexed_queue`, `windowed_filter` | Hysteria's Go port of [Chromium's QUIC](https://github.com/google/quiche). Copyright The Chromium Authors | BSD-3-Clause, `internal/bbr/LICENSE.chromium` | by Hysteria |
| of these: `bandwidth`, `clock`, `pacer`, `ringbuffer` | [quic-go](https://github.com/quic-go/quic-go). Copyright 2016 the quic-go authors & Google, Inc. | MIT, `internal/bbr/LICENSE.quic-go` | by Hysteria |
| `scripts/check-disk.sh`, `safe-test.sh`, `clean-tmp.sh`, `lib/disk.sh`; `testbed/bench/diskguard.mjs`; `testbed/bench/b8x4/{bots,shaper,summarize,uplink}.mjs` and most of `run.mjs`; parts of `internal/statsdump` | [FCN](https://github.com/JUNKERsLab-Boro/FCN), same author | MIT | none, or small |
| Packet numbers per Minecraft version in `internal/mc` | looked up in [minecraft-data](https://github.com/PrismarineJS/minecraft-data) (MIT) | numbers only, no code | |

Corrected on 2026-12-29: the Chromium and quic-go notices were missing (Hysteria does not carry them either), from 2026-12-25 on. No release contains `internal/bbr`.

Added on 2026-12-30: the published v1.0.0-rc1 and v1.1.0-rc1 had come without any licence texts; `THIRD-PARTY-LICENSES.txt` was added to both. Record of the audit (Japanese):
[docs/audits/2026-12-29-third-party-review.md](docs/audits/2026-12-29-third-party-review.md).

## Linked into the binaries

| Module | Licence | For |
|---|---|---|
| Go 1.27.5 runtime and standard library | BSD-3-Clause; a patent grant; files under other notices (Inferno, Sun, Cephes, Rijndael, SLEEF, fiat-crypto) or made after others' work (Unicode, curve25519-dalek, ecGFp5, BoringSSL). **One origin is unresolved**: CRC-32 for amd64, constants and probably code from the Linux kernel ([evidence](docs/audits/2026-12-30-crc32-origin.md)) | |
| `github.com/apernet/quic-go` (fork of quic-go by the Hysteria authors) | MIT | QUIC |
| `github.com/refraction-networking/utls`, `github.com/andybalholm/brotli`, `github.com/klauspost/compress` | BSD-3-Clause, MIT, BSD-3-Clause (parts Apache-2.0, MIT) | come with the fork; FCN-S does not call them |
| `golang.org/x/crypto`, `x/net`, `x/sys` | BSD-3-Clause | come with the fork |
| `gopkg.in/yaml.v3` | MIT and Apache-2.0 | configuration |
| [libdeflate](https://github.com/ebiggers/libdeflate) 1.23 (release binaries) | MIT | compression identical to Paper's |
| GNU C Library (release binaries, static) | LGPL-2.1-or-later | its source comes with each release (`glibc-source.tar`), and ours with all modules to relink (`fcns-source.tar.gz`) |
| libgcc (release binaries, parts) | GPL-3.0 with the GCC Runtime Library Exception | |

## Used by tests only, not part of a release

mineflayer and node-minecraft-protocol (installed by npm), Paper, Velocity, Gate (downloaded by whoever runs the tests; none of their files is in this repository).

## Older commits

Between 2026-12-20 and 2026-12-25 the history contains `experiments/a2f-fcn`, a Rust experiment. Its record layer follows the message design of [a2f](https://github.com/kcjsa/a2f)
([Apache-2.0](https://www.apache.org/licenses/LICENSE-2.0)) and says so in the file; the unmodified library was a build dependency. It was removed, was never in a release, and nothing of it is in today's code
([A2F.md](docs/experiments/A2F.md)).

## How this was checked, and what that cannot show

- Every tracked source file was compared, in runs of 25 tokens, with all linked modules, the Go standard library, FCN and Hysteria `core/v2.14.1`. Reported: 3% or more in common. Only the files above came up
  (`internal/relay/pacedlisten_test.go`: 3%, ordinary test set-up).
- `internal/bbr` was compared line by line with Hysteria. Its comments were compared with Chromium's: 71 to 96% of the runs of eight words are the same in the four files named above.
- This cannot find code taken from a project nobody thought of. Parts of FCN-S were written with an AI assistant (see the commits' co-author lines). No lawyer has looked at it.
