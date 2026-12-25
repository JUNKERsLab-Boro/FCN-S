# FCN-S over QUIC

Status: release candidate on the experiment branch, all tests of F9A9 passed. Not adopted, not in production.
Measurements: [experiments/F9A9.md](experiments/F9A9.md).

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
- `internal/bbr` is Hysteria 2's BBR controller (MIT, copied, see its `LICENSE`), on `apernet/quic-go`, a fork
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
- Running sessions never move between transports. If their connection dies the player is disconnected and rejoins.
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

## Settings

| Side | Key | Default | Meaning |
|---|---|---|---|
| gateway | `transport` | `tcp` | `tcp` or `quic` |
| gateway | `quic_addr` | `origin_addr` | the origin's `quic_listen` |
| gateway | `quic_connections` | 1 | n: all players share n; 0: one per player |
| gateway | `control_stream` | true | Keep Alives on their own stream |
| gateway | `tcp_fallback` | true | TCP while QUIC does not get through |
| gateway | `quic_timeout` | 3s | how long a session tries QUIC first |
| origin | `quic_listen` | empty (off) | UDP address |
| both | `congestion` | `bbr` | `bbr` or `reno`, for what that side sends |

Counters in the SIGUSR1 dump: gateway `QuicSessions`, `QuicDials`, `QuicDialErrors`, `QuicOutages`, `TcpFallbacks`,
`PrioWrites`; origin `QuicConns`, `QuicActive`.

## Known issues

- Shared connection: if it is lost, all players on it reconnect at once. `quic_connections: 0` avoids that and gives up the better
  behaviour on narrow lines.
- After an outage of some seconds the session continues only when QUIC's backed-off retransmission timer fires, up to about 3 s after the link is back.
  TCP is no better (real line, 5 s outage: gap 10 s against 6 s).
- Chat and chunks share one ordered stream. On a full line chat waits; only Keep Alives overtake.
- 1.4 times the CPU of TCP for both ends together in the lab, twice on the gateway on the real VPS (4% against 2% of a core with 4 players), and up to 107 MiB (gateway) and 155 MiB (origin) with 32 players on a bad line.
- If the gateway is killed, Paper keeps its players until its own 30 s Keep Alive limit. One who rejoins earlier replaces the old session.
- If the origin is gone and nothing answers in its place, players hang until their client gives up (30 s).
- `apernet/quic-go` is a fork without tagged releases, pinned in `go.mod`; security fixes of quic-go have to be followed by hand.
- `known_max` entries on the origin are kept after the gateway evicted the object (up to 36 MiB; each costs one WANT when used). Older versions too.
- `cache.max_bytes` of 32 MiB or less is refused with the default 8 MiB object limit (older versions too).

## Build

```
apt-get install libdeflate-dev
CGO_ENABLED=1 go build -tags "libdeflate netgo osusergo" -trimpath \
  -ldflags "-linkmode external -extldflags -static" ./cmd/fcns-origin ./cmd/fcns-gateway
go test ./... && go test -tags libdeflate ./...
```

## Introducing it (every step needs the owner's approval)

1. Keep the current binaries and configuration files (`*.pre-quic`) and note `corrupt`, `wants`, `refs`.
2. **Origin**: new binary, unchanged configuration. Restart. Java players reconnect once.
3. **Gateway**: new binary, unchanged configuration (`transport: tcp`). Restart. Same behaviour as before; watch for a day.
4. **Origin**: add `quic_listen` on the WireGuard address; its UDP port must be reachable from the gateway *inside
   WireGuard only* (in Kubernetes: a UDP port on the existing private Service). Restart. Players still use TCP.
5. **Gateway**: `transport: quic`. Restart. Check `QuicSessions` grows, `TcpFallbacks` stays 0, `corrupt` and `delta_fails` stay 0.

Do not swap steps 2 and 3 when coming from v1.0.0-rc1 (see Compatibility).

## Rolling back

- To TCP: `transport: tcp` on the gateway and restart it. Nothing on the origin needs to change.
- To the previous build: gateway first, then the origin (with RC1 this order is required). Remove the new keys from that side's configuration first:
  older builds refuse unknown keys.
- Cache and known set stay valid either way.
