# FCN-S — FCN Storage

FCN-S keeps the shareable Minecraft data a home Paper server has already
sent (chunk packets, to begin with) in a persistent, bounded cache on a VPS,
so that later the home uplink only has to send short references. It is a
separate project from [FCN](https://github.com/JUNKERsLab-Boro/FCN), which
reduces tunnel traffic with compression and an in-RAM mirrored cache.

```
player ──(Minecraft auth + encryption)──> Velocity (VPS)
Velocity ──(plain Minecraft protocol, modern forwarding)──> FCN-S gateway (VPS) ── persistent cache
FCN-S gateway ══(FCN-S protocol inside WireGuard)══> FCN-S origin (home) ──> Paper
```

Design (Japanese): [DESIGN.md](DESIGN.md).

## Overview

- Written in Go. No client mod is needed: players use an ordinary Minecraft
  Java client and the usual server address.
- A **gateway** on a VPS keeps a persistent, size-bounded content-addressed
  cache; an **origin** next to the home Paper server replaces chunk packets
  the gateway already holds with short references.
- The two sides talk the authenticated FCN-S protocol (pre-shared key, HMAC),
  for example inside a WireGuard tunnel (see [docs/DEPLOY.md](docs/DEPLOY.md)).
- A proxy that terminates Minecraft authentication and encryption (for
  example [Gate](https://github.com/minekube/gate) or Velocity, with modern
  forwarding) sits in front of the gateway. Minecraft online-mode
  authentication is not disabled for players.

## How much it saves

Share of the bytes that did not have to cross the gateway-origin link, whole sessions. All conditions, every run and the reasons: **[docs/PERFORMANCE.md](docs/PERFORMANCE.md)**.

| Version | Where | Situation | Saved |
|---|---|---|---|
| **v1.0.0-rc1** | **production, real players** | first night / first two days | **about 14% / about 5%** |
| v1 (references only) | test, bots | first join | -0.4 to -1.7% (more traffic) |
| | | joining again | 41 to 86%; 97% in a small settled world |
| | | first join after a Paper restart | about 0% |
| v3 (deltas; on main, **never in production**) | test, one bot, release binaries, 3 to 6 runs | first join | -1.0 to -1.7% (more traffic) |
| | | joining again, world at rest | 95 to 96% |
| | | after a Paper restart: the first the cache sees / later ones | 77 to 83% / 95 to 96% (QUIC) |
| | | after a Paper restart, area just generated | **-2 to 8%** |
| | | flying around | 23 to 88% |

Do not expect the test figures in real use: bots come back to the same chunks, and most of the bytes of long real sessions are not chunks. Why production saves so little is only partly explained.

## Limits and known issues

- Only play-state Chunk Data is cached, for client protocols 764 to 775
  (`internal/mc`). Other traffic is passed through.
- Encrypted streams cannot be cached: the FCN-S origin must see plain
  Minecraft frames, so the proxy in front must terminate player encryption,
  and the gateway-origin link must be protected (WireGuard, authenticated
  FCN-S protocol).
- The gateway and origin must be reachable from each other; the origin's
  listener should not be exposed to untrusted networks.
- Bedrock (Geyser/Floodgate) paths are not handled by FCN-S.
- v3 and its QUIC transport have run in test environments
  only, with synthetic players and an independent client library. Not yet done:
  the original Java client over QUIC, a Bedrock login beside it, operation for days,
  a security audit by a third party.

## Attribution

Please keep the copyright notice and the license text in copies. Original
project: FCN-S, https://github.com/JUNKERsLab-Boro/FCN-S (author:
JUNKERsLab-Boro).

## Status

| part | state |
|---|---|
| Phase 1: persistent content-addressed cache (pack files, limits, restart, corruption detection) | **implemented and tested** (`internal/store`) |
| Phase 2: chunk awareness | partial: only play-state Chunk Data (protocols 764 to 775) is cached, keyed by SHA-256 of the whole frame (`internal/mc`) |
| Phase 3: references from home, delivery from the VPS cache | **implemented and tested** (`internal/relay`, `internal/wire`, `cmd/fcns-gateway`, `cmd/fcns-origin`), tunnel protocol FCN-S v3 (deltas, short references: [docs/NEXTGEN.md](docs/NEXTGEN.md)); speaks v2 with a v1.0.0-rc1 peer, **not compatible with FCN v2/v3/v4 or FCN-S v1** |
| Phase 4: prefetch with bandwidth and priority control | design only |
| QUIC transport (optional, `transport: quic`; default is TCP) | **implemented and tested**, not in production: BBR, one shared connection, control stream. [Release notes (draft)](docs/RELEASE-v3-quic.md). Settings, monitoring, staged migration, rollback: [docs/QUIC.md](docs/QUIC.md) |
| deployment and rollback | [docs/DEPLOY.md](docs/DEPLOY.md). v1.0.0-rc1 has been in production since 2026-12-11; later versions have not |
| measurements | [docs/PERFORMANCE.md](docs/PERFORMANCE.md) |

## The cache (Phase 1)

- Objects are identified by the SHA-256 of their content; storing the same
  content twice keeps one copy.
- **Pack store** (default): append-only segment files (64 MiB) with a 52-byte
  record header (CRC-32C of header and payload, full key). An in-memory
  open-addressing index (32 bytes per slot, grown as needed) and a 16 MiB LRU
  of hot objects.
- Limits: `max_bytes` (default 2 GiB) and a free-space floor `min_free_bytes`
  (default 5 GiB, statfs). The oldest segment is evicted first; objects read
  since it was sealed are copied forward (up to 25% of the segment). When
  even eviction cannot make room, `Put` returns `ErrNoSpace` and the caller
  sends the data normally.
- Restart: an index snapshot (`packs/index.fcsi`, written atomically on
  Close and when segments fill, at most once a minute) restores the index
  without reading the data; each segment is checked (size, first and last
  record headers) and only bytes written after the snapshot are scanned.
  A damaged or mismatching snapshot falls back to scanning. 1 GiB: 12.9 ms
  instead of 950 ms, 5 MiB snapshot (0.5% extra writes); recovery after
  SIGKILL is tested ([benchmarks/LARGE_RESULTS.md](benchmarks/LARGE_RESULTS.md)).
  A torn record at the end of the last segment (crash mid-write) is cut off.
- Corruption: header CRC, key match, payload CRC-32C and SHA-256 are checked
  on every read; a corrupt object is removed and reported as a miss.
  `fcns-cache verify` checks everything. CRC-32C only detects accidents;
  authenticity comes from the (future) authenticated FCN-S protocol.
- One process per cache directory (flock). Only files the store created,
  with its own names, are ever deleted.
- A file-per-object store (`store: files`) exists for comparison.

Synthetic benchmark (`fcns-bench`, Apple M1, APFS, page
cache warm; 256 MiB of objects shaped like real chunk packets, mean 4.4 KB):

| | pack | file per object |
|---|---|---|
| Put | 61,491 objects/s, CPU 0.66 s | 5,113 objects/s, CPU 9.15 s |
| Get after restart p50 / p99 | 4.0 / 9.3 µs | 100 / 160 µs |
| index restore on start | 60 ms | 272 ms |
| heap after start | 4.0 MiB | 11.7 MiB |
| disk allocated / files | 259 MiB / 6 | 378 MiB / 60,878 |
| hit rate, half fits, Zipf reads | 96.2% | 96.6% |

Repeated 3 times per combination with and without the RAM cache, in
separate processes (B6S2 Stage A): [benchmarks/STAGE_A_RESULTS.md](benchmarks/STAGE_A_RESULTS.md).
A restarted process holding 61k objects uses 23 MiB RSS (pack, RAM cache
off) or 59 MiB (16 MiB RAM cache).

On the ConoHa VPS (1 vCPU, 462 MiB RAM, ext4; 64 MiB synthetic, 3 runs,
B6S2 Stage B): pack Put 52,947 objects/s, a restarted process uses 8 MiB RSS
(40 MiB with the 16 MiB RAM cache), cold start 278 ms; cold reads from the
file store show the disk's latency (p50 0.57 ms, p99 3.1 ms), the pack
store's were served after readahead filled the page cache (64 MiB fits in
RAM; caches larger than RAM are not measured yet):
[benchmarks/STAGE_B_RESULTS.md](benchmarks/STAGE_B_RESULTS.md).

Not measured: caches larger than the VPS's RAM.
Raw results: [benchmarks/results](benchmarks/results).

## Install

Releases have static binaries for linux/amd64 and linux/arm64; no library has to be installed. Download `fcns-linux-ARCH.tar.gz` (up to v1.1.0-rc1: the bare programs)
and `SHA256SUMS` from the [releases](https://github.com/JUNKERsLab-Boro/FCN-S/releases), then:

```sh
sha256sum -c --ignore-missing SHA256SUMS && tar -xzf fcns-linux-*.tar.gz
```

Inside are `fcns-gateway-linux-ARCH` (VPS), `fcns-origin-linux-ARCH` (home) and the licences. If you pass the programs on, pass the licence files on too.

Setting up: [docs/DEPLOY.md](docs/DEPLOY.md). The pre-releases up to v1.1.0-rc1 were built without libdeflate and save less on changed chunks.
How a release is made: [docs/RELEASING.md](docs/RELEASING.md).

## Build, test, run

```sh
scripts/safe-test.sh --class light -- go test ./...
scripts/safe-test.sh --class full -- go test -race ./...
go build -o bin/ ./cmd/...
bin/fcns-cache -c fcns.example.yaml stats      # open (restore) a cache and print its state
bin/fcns-cache -c fcns.example.yaml verify     # read every object, drop corrupt ones
scripts/safe-test.sh --class full -- bin/fcns-bench -bytes 256MiB -dump <recorded stream>
```

This builds without libdeflate, which works but sends more for changed chunks; to build as the releases
are, see [docs/QUIC.md](docs/QUIC.md#build).

`scripts/safe-test.sh` runs a command under disk-space supervision (it
refuses to start and stops the command when free space is low); see
[scripts](scripts). Configuration: [fcns.example.yaml](fcns.example.yaml).

## Own work and other people's

FCN-S's own part is the caching: references, packet-level deltas, the tunnel protocol, the store, and how QUIC connections are laid out. **QUIC, BBR, TLS and compression are not**: QUIC is
[quic-go](https://github.com/quic-go/quic-go) in the fork of the [Hysteria](https://github.com/apernet/hysteria) authors, `internal/bbr` is copied from Hysteria 2, whose BBR is a port of
[Chromium's](https://github.com/google/quiche), and [libdeflate](https://github.com/ebiggers/libdeflate) compresses. Sources, licences and changes, file by file: [THIRD_PARTY.md](THIRD_PARTY.md).

## License

MIT. Copyright (c) 2026 JUNKERsLab-Boro. Original project: FCN-S, https://github.com/JUNKERsLab-Boro/FCN-S. See [LICENSE](LICENSE); parts by others: [THIRD_PARTY.md](THIRD_PARTY.md).
