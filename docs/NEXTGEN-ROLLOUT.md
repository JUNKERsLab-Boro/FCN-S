# NextGen rollout and rollback (draft, nothing here has been applied to production)

Status: written 2026-12-15 (F9D3). **This is a plan, not permission.** Every step that touches
production needs the owner's approval first. Test numbers are in [NEXTGEN.md](NEXTGEN.md).

## What changes

| Part | Change | Peer needed |
|---|---|---|
| Wire | v3 (version is bound into the handshake MAC). A v3 **origin** serves an RC1 gateway as v2. An RC1 **origin** refuses a v3 gateway unless that gateway has `max_version: 2` (measured in F9A9), so update the origin first. | none |
| Origin | previous-packet delta (`delta`), per-chunk lineage (`lineage_bytes`), short references, keep-alive priority, probe at play start. Multi-version tables (764..775). | Gateway v3 for the new features |
| Gateway | L1 slots, W-TinyLFU RAM tier, delta rebuild with libdeflate level 6, optional adaptive pacing (`downlink_auto`, **off by default**). | Origin v3 |
| On disk | `known.fcsk` and the pack store keep their format (no format change in this branch). | none |

Packet-level delta needs libdeflate level 6 to reproduce Paper's compressed bytes. Build both
binaries as static cgo binaries (the Origin image is `busybox:1.36`, the VPS is Debian 13):

```
CGO_ENABLED=1 go build -tags "libdeflate netgo osusergo" -trimpath \
  -ldflags "-linkmode external -extldflags -static" ./cmd/fcns-origin ./cmd/fcns-gateway
```

Without the tag the code still works and only uses frame-level deltas (the reduction on edited chunks is lower; that difference was not re-measured in F9D3).

## Resources to set

- Origin: **request 500m CPU, limit raised from 500m to 2** (read-only check of production on 2026-12-15: requests cpu 100m / memory 128Mi, limits cpu 500m / memory 512Mi, Pod on k3sctl, which has 18% of its CPU requested, so 500m fits). A 500m limit would also throttle bursts through the CFS quota; the tests ran with limit 2. Measured on a shared core with 6 busy loops: p99 per frame 3.6 ms with 500m vs 5.5 ms with 50m, maximum 15-21 ms down to 6-7 ms, p50 unchanged (160 us).
  **500m did not reach the target.** p99 improved to 3.6 ms but stayed above the no-contention value (about 1.0 ms), and 1000m (2.6-3.1 ms) did not close the gap either. It is a mitigation, not a fix; the remaining tail comes from sharing cores, so a dedicated core or a node with less contention is the only further lever. Memory about 50 MB RSS plus `lineage_bytes` (32 MiB by default), so the 512Mi limit is enough.
- Gateway (VPS, about 300 MiB available): RSS 24 to 58 MB over a 65-minute soak, CPU about 2%. The pacer queue is `downlink_queue` (16 MiB) per paced player and only exists when pacing is on.

## Order (each step is its own approval)

1. **Backup and baseline.** Copy `/data/bin/fcns-origin` to `fcns-origin.rc1`, `known.fcsk` to `known.fcsk.pre-nextgen`; on the VPS copy the Gateway binary to `fcns-gateway.rc1`. Record `refs/data/wants/corrupt` from both stats dumps.
2. **Origin first** (Recreate, 15-40 s of Java disconnect, not yet measured on production). A v3 Origin with the old Gateway runs v2: same behaviour as today plus the multi-version tables.
3. **Gateway second** (`systemctl restart fcns-gateway`, a few seconds of Java disconnect). Now v3 is negotiated. Check `corrupt=0`, `delta_fails=0`, `wants` not growing, `short_misses=0`.
4. **Watch 30-60 minutes**: Gateway/Origin RSS, VPS available memory above 200 MiB, Gate errors, player reports, Paper TPS.
5. **Pacing stays off.** It is enabled per connection, not globally, see "Pacing" below.

## Rollback (about the same time as the rollout)

Triggers: Origin does not start or restarts repeatedly, Gateway cannot connect, `corrupt` above 0, `delta_fails` or `wants` rising fast, players cannot join or see broken chunks, VPS available memory below 100 MiB.

1. Gateway: put `fcns-gateway.rc1` back, restart the unit.
2. Origin: put `fcns-origin.rc1` back, `kubectl -n fcns-prod rollout restart deploy/fcns-origin`.
3. `known.fcsk.pre-nextgen` is normally not needed: entries are content-addressed and a missing entry costs a WANT and a full resend, never different bytes.
4. The gateway can be rolled back alone. Before the origin goes back to RC1, roll back the gateway too or set `max_version: 2` on it: RC1 refuses v3.

Switches that do not need a rollout: `delta: false` (Origin) and removing `downlink_auto_listen` / `downlink_auto` (Gateway) are config changes plus a restart of that one process.

## Compatibility with the old version

- Old Gateway with new Origin runs as v2. New Gateway with an RC1 Origin **fails** ("peer speaks version 3, this is 2") unless the Gateway has `max_version: 2`: the check that refuses it is in the RC1 binary. (An earlier version of this document said the order was free; the relay tests only pinned new builds to v2. Corrected in F9A9 after a run with the real RC1 binaries.) So: Origin first, and roll the Gateway back before the Origin.
- `known.fcsk` and the pack store keep their format. Config files: new keys are optional (`downlink_auto_listen`, `delta`, `lineage_bytes`), old files load unchanged.
- The Java client sees the same bytes as before apart from the probe Pings that exist only when pacing is on.

## Monitoring (stats dump via SIGUSR1, and the one-minute log line)

| Item | Healthy | Act when |
|---|---|---|
| `corrupt`, `delta_fails` | 0 | any increase: roll back |
| `wants` / `ref_misses` | flat after warm-up | rising fast |
| `ProcP99us` (Gateway), Origin Proc p99 | below ~5 ms | above 10 ms for 10 minutes |
| `Probes` vs `ProbeReplies` (pacing only) | replies about equal to probes | replies far lower: client not answering, pacing falls back |
| `RateDecreases` (pacing only) | 0 on healthy lines | rising on a line that was healthy |
| Origin Pod restarts / CPU throttling | 0 / none | any restart |
| VPS available memory | above 200 MiB | below 100 MiB: roll back |
| Keep Alive gaps seen by players, Paper TPS | unchanged | player reports |


## Pacing (`downlink_auto`)

What was verified against a real Minekube Gate (v0.84.4, forwarding `none`) and a real Paper 1.21.11:

- The probe Ping (id `0x46......`) and its Pong pass through Gate unchanged in both directions (116 of 117 and 14,381 of 14,387 probes answered; the rest were in flight).
- Every other play packet reaches the client with identical bytes and in the same order; Keep Alive is the only packet that is moved forward (by design). Gate itself rewrites 3 packets per join (`clear_titles`, `server_data`, `declare_commands`), which is why the counts differ by a handful.
- On a clean line nothing is throttled (0 rate decreases).

Known cost: on a bad line the controller keeps Keep Alive timely but delivers bulk data more slowly. Measured with 13% loss: Keep Alive gap 4.7 s (off) vs 2.3 s (on), but about 36% fewer packets delivered in 90 s. So: leave it off by default, and enable it only for lines that would otherwise be kicked.

### Enabling it only where needed

`downlink_auto: false` stays the default. For selected connections, add a second listener to the Gateway:

```
gateway:
  listen: 127.0.0.1:25587            # normal, unpaced
  downlink_auto_listen: 127.0.0.1:25588   # connections here are paced with downlink_auto
```

Then point only the route that needs pacing at 25588 (a second server entry in the proxy that players with a poor line are sent to). Everything on 25587 behaves exactly as before. Covered by `TestPacedListenerOnly` (main listener: 0 probes, paced listener: probes). The proxy-side routing itself was not tested against the production proxy.

Velocity modern forwarding (Gate with `forwarding.mode: velocity`, Paper with velocity enabled) was verified in the isolated environment with the paced route; see NEXTGEN.md 8.6. Not verified: the production Gate build/config itself, and players on real consumer lines (needs the owner's test with the player concerned).

## Open items before any production step

- Production Gate version and config are unknown to this branch; the test used v0.84.4.
- Origin Pod recreation time on production has not been measured.
- Bedrock ICE disconnects are not caused by this work; see NEXTGEN.md section 8.4.

## Pacing: slow loading on lossy lines (F9E5)

On a 13% loss line the paced route keeps Keep Alive delay at about 2-3 s (unpaced 5-7 s) but the last chunk arrives about 11 s later than unpaced (48 s against 38 s in the test rig). `downlink_max_wait: 15s` on the Gateway reduces that to about 4 s at a Keep Alive worst of 3.0 s; leave it off for very slow lines. See NEXTGEN.md 8.9. The `pace trace` log line per paced connection shows backlog, queue wait and rate.
