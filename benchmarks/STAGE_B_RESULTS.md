# B6S2 Stage B: cache benchmark on the ConoHa VPS (results)

**Synthetic benchmark: no Minecraft connection.** Run on 2026-12-05 with
the owner's approval: SSH as the unprivileged user `main` (no root), the
bundle copied to `~/fcns-vps-bench`, run, results copied back (SHA-256
checked), then that directory removed. No service, SSH, firewall,
WireGuard or Paper setting was touched; no system-wide page-cache drop
(only the cache's own files, with `posix_fadvise`).

- VPS: Debian 13, kernel 6.12.113, 1 vCPU (Intel Xeon Icelake), 462 MiB RAM,
  2 GiB swap, ext4 on /dev/vda2 (30 GB, 23 GB free). Running alongside:
  nginx, tailscaled, fail2ban, iperf3, two Python services (muse-*).
- Before the runs: MemAvailable 299 MiB, swap used 111 MiB, load 0.02.
- Data: 64 MiB of synthetic objects (log-normal sizes, mean ~5.8 KB (11,565 objects), random
  content; the recorded Minecraft capture was not copied to the VPS). The
  Mac comparison below uses the same synthetic data (not Stage A's
  256 MiB from real packets).
- Limits: `nice 15`, idle I/O class, `GOMEMLIMIT=160MiB`, `GOGC=50`,
  `systemd-run --user --scope -p MemoryMax=256M -p CPUQuota=70%`.
  The cgroup limit also charges the page cache of the benchmark's files.
- Runs: one trial repetition (`vps-20261205-205149`), then 3 repetitions
  (`vps-20261205-205249`), each with pack/files x RAM cache 16 MiB/off.

## Health during the runs (watchdog, 1 s samples)

| | trial | 3 repetitions | stop threshold |
|---|---|---|---|
| lowest MemAvailable | 186 MiB | 190 MiB | 128 MiB |
| swap used (start -> max) | 138 -> 145 MiB | 144 -> 157 MiB | +64 MiB |
| highest load average | 0.67 | 1.19 | 2.0 for 10 s |
| highest CPU steal | 1% | 1% | (logged) |
| highest benchmark RSS | 138 MiB | 139 MiB | 240 MiB |
| stops | none | none | |

Swap used was 111 MiB before the session and 156 MiB after it (+45 MiB in
total; other processes' idle pages pushed out during the runs; they stay in
swap until used). All services were active afterwards.

## Results: VPS vs Mac, same 64 MiB synthetic data (median of 3; min–max)

`get_restarted`: a fresh process; on the VPS the cache's own files were
dropped from the page cache first (cold), on the Mac they were not (warm).

| | VPS pack, RAM off | Mac pack, RAM off | VPS files, RAM off | Mac files, RAM off |
|---|---|---|---|---|
| Put | 52,947 ops/s (47,959–54,156), 300 MB/s; p50/p95/p99 8.8/25.8/47.6 µs; CPU 0.14 s | 64,543 (50,884–84,325); 7.8/15.1/23.5 µs | 19,366 (17,844–20,435); 30.8/61.9/164 µs; CPU 0.41 s | 6,276; 145/199/249 µs |
| Get, warm | 85,386 ops/s; 7.3/18.9/31.0 µs | 181,799; 4.6/11.4/16.8 µs | 40,272; 15.2/28.7/46.9 µs | 44,733; 21.0/29.7/36.8 µs |
| open after restart | 278 ms (cold) | 16 ms (warm) | 98 ms (cold) | 56 ms (warm) |
| **Get after restart** | **80,933 ops/s; 7.0/21.0/62.5 µs** (cold files, see below) | 199,307; 4.0/10.0/21.1 µs | **1,420 ops/s; 565/1,094/3,124 µs** (cold) | 37,030; 25.7/33.0/50.0 µs |
| RSS of the restarted process | **8 MiB** | 12 MiB | 9 MiB | 14 MiB |
| capacity (half fits), Zipf | 89,137 ops/s, hit 95.1% | 200,747, hit 95.1% | 45,143, hit 95.6% | 34,281, hit 95.6% |

With the 16 MiB RAM cache on the VPS:

| | pack | files |
|---|---|---|
| Put | 39,082 ops/s (25,603–48,234) | 16,211 |
| Get, warm | 86,093 ops/s | 36,861 |
| Get after restart (cold) | 66,465 ops/s; 8.4/22.9/53.3 µs | 1,432; 583/1,025/2,683 µs |
| open after restart (cold) | 236 ms | 97 ms |
| RSS of the restarted process | 40 MiB | 34 MiB |
| capacity, Zipf | 397,138 ops/s, hit 95.1% | 166,034, hit 95.6% |

## Findings

1. **Cold reads are fast for the pack store only because 64 MiB fits in
   memory.** The file store shows the virtual disk's real latency (p50
   0.57 ms, p99 ~3 ms, matching the earlier 0.64 ms 4 KiB random-read
   median). The pack store's segment files are read with kernel readahead,
   so after a few hundred reads the whole 64 MiB is in the page cache and
   later reads are memory-speed. With the planned 2 GiB cache (larger than
   the VPS's 462 MiB of RAM) this will not hold; readahead may even waste
   I/O on random reads. **Not measured**: this needs a benchmark that does
   not keep its data in memory (the current one does, which limits the VPS
   test to small sizes).
2. **The pack store reads all data when it starts cold**: 236–278 ms for
   64 MiB (16–42 ms warm), i.e. about 4 s per GiB on this disk (estimate:
   roughly 8 s for 2 GiB). The file store only walks directories (98 ms).
3. **Memory**: a restarted pack store with 11,565 objects uses 8 MiB RSS
   without the RAM cache, 40 MiB with 16 MiB of it. Under the 160 MiB
   GOMEMLIMIT and 256 MiB cgroup limit, the RAM cache's copies make Puts
   slower and more variable (39k vs 53k ops/s) because of garbage
   collection pressure; on a 462 MiB VPS a smaller RAM cache (4–8 MiB) is
   probably the better default (to be confirmed with Minecraft traffic).
4. **CPU**: one vCPU does about half of an M1 core's work per Get (SHA-256
   verification and `pread`); 64 MiB of Puts cost 0.14 s CPU (pack). The
   file store's cold Gets cost 1.1 s CPU for 11,565 reads (syscalls).
5. **ext4 vs APFS**: small-file creation is 3x faster on the VPS's ext4
   than on the Mac's APFS (19k vs 6k Puts/s), but the file store is still
   2.7x slower than the pack store and 70x slower on cold reads.

## Improvements this suggests

1. Persist the pack index at Close (with segment sizes/checksums) so a cold
   start does not read every segment; fall back to the full scan if it does
   not match.
2. `posix_fadvise(POSIX_FADV_RANDOM)` on segment files once the cache is
   larger than RAM, and measure cold random reads at 1–2 GiB with a
   streaming benchmark (objects generated on the fly from the seed).
3. Default RAM cache 4–8 MiB on small VPSes; run the future service with
   `MemoryMax` and a `GOMEMLIMIT` well below it.
4. Stage C (Minecraft traffic, home->VPS bytes) still needs the
   origin/gateway implementation; nothing here measures traffic savings.
