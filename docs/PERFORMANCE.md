# How much traffic FCN-S saves

"Saved" is always `1 - bytes the origin sent to the gateway / bytes Paper sent`, from the origin's own counters (`WireOut`, `AppIn`), for whole sessions: login, entities and everything else that cannot be
cached included. It says nothing about the line between the proxy and the player. **A figure holds for its version and its conditions only.** Test bots stand still or fly a fixed route; people do not.

## Production

v1.0.0-rc1 (tunnel v2: references only, no deltas, no QUIC), real players, Gate in front, Paper 1.21.11. Read from the running origin's counters, nothing was set up for a measurement.

| Period | Saved, all traffic | Saved, chunk packets alone |
|---|---|---|
| first night, 2026-12-11 to 12 (0.55 GB from Paper) | **about 14%** | about 53% |
| 2026-12-11 to 13 (4.55 GB from Paper) | **about 5%** | about 67% |

So far below the test results below. Known reasons: about 91% of the bytes were not chunk packets (long sessions, entities), which FCN-S never caches; v1.0.0-rc1 passes clients other than 1.21.11 through untouched.
**Not explained:** two joins of one 1.21.11 player, about 12 MB each, had only about 80 chunk packets recognised and saved next to nothing. This was not reproduced in tests.
**v1.1.0-rc1 and v3 have never run in production: there is no real-player figure for them.**

## v3 (on main, not released): the release binaries with a real Paper, 2026-12-29

Paper 1.21.11, compression 256, view distance 8, a naturally generated world, one bot per build, everything in one pod: no proxy, no WAN, no other players. Binaries from CI, commit `97f82f8`.
[Script and all 81 rows](../benchmarks/f9a12). One value per run. 0 wrong objects, 0 failed deltas, 0 missing references in all runs.

| Situation | TCP | QUIC | TCP, built without libdeflate |
|---|---|---|---|
| first join, empty cache | -1.7, -1.5, -1.7% | -1.0, -1.0, -1.1% | -1.6, -1.6, -1.8% |
| joining again, world at rest | 95.7, 95.0, 95.9, 95.6, 95.8% (79.8% once, note 1) | 96.0, 94.7, 95.9, 96.1, 95.9, 96.0% | 93.9, 91.7, 94.8, 93.9, 94.5, 94.8% |
| joining again while Paper still generates the area | -1.8% | 2.8% | 6.8% |
| Paper restarted; area had been saved and loaded before | 86.1, 89.4, 88.1% (note 1) | 94.9, 95.5, 95.7% | 90.2, 91.8, 91.8% |
| Paper restarted; its first restart since the area was generated and visited | 68.6% (note 1) | 76.5% | 25.9% |
| **Paper restarted; area generated a few minutes before** | **-1.6, -1.6, -1.7%** (note 1) | **-1.0, 8.0, 5.5%** | **-1.7, 1.3, -0.1%** |
| flying into new terrain (note 2) | 44, 88, 88% | 51, 65, 70% | 40, 46, 50% |
| flying on (note 2) | 36, 26, 23% | 56, 46, 42% | 45, 48, 45% |

1. The TCP bot joined first after each restart, while Paper had just started: it got 61 to 113 of 329 chunks in its 12 seconds. The next join (79.8%) brought the rest. This is the order of the test, not TCP.
2. The bots did not fly the same way or equally far, so the columns cannot be compared with each other.

Why a restart can cost everything: Paper writes a chunk it has loaded from disk differently from one it has just generated (the block palette is renumbered). The difference is then larger than the
chunk itself (median 2.2 times in 546 captured pairs), and FCN-S sends the chunk whole. Once every chunk has been through that, restarts are cheap.

### Earlier development build, 2026-12-14

Same Paper settings, one to four bots, isolated ([NEXTGEN.md](NEXTGEN.md), section 2; how often each case was run was not written down):

| Situation | Saved then | Seen again on 2026-12-29? |
|---|---|---|
| joining again | 96.9% | nearly (95 to 96%) |
| after a Paper restart | 95.6% | **only for an area that had been loaded from disk before**; otherwise 0 to 77% |
| back and forth on one connection | 99.3 to 99.5% | not repeated |
| 65 minutes, 4 bots, one restart | 94.6% | not repeated |

## v1 in tests (tunnel v2: references only)

| Situation | Saved | Runs and place |
|---|---|---|
| first join, empty cache | **-0.4 to -1.7%** (more traffic) | several, k3s, one bot, Gate |
| later join, same chunks | 41 to 82% | same; the spread comes from chunks whose light was still changing |
| four later joins, 473 chunks each | 80.0, 84.4, 84.5, 85.6% | 4, k3s, one bot |
| first join after a Paper restart | **about 0%**, then 80.1% on the next | same |
| first join / new area, real WAN | **-1%** | 2 repetitions, bot with view distance 8, small settled world ([F2R8](../benchmarks/F2R8_RESULTS.md)) |
| later join, real WAN | 97.3% | same |
| back to an area, real WAN | 98.0 to 98.8% | same |
| 30 minutes, 3 bots walking and returning, real WAN | 85% | 1 |

## What the QUIC figures are

QUIC changes delay and behaviour on bad lines, not what is cached. Its results ([release notes](RELEASE-v3-quic.md), [F9A9](experiments/F9A9.md), [F9A10](experiments/F9A10.md)) come from generated traffic, in a
lab with an emulated line or over the real WAN, as stated in each table. It costs more CPU than TCP and joins 7% slower on a clean fast line.

## Other benchmarks

`benchmarks/results`, [Stage A](../benchmarks/STAGE_A_RESULTS.md), [Stage B](../benchmarks/STAGE_B_RESULTS.md) and [LARGE](../benchmarks/LARGE_RESULTS.md) measure the cache on its own with made-up objects. They are no traffic savings.
