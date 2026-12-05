# Stage C: Minecraft traffic comparison (plan)

**Status: not started.** FCN-S's origin/gateway (Minecraft state tracking,
references, the authenticated protocol) do not exist yet, so there is
nothing to measure. This file fixes the method so the comparison is fair
when they do. No result below is a measurement.

## What is compared

| mode | path (all through the same Velocity test proxy) |
|---|---|
| plain | Velocity -> limited link -> Paper |
| FCN v4 | Velocity -> fcn-gateway -> limited link -> fcn-origin -> Paper (FCN `v4-protocol`, RAM cache) |
| FCN-S | Velocity -> fcns-gateway (+ disk cache) -> limited link -> fcns-origin -> Paper |

Re-use FCN's B8X4 test bed (`testbed/bench/b8x4/` in the FCN repository,
read-only): the isolated Paper 1.21.11 server and world `b8x4-world` (seed
20261205), mineflayer bots, the rate limiter (`shaper.mjs`), the safety
stops and the disk guard. FCN-S needs a third backend mode there, added in
FCN-S's own copy, not in FCN.

## Measurement boundary

The primary number is **bytes sent from home to the VPS**: TCP payload
counted by the rate limiter in the origin -> gateway direction (for plain:
Paper -> Velocity). Bytes received by Minecraft clients are reported
separately and never mixed with it. TCP/IP and WireGuard headers are
estimated, not measured (as in FCN B8X4).

## Scenarios (each: same world, same bot actions, same rate, 3+ runs)

| scenario | how | FCN-S expectation to test |
|---|---|---|
| first login | new tunnel, empty caches | no gain (nothing cached) |
| re-login | same bot again | FCN v4 and FCN-S both reference |
| revisit an area | teleport away and back | both reference |
| several players, same area | 2, 4, 8 bots | both reference |
| **restart with the VPS cache kept** | restart gateway and origin processes between runs; FCN-S keeps its disk cache, FCN v4 loses its RAM cache | the case FCN-S exists for |
| cache miss | delete objects from the FCN-S cache (or a fresh cache dir) before a revisit | falls back to normal transfer; no wrong data |
| chunk update | place/break blocks, leave, come back | only changed chunks are re-sent; never stale |
| 1 Mbps and 512 kbps | rate limiter | home bytes and load time; chat RTT during load |
| player actions | chat, `/give`, block place/break round trips | FCN-S must not add delay |

## Metrics

Home->VPS bytes (per step and per second), cache hit rate (FCN-S: by
reference count and bytes), chunk load time, chat / inventory / block
round trips p50/p95/p99, CPU and RSS of each process, VPS cache disk usage,
errors and disconnects. Median, min, max over runs; first run (cold) kept
apart from warm runs.

## Prerequisites before running

- fcns-origin / fcns-gateway with the protocol of DESIGN.md section 6,
  passing unit tests including "no stale data after a chunk update" and
  "a missing object is fetched, never invented".
- Free disk on the Mac at least 15 GiB for the multi-player runs (FCN's
  high-load rule), 10 GiB for single-bot runs.
