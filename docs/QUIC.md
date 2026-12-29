# FCN-S over QUIC

Status: BBR, one shared connection and the control stream are the **adopted QUIC configuration** of FCN-S v3 (owner's decision, F9A10).
`transport: quic` alone selects it. The default transport stays **TCP**. On main; not tagged and not in production: each needs its own approval.
Release notes (draft): [RELEASE-v3-quic.md](RELEASE-v3-quic.md).
Measurements: [experiments/F9A9.md](experiments/F9A9.md) (comparison, soak, real WAN), [experiments/F9A10.md](experiments/F9A10.md) (final checks).

## Architecture

```
player - proxy (Velocity/Gate) - fcns-gateway === tunnel over WireGuard === fcns-origin - Paper
                                      |  TCP:  one connection per player             |
                                      |  QUIC: streams on one shared connection,     |
                                      |        or on one connection per player       |
```

- `internal/transport` carries sessions. Both ends see `net.Conn` / `net.Listener`; the relay code and the
  tunnel protocol (`internal/wire`: handshake, versions, DATA/REF/DELTA/WANT/STORED/ACK) are the same on TCP and QUIC.
- A session is one bidirectional stream. Its first byte says what it is (session, session that wants a control
  stream, control stream). Everything that must stay in order is on that one stream.
- `internal/bbr` is Hysteria 2's BBR controller, a port of Chromium's (copied; MIT and BSD-3-Clause, see [THIRD_PARTY.md](../THIRD_PARTY.md)), on `apernet/quic-go`, a fork
  of quic-go that lets a program replace the congestion controller. Upstream quic-go has no BBR.

### Control stream

With `control_stream: true` (default) play-state Keep Alives leave the session's stream and use a second stream with a higher
priority. Nothing else does: chat, entities and chunks depend on each other's order and stay on the session stream.
What keeps this safe:

- The origin names the session with a random 16-byte token on the session stream; the control stream shows it once.
- Each Keep Alive carries a stream offset: where the play state began, or the end of the last Keep Alive that had to go
  in line because the control stream was not up yet. The gateway holds it until the session stream has got there.
- Before a frame that leaves the play state the origin sends how many Keep Alives must have arrived; the gateway waits.
- Once a session uses the control stream it never switches back, so the Keep Alives' own order holds.
- If the control stream breaks, the session ends rather than continuing with a Keep Alive missing.
- The origin reads ahead of the tunnel (at most 8 MiB per session) to find Keep Alives behind bulk. Chunks wait there
  *unencoded*; reference, delta or full is decided when the tunnel has room.

### Security

- TLS 1.3 inside QUIC. Each side's Ed25519 key is derived from the existing pre-shared key (HKDF-SHA256, one label per
  side) and each side accepts exactly the other's key. No certificates to install, no CA, no session tickets, no 0-RTT.
- The tunnel handshake (HMAC over nonces, version, cache epoch) runs unchanged inside each stream.
- On QUIC the per-message MAC is left out: TLS authenticates the same bytes with the same trust root. On TCP it stays.
- The pre-shared key must be random (for example `openssl rand -hex 32`): whoever can reach the UDP port sees the
  origin's public key and could test guesses against it.
- Bind `quic_listen` to the WireGuard address. No public port is needed.

### Fallback and failure

- A new session tries QUIC for `quic_timeout` (3 s). If QUIC does not get through it uses TCP, and so do all later
  sessions without waiting, while a background check (1 s, doubling to 30 s) looks for QUIC to come back.
  A session the origin *refuses* (wrong key, connection limit) is not retried over TCP.
- When QUIC works again, new sessions use it; sessions running on TCP stay there until the player leaves.
- Running sessions never move between transports. If their connection dies the player is disconnected and rejoins.
- UDP blocked under running sessions (a firewall change, say): when nothing the gateway sent has been acknowledged for 5 s although TCP to the
  origin connects, and 5 more seconds bring nothing, the gateway closes the connection. A block of only one direction counts too. The players rejoin over TCP. If TCP is dead too it is an outage of the
  line, and the sessions are kept.
- One connection per player: a lost connection ends one session. Shared: it ends all sessions on it.
- A peer that vanishes is noticed after `idle_timeout` (90 s: F9A8 showed shorter values lose sessions in a 35 to 60 s
  outage). A process that stops tells its peers at once.
  After a crash (`kill -9`) the origin started in its place answers the old connections with a stateless reset (key derived from
  the pre-shared key), so the players are disconnected and can rejoin at once; the gateway sends a 40-byte datagram per second and connection to provoke it. If no origin comes back, sessions end by `idle_timeout`
  or by the player's own 30 s limit.
- A player who does not read fills only their own 1 MiB stream window.

### Compatibility

`transport: tcp` is the default and the old protocol. The origin always serves TCP; `quic_listen` adds QUIC.
Against v1.1.0-rc1 (NextGen) the ends can be updated and rolled back in any order. Against v1.0.0-rc1 the **origin must be
updated first and rolled back last**: the RC1 origin refuses a newer gateway, unless that gateway has `max_version: 2`.
Tested with the real binaries of both tags in all four combinations. Configuration files without the new keys load unchanged.
The cache and `known.fcsk` formats are unchanged.

## Settings (specification)

| Side | Key | Values | Default | Meaning |
|---|---|---|---|---|
| gateway | `transport` | `tcp`, `quic` | `tcp` | transport to the origin |
| gateway | `quic_addr` | host:port | `origin_addr` | the origin's `quic_listen` (UDP) |
| gateway | `quic_connections` | 0, 1, 2, ... | 1 | n: all players share n; 0: one per player. Only with `transport: quic` |
| gateway | `control_stream` | bool | true | Keep Alives on their own stream. Only with `transport: quic` |
| gateway | `tcp_fallback` | bool | true | TCP to `origin_addr` while QUIC does not get through |
| gateway | `quic_timeout` | duration | 3s | how long a session tries QUIC first |
| origin | `quic_listen` | host:port | empty (off) | UDP address; `listen` (TCP) is always served as well |
| both | `congestion` | `bbr`, `reno` | `bbr` | controller for what that side sends over QUIC |
| both | `idle_timeout`, `max_conns` | | 90s, 64 | as for TCP. `max_conns` also limits the streams of a shared connection: keep both sides equal |

Rules: unknown keys, other values and `quic_connections` / `control_stream` without `transport: quic` are errors at start. Changes need a
restart of that process. `origin_addr` must stay a working TCP address: it is the fallback.

Recommended, complete (everything else at its default):

```
# origin                                   # gateway
origin:                                    gateway:
  listen: "10.77.0.2:17710"                  origin_addr: "10.77.0.2:17710"
  quic_listen: "10.77.0.2:17710"             transport: quic
```

`congestion: reno`, `quic_connections` other than 1 and `control_stream: false` work and are tested, but are not the supported recommendation.

## Performance against TCP, in short

Medians; conditions, ranges and number of runs in [F9A9](experiments/F9A9.md) and [F9A10](experiments/F9A10.md). TCP is the NextGen build with the kernel's CUBIC, QUIC uses BBR.

| Situation | TCP | QUIC | Where |
|---|---|---|---|
| clean, fast line (100 Mbit/s), 32 players join | 549 ms | 589 ms | lab, 3 runs |
| 1% loss, 8 players: Keep Alive p99 | 1289 ms | 52 ms | lab, 3 runs |
| 20 Mbit/s, 8 players arrive together with an empty cache: join, Keep Alive p99, wire | 7.8 s, 5.7 s, 67 MB | 1.5 s, 0.11 s, 13 MB | real WAN, 2 runs |
| 4 Mbit/s, the same with 8 to 32 players | nobody in within 30 s | everybody in 5 to 6 s | real WAN, 2 runs |
| 5 s without link, 8 players: Keep Alive p99 | 16.5 s | 8.4 s | real WAN, 2 runs |
| origin crash, 32 players: away | 9.0 s | 4.5 s | lab, 3 runs |
| gateway crash, 32 players: away | 3.2 s | 3.5 s | lab, 3 runs |
| CPU of both ends, 32 players | 10.1 s in 14 s | 13.8 s in 14 s | lab, 3 runs |

QUIC pays on lossy or narrow lines and when players arrive together. On a clean fast line with a warm cache it brings nothing and costs CPU: staying on TCP is a sound choice there.

## Monitoring

`kill -USR1` writes a `stats dump` line to the log of either process.

| Item | Side | Healthy | Act when |
|---|---|---|---|
| `Corrupt`, `DeltaFails` | gateway | 0 | any increase: roll back (`DeltaFails` alone, right after updating one side: see "Build") |
| `RefMisses` / `Wants` | gateway / origin | flat after warm-up | rising fast |
| `QuicSessions` | gateway | grows with joins | does not grow: QUIC is not used |
| `TcpFallbacks` | gateway | 0 | above 0: UDP does not get through; players play on, over TCP |
| `QuicOutages`, `QuicDialErrors` | gateway | 0 | each `QuicOutages` is a switch to TCP; look for "UDP is blocked" in the log |
| `QuicDials`, `QuicConns` | gateway, origin | 1 per start of either process | rising: the shared connection breaks, all players rejoin each time |
| `QuicActive` | origin | 1 with the shared connection while somebody plays | more, for longer than `idle_timeout` |
| CPU | both | about twice TCP on the gateway | a core above 50%, or CFS throttling of the origin Pod |
| memory | both | gateway below 120 MiB, origin below 165 MiB with 32 players (about 200 for a while when all rejoin at once) | above, or growing for hours |
| free memory of the VPS | - | above 200 MiB | below 100 MiB: roll back |
| UDP receive drops (`nstat -az UdpRcvbufErrors`) | both hosts | flat | rising |
| player reports: time-outs, rejoins of everybody at once | - | none | compare with `QuicDials` |

## Known issues

- Shared connection: if it is lost, all players on it reconnect at once. `quic_connections: 0` avoids that and gives up the better
  behaviour on narrow lines.
- After an outage of some seconds the session continues only when QUIC's backed-off retransmission timer fires, up to about 3 s after the link is back.
  TCP is no better (real line, 5 s outage: gap 10 s against 6 s).
- Chat and chunks share one ordered stream. On a full line chat waits; only Keep Alives overtake.
- 1.4 times the CPU of TCP for both ends together in the lab, twice on the gateway on the real VPS (4% against 2% of a core with 4 players; 21% with 32), and up to 114 MiB (gateway) and 161 MiB (origin) with 32 players on a bad line, about 200 at the origin when all rejoin at once.
- If the gateway is killed, Paper keeps its players until its own 30 s Keep Alive limit. One who rejoins earlier replaces the old session.
- If the origin is gone and nothing answers in its place, players hang until their client gives up (30 s).
- UDP blocked while players are on: they stand still for 10 to 12 s before they are disconnected and can rejoin over TCP (away 9 to 16 s in all, 8 to 32 players, lab and real WAN).
- `apernet/quic-go` is a fork without tagged releases, see "Dependencies".
- `known_max` entries on the origin are kept after the gateway evicted the object (up to 36 MiB; each costs one WANT when used). Older versions too.
- `cache.max_bytes` of 32 MiB or less is refused with the default 8 MiB object limit (older versions too).

## Dependencies

| Module | Licence | Why |
|---|---|---|
| `github.com/apernet/quic-go` v0.67.1-0.20261224231705-6f76cf5b5d74 | MIT | QUIC with replaceable congestion control; fork of `quic-go/quic-go` by the Hysteria authors |
| `internal/bbr` (copied from Hysteria 2, which ported it from Chromium) | MIT and BSD-3-Clause, `internal/bbr/LICENSE*` | BBR |
| `github.com/refraction-networking/utls` (through the fork) | BSD-3-Clause | linked, not used: only for the fork's browser imitation, which FCN-S does not switch on |

HTTP/3 (`http3`) is not imported, so advisories against it do not apply.

Update policy:

1. Monthly, and at once when an advisory for quic-go, Go's `crypto/tls` or `golang.org/x/crypto` appears: run
   `go run golang.org/x/vuln/cmd/govulncheck@latest ./...`. Nothing it reports as *called* may be released. The scanner knows the
   fork only by its own name, so also compare with the advisories of `quic-go/quic-go` by hand.
2. Take the revision Hysteria itself uses (its `go.mod`), not the newest branch of the fork: somebody else has run it.
3. Update it alone, in its own commit. Then: full tests with and without `libdeflate`, `-race` on `internal/transport` and `internal/relay`,
   `benchmarks/f9a9/bench.py` old against new build (`normal`, `loss1`, `bwdrop`, `outage`, `orkill`), `benchmarks/f9a10/rollout.py`.
4. If the fork falls behind an advisory by more than two weeks: `transport: tcp` until it is fixed. Upstream quic-go with
   `congestion: reno` would be the way out if the fork were abandoned (losing BBR); not built or tested.

## Build

Releases contain static linux/amd64 and linux/arm64 binaries with libdeflate inside; nothing has to be installed ([RELEASING.md](RELEASING.md)). The same by hand:

```
apt-get install libdeflate-dev
CGO_ENABLED=1 go build -tags "libdeflate netgo osusergo" -trimpath \
  -ldflags "-linkmode external -extldflags -static" ./cmd/fcns-origin ./cmd/fcns-gateway
go test ./... && go test -tags libdeflate ./...
```

Without the tag (`CGO_ENABLED=0 go build ./cmd/...`) everything works except packet-level deltas: a changed chunk costs far more. **Use the same kind of build on both sides.** A gateway
without libdeflate cannot rebuild the deltas of an origin that has it: each is sent again in full and counted in `DeltaFails` and `Wants`. The players' data stays right.

## Introducing it: staged plan from TCP to QUIC

Every stage needs the owner's approval, a quiet hour and a note to the players: each restart disconnects the Java players once.
Bedrock players do not pass through FCN-S (Geyser runs at home, on the other side of WireGuard) and are not affected by any stage.

| Stage | Change | Stay at least | Go on when |
|---|---|---|---|
| 0 | keep binaries and configuration files as `*.pre-quic`; note `Corrupt`, `Wants`, `Refs`, CPU, memory | - | copies compared by checksum |
| 1 | **origin**: new binary, unchanged configuration | 1 hour | players rejoin, counters healthy |
| 2 | **gateway**: new binary, unchanged configuration (`transport: tcp`) | 1 day | `Corrupt` and `DeltaFails` 0, memory flat |
| 3 | **origin**: `quic_listen` on the WireGuard address; its UDP port reachable *inside WireGuard only* (Kubernetes: a UDP port on the existing private Service) | 1 hour | still TCP, nothing changed for players |
| 4 | **gateway**: `transport: quic`; the owner joins first, once with Java and once with Bedrock | 1 day with few players | `QuicSessions` grows, `TcpFallbacks` 0, no mass rejoins |
| 5 | stay on QUIC through busy evenings | 1 week | monitoring table healthy |
| 6 | keep the TCP path: it is the fallback | always | - |

Do not swap stages 1 and 2 when coming from v1.0.0-rc1 (see Compatibility). Raise the CPU limit of the origin before stage 4 if it is
500m: QUIC needs more than TCP. The whole sequence and the way back were run with the real builds: `benchmarks/f9a10/rollout.py`.

## Rolling back

- **From QUIC to TCP** (first choice, one restart): `transport: tcp` on the gateway, remove `quic_connections` and `control_stream` if they were
  set, restart the gateway. Nothing on the origin needs to change.
- **To the previous build**: gateway first, then the origin (RC1 requires this order). Put back the binary *and* its `*.pre-quic` configuration:
  older builds refuse unknown keys.
- Cache and known set stay valid either way.
- Triggers: `Corrupt` or `DeltaFails` above 0, players cannot join, everybody rejoins more than once an hour, VPS memory below 100 MiB,
  `TcpFallbacks` rising without an explanation.
