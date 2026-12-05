# Stage A, first full run (2026-12-05T11:34:38Z) — summary only

The raw JSON lines of this run were deleted by mistake before the rerun; this
table is the summary.md the run printed (copied from the console output).
Its RSS column for get_restarted is wrong (that process rebuilt the 256 MiB
test data to recompute keys; fixed in the rerun, which reads a keys file).
Other columns are valid. Host: Apple M1, 8 CPUs, 16 GiB, macOS (Darwin 25.6.0),
go1.27.4, data 256 MiB from dump-s2c-t256.bin templates, page cache warm.

| store | RAM cache | phase | n | ops/s median (min–max) | MB/s | p50 µs | p95 µs | p99 µs (max of runs) | CPU s | hit | RSS MiB | heap MiB | open ms |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| pack | 16 MiB | miss_empty | 3 | 12128143 (11219844–12362777) | — | 0.0 | 0.1 | 0.2 (0.2) | 0.01 | 0.0% | 308 | 282.4 | — |
| pack | 16 MiB | put_empty | 3 | 81947 (60185–83113) | 361 | 8.4 | 12.8 | 18.2 (42.5) | 0.58 | 100.0% | 612 | 321.2 | — |
| pack | 16 MiB | get_warm | 3 | 213837 (210639–214845) | 941 | 4.4 | 7.2 | 10.2 (10.7) | 0.29 | 100.0% | 612 | 305.4 | — |
| pack | 16 MiB | get_reopened | 3 | 215628 (215323–217856) | 949 | 4.3 | 7.0 | 10.5 (10.6) | 0.29 | 100.0% | 617 | 305.0 | 63 |
| pack | 16 MiB | capacity_zipf | 3 | 728733 (646927–743622) | — | 0.2 | 5.8 | 9.8 (10.8) | 0.17 | 96.2% | 617 | 34.8 | — |
| pack | 16 MiB | get_restarted | 3 | 226252 (223493–227690) | 998 | 4.1 | 6.3 | 9.3 (9.6) | 0.28 | 100.0% | 307 | 23.8 | 64 |
| pack | off | miss_empty | 3 | 12378363 (12212546–12500056) | — | 0.0 | 0.1 | 0.2 (0.2) | 0.01 | 0.0% | 308 | 282.3 | — |
| pack | off | put_empty | 3 | 104792 (92721–116536) | 461 | 7.3 | 10.6 | 15.2 (17.0) | 0.49 | 100.0% | 572 | 286.3 | — |
| pack | off | get_warm | 3 | 221108 (220812–222676) | 974 | 4.2 | 7.0 | 9.9 (10.0) | 0.28 | 100.0% | 581 | 286.3 | — |
| pack | off | get_reopened | 3 | 222583 (221873–225699) | 980 | 4.2 | 6.9 | 10.0 (10.1) | 0.28 | 100.0% | 582 | 285.9 | 64 |
| pack | off | capacity_zipf | 3 | 239454 (228368–244704) | — | 3.6 | 6.5 | 10.4 (10.5) | 0.51 | 96.2% | 582 | 2.8 | — |
| pack | off | get_restarted | 3 | 237870 (233037–239737) | 1047 | 3.9 | 5.9 | 8.8 (9.0) | 0.27 | 100.0% | 308 | 4.7 | 64 |
| files | 16 MiB | miss_empty | 3 | 12008186 (11961762–12061718) | — | 0.0 | 0.1 | 0.2 (0.2) | 0.01 | 0.0% | 308 | 282.3 | — |
| files | 16 MiB | put_empty | 3 | 5847 (5597–5898) | 26 | 142.0 | 197.6 | 253.0 (342.1) | 8.88 | 100.0% | 574 | 315.9 | — |
| files | 16 MiB | get_warm | 3 | 27908 (10155–38649) | 123 | 27.1 | 107.0 | 128.2 (142.8) | 1.76 | 100.0% | 615 | 315.8 | — |
| files | 16 MiB | get_reopened | 3 | 37658 (14464–41780) | 166 | 25.8 | 31.8 | 46.5 (151.0) | 1.64 | 100.0% | 615 | 315.1 | 277 |
| files | 16 MiB | capacity_zipf | 3 | 77602 (74311–79192) | — | 0.2 | 37.7 | 212.2 (215.9) | 1.40 | 96.6% | 618 | 37.8 | — |
| files | 16 MiB | get_restarted | 3 | 37450 (15163–37525) | 165 | 26.0 | 30.0 | 36.7 (145.0) | 1.71 | 100.0% | 308 | 31.5 | 277 |
| files | off | miss_empty | 3 | 11883561 (11365376–12004033) | — | 0.0 | 0.1 | 0.2 (0.2) | 0.01 | 0.0% | 308 | 282.3 | — |
| files | off | put_empty | 3 | 5862 (5830–5948) | 26 | 142.7 | 194.4 | 249.9 (252.3) | 8.87 | 100.0% | 412 | 297.0 | — |
| files | off | get_warm | 3 | 39598 (32784–40066) | 174 | 25.5 | 29.5 | 36.3 (128.0) | 1.56 | 100.0% | 578 | 296.9 | — |
| files | off | get_reopened | 3 | 41088 (39128–42936) | 181 | 25.0 | 28.2 | 33.5 (34.6) | 1.51 | 100.0% | 579 | 296.4 | 275 |
| files | off | capacity_zipf | 3 | 34899 (31613–35657) | — | 19.8 | 36.5 | 201.6 (206.0) | 3.41 | 96.6% | 586 | 8.3 | — |
| files | off | get_restarted | 3 | 38099 (37414–38251) | 168 | 25.6 | 29.2 | 35.4 (36.0) | 1.75 | 100.0% | 307 | 12.4 | 276 |
