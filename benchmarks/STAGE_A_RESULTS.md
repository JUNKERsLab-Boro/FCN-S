# B6S2 Stage A: local cache benchmark (results)

**Synthetic benchmark: no Minecraft connection.** It measures the cache
alone; it says nothing about how much home upload FCN-S saves (that needs
Stage C, which is not possible yet). Storage speed must not be read as a
traffic reduction.

- Host: Apple M1, 8 CPUs, 16 GiB RAM, macOS (Darwin 25.6.0), APFS, go1.27.4.
- Data: 256 MiB, 60,877 objects, mean 4.4 KB, made from real server->client
  packets of 512+ bytes (mostly compressed chunk packets) recorded in FCN's
  test world, each made unique.
- 3 repetitions x {pack, files} x {RAM cache 16 MiB, off}; the order of the
  combinations rotates between repetitions. Each combination runs in its own
  process; `get_restarted` runs in a second, fresh process that only holds
  the keys (so its RSS is the store's).
- **Page cache: warm in every read phase.** macOS cannot drop the page cache
  without root, so "after restart" means a new process, not cold disk reads.
  Cold reads are prepared for Linux (`-dropcache`, Stage B).
- Free disk during the run: 12.99 -> 12.73 GiB (start condition 10 GiB);
  peak working data 0.56 GiB, removed afterwards.

Raw data: `stage-a-20261205-203934/` (raw.jsonl, log.txt, env.txt,
summary.md). An earlier full run (`stage-a-20261205-203438-run1/`) kept only
its summary: its raw file was deleted by mistake before the rerun, and its
`get_restarted` RSS was wrong (that process rebuilt the test data). Its other
values agree with the rerun (below).

## Main results (median of 3; range min–max)

| phase | pack, RAM 16 MiB | pack, RAM off | files, RAM 16 MiB | files, RAM off |
|---|---|---|---|---|
| Get on an empty cache (all misses) | 12.4 M ops/s | 12.0 M ops/s | 12.0 M ops/s | 11.6 M ops/s |
| Put into an empty cache | 82,511 (79,502–109,452) ops/s, 364 MB/s; p50/p95/p99 8.2/11.9/16.1 µs; CPU 0.57 s | 116,010 (87,782–119,617), 511 MB/s; 7.5/10.6/14.2 µs; 0.49 s | 5,819 (5,774–5,832), 26 MB/s; 144/200/256 µs; 8.97 s | 5,901 (5,879–5,917), 26 MB/s; 142/195/261 µs; 8.80 s |
| Get, warm (same process, uniform random) | 216,965 ops/s; 4.4/7.0/9.4 µs | 221,114; 4.2/7.0/9.7 µs | 36,948 (16,023–39,385); 26.6/33.2/40.6 µs | 37,645 (11,481–39,490); 25.9/30.0/36.8 µs |
| Close + open in the same process | 62 ms | 62 ms | 278 ms | 272 ms |
| Get after a process restart | 232,261 ops/s; 4.1/6.1/8.7 µs | 239,966; 3.9/5.8/8.5 µs | 37,509; 26.0/29.8/36.3 µs | 37,987; 25.6/29.4/35.7 µs |
| open after a process restart | 63 ms | 63 ms | 274 ms | 271 ms |
| **RSS of a restarted process** (keys only, no test data) | **59 MiB** (59.1–59.4) | **23 MiB** (22.6–24.2) | 75 MiB (74.2–74.8) | 43 MiB (42.5–44.5) |
| Go heap after restart + reads | 23.7 MiB | 4.7 MiB | 31.3 MiB | 12.3 MiB |
| capacity: half fits, Zipf reads (miss = re-store) | 741,561 ops/s, hit 96.2% | 241,492, hit 96.2% | 71,254, hit 96.6% | 33,977, hit 96.6% |
| capacity: disk used (limit 128 MiB) | 120.6–121.7 MiB | same | 128.0 MiB | same |
| disk for 256 MiB of objects | 259.0 MiB allocated, 6 files | same | 378.4–379.2 MiB, ~60,900 files | same |

In the run phases (`miss_empty` .. `capacity_zipf`) the process also holds
the 256 MiB of test data, so their RSS (300–620 MiB) is the benchmark's, not
the store's; the table therefore shows RSS only for the restarted process.

## Reproducibility

| | S7C4 (one run) | run1 (3 reps) | rerun (3 reps) |
|---|---|---|---|
| pack put, RAM 16 MiB | 61,491 ops/s | 81,947 (60,185–83,113) | 82,511 (79,502–109,452) |
| pack get after restart p50 / p99 | 4.0 / 9.3 µs | 4.1 / 9.3 µs | 4.1 / 8.7 µs |
| pack open | 60 ms | 64 ms | 63 ms |
| files put | 5,113 ops/s | 5,847 | 5,819 |
| files open | 272 ms | 277 ms | 274 ms |
| hit rate at half capacity, pack / files | 96.2 / 96.6% | 96.2 / 96.6% | 96.2 / 96.6% |
| disk allocated, pack / files | 259 / 378 MiB | — | 259 / 378–379 MiB |

Reads, open times, hit rates and disk use reproduce within a few percent.
Pack Put throughput varies more (80k–120k ops/s in the rerun, no clear
order effect; S7C4's single run at 61k ops/s is below that range). The file
store's warm reads drop to 11–16k ops/s (instead of ~38k) in 2 of its 6
runs in the rerun (and once in run1); the cause was not investigated.

## Bottlenecks

- **File store**: every Put creates, writes and renames a file (~145 µs,
  8.8 CPU seconds for 61k objects), the directory walk at start takes
  ~275 ms, and small files waste 46% of disk in block rounding. Every Get
  opens a file (~25 µs). Not suitable for a 1-vCPU VPS; the pack store stays
  the default.
- **Pack store, Put (~8 µs)**: SHA-256 of the object, two CRC-32Cs, one
  `pwrite` per record and, with the RAM cache on, a copy into it. The RAM
  copy costs about 30% of Put throughput (82k vs 116k ops/s).
- **Pack store, Get (~4 µs)**: one `pread` (page cache) plus SHA-256
  verification of ~4.4 KB (~2 µs) and CRC. Turning `verify_hash` off would
  roughly halve it but give up the content check; not recommended.
- **RAM cache**: with uniform random reads over 256 MiB, 16 MiB (6%) gives
  no measurable gain and adds 36 MiB RSS (pack 59 vs 23 MiB). With skewed
  (Zipf) reads it triples the pack store's throughput (742k vs 241k ops/s)
  at the same hit rate. Minecraft access is skewed (spawn, bases), so it is
  probably worth keeping, but on a ~512 MB VPS 4–8 MiB may be the better
  trade; this needs Stage B/C data.
- **Index restore**: 63 ms and ~10 MiB of RSS growth for 61k objects
  (includes the 1 MiB read buffer and runtime growth). For the 2 GiB default
  (~490k objects of this size) expect roughly 0.5 s and ~20 MiB (estimate,
  not measured).
- Not measured here and likely to matter on the VPS: cold reads from the
  virtual disk (954 random 4 KiB IOPS measured earlier, median 0.64 ms,
  worst 2.3 s), i.e. a few hundred µs to ms per missed chunk instead of
  4 µs, and CPU contention with the other services on one vCPU.

## What to improve next

1. Stage B on the VPS (prepared, needs approval) to measure cold reads, the
   1-vCPU cost and RSS next to the other services.
2. Make the RAM-cache copy optional per object class, or size it from the
   VPS measurement.
3. Batch Puts (one `pwrite` for several records) and an asynchronous hash
   check on reads if Stage B shows CPU limits.
4. Stage C needs the origin/gateway implementation first.
