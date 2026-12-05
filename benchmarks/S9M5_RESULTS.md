# S9M5: Minecraft measurements (Raw, FCN v4, FCN-S)

Paper 1.21.11 behind Velocity, protocol 774, one bot at view distance 8,
home uplink limited to 1 Mbps (shaper), same world, same Paper settings.
FCN v4 = FCN `f4r7-fixes` 005a0b1. FCN-S = `s8f4-relay` 5fff50b (wire v2).
Mac (Apple M1), loopback, no VPS. Run id `s9m5d`, plan `fcnsbase`.

**Samples: 2 complete runs per mode, not 3.** The third round was stopped by
the safety monitor (load average 15.3 > 14, during the Raw run of round 3).
It was not retried. Two samples are too few for a meaningful P95; the
tables show both values. A separate single FCN-S run (`s9m5c-fcns`, F1-F5,
before the comparison) agrees with them (revisit 62-64 KB, 0 wants).

"Home uplink" = server-to-player bytes crossing the limited link
(the tunnel for FCN-S/v4).

## Bytes over the home uplink (run 1 / run 2)

| step | Raw | FCN v4 | FCN-S |
|---|---:|---:|---:|
| F1 first join | 2,299,434 / 2,299,428 | 2,300,886 / 2,299,703 | 2,326,816 / 2,325,209 |
| F2 re-login | 2,298,946 / 2,298,939 | 10,646 / 4,688 | 74,303 / 92,431 |
| F3a new area | 2,857,446 / 2,858,184 | 2,826,677 / 2,827,407 | 2,888,500 / 2,892,156 |
| F3b revisit | 2,263,765 / 2,263,742 | 23,966 / 12,638 | 52,791 / 53,761 |
| F4 re-login after gateway restart | 2,300,166 / 2,300,200 | 2,300,847 / 2,299,836 | 69,344 / 62,519 |
| F5 re-login after both restart | 2,300,201 / 2,300,259 | 2,300,871 / 2,299,831 | 63,806 / 68,263 |

## Time until the last chunk arrived (ms, run 1 / run 2)

| step | Raw | FCN v4 | FCN-S |
|---|---:|---:|---:|
| F1 | 18,802 / 18,805 | 19,062 / 19,642 | 20,029 / 19,024 |
| F2 | 18,572 / 18,588 | 6,714 / 6,578 | 6,808 / 6,803 |
| F3a | 22,760 / 22,719 | 22,828 / 22,742 | 22,978 / 22,925 |
| F3b | 18,184 / 18,185 | 5,592 / 5,524 | 5,574 / 5,575 |
| F4 | 18,604 / 18,539 | 18,584 / 18,599 | 6,772 / 6,791 |
| F5 | 18,563 / 18,584 | 18,577 / 18,594 | 6,724 / 6,738 |

Login time (ms) was 120-1,240 for all three, no systematic difference.

## Chat round trips while chunks load (ms, 15 per step, 2 runs pooled = 30)

| step | Raw med / p95 / max | FCN v4 | FCN-S |
|---|---|---|---|
| F3a new area | 3 / 3,472 / 14,326 | 2 / 4,466 / 13,536 | 4 / 3,007 / 14,899 |
| F3b revisit | 2 / 4,841 / 8,516 | 2 / 4 / 9 | 3 / 7 / 11 |
| F4 | 3 / 4,709 / 9,732 | 4 / 4,599 / 9,787 | 3 / 4 / 13 |
| F5 | 3 / 4,492 / 9,981 | 3 / 4,690 / 9,748 | 3 / 6 / 10 |

Chat stalls of several seconds appear in every mode whenever 2.3-2.9 MB
have to cross the 1 Mbps link (cold loads): the packets queue behind chunk
data. This is the link, not the relay. FCN-S neither adds to it nor removes
it; when the cache removes the chunk traffic (F3b, F4, F5) chat stays at
single-digit milliseconds.

## Non-chunk Minecraft packets (FCN-S origin counters, run 1)

| step | all server bytes | non-chunk bytes | share of all server bytes | share of FCN-S link bytes |
|---|---:|---:|---:|---:|
| F1 | 2,300,584 | 44,732 | 1.9 % | 1.9 % |
| F2 | 2,299,689 | 43,807 | 1.9 % | 59 % of 74,233 |
| F3a | 2,857,739 | 38,224 | 1.3 % | 1.3 % |
| F3b | 2,263,186 | 7,372 | 0.3 % | 14 % of 52,791 |
| F4 | 2,300,800 | 44,973 | 2.0 % | 65 % of 69,274 |
| F5 | 2,300,794 | 44,967 | 2.0 % | 70 % of 63,736 |

This is what limits FCN-S on a revisit: about 44 KB per login of
configuration data (registry, tags), identical every time, is sent again
because FCN-S never caches login or configuration state packets (a design
rule, see docs/V4_ISSUES_AUDIT.md). FCN v4 re-sends only 5-11 KB for the
same re-login. FCN-S wants and corrupt objects: 0 in every step.

## CPU and RAM (process totals over the 6 steps, Mac)

| | FCN v4 | FCN-S |
|---|---:|---:|
| gateway CPU | 2.46 / 2.54 s | 1.46 / 1.56 s |
| origin CPU | 0.23 / 0.25 s | 0.58 / 0.60 s |
| gateway max RSS | 15 / 14 MiB | 16 / 15 MiB |
| origin max RSS | 15 / 13 MiB | 11 / 11 MiB |

One player, 2.3 MB per login; these figures say nothing about many players
or a 512 MB VPS.

## What this shows and does not show

- Works: real login, movement, chat, revisit, restart of the gateway only
  and of both processes, with Velocity and Paper. No errors or warnings in
  the FCN-S logs.
- Cache survives restarts (FCN-S 63-69 KB after restart vs 2.3 MB for v4
  and Raw, -97 %); v4 is smaller than FCN-S only while nothing restarts.
- Chunk load time and chat latency equal v4 where both have a cache, and
  equal Raw where neither has.
- Not measured: VPS, real WAN latency, several players, long sessions,
  third repetition, home uplink CPU of Paper itself under load.
