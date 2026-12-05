# I8C2: index snapshots and the large-cache benchmark (results)

**Synthetic benchmark: no Minecraft connection.** Mac only (Apple M1, 8
CPUs, 16 GiB, APFS, go1.27.4); no VPS run in this task. Data: log-normal
object sizes (median 4.8 KB, mean ~5.7 KB), pseudo-random content,
generated on demand from the object index (`cmd/fcns-bigbench`), so the
benchmark never holds the data in memory and the RSS is the store's.
3 repetitions per size; median (min–max). Raw data:
`results/large-{64MiB,256MiB,1GiB}-20261205-*/`.

2 GiB was not run: the script requires free disk of 10 GiB + 1.2 x data
(12.4 GiB) and the Mac had 11.9 GiB.

## Index restore: snapshot vs full scan (the old method)

| | 64 MiB (11.6k objects) | 256 MiB (46.7k) | 1 GiB (186.9k) |
|---|---|---|---|
| open from the snapshot | **1.3 ms** (1.3–1.3) | **3.8 ms** (3.8–4.1) | **12.9 ms** (12.7–13.1) |
| open by full scan | 16.6 ms (16.1–17.4) | 62.8 ms (61.7–65.2) | 950 ms (470–1,090) |
| segment data read while opening: snapshot / scan | 0 / 64.6 MiB | 0 / 258.3 MiB | 0 / 1,033 MiB |
| RSS after open: snapshot / scan | 8.2 / 10.2 MiB | 10.5 / 13.6 MiB | 19.8 / 28.5 MiB |
| RSS added by the open itself: snapshot / scan | — | — | 14.2 / 23.0 MiB |
| Go heap after open | 1.1 MiB | 2.3 MiB | 7.4 MiB |

Both opens see the page cache as the previous phase left it (macOS cannot
drop it without root). The full scan's time is therefore mostly memory
bandwidth plus CRC; on the VPS's disk it was 4 s per GiB cold (B6S2).

## Cost of the snapshot

| | 1 GiB |
|---|---|
| snapshot file | 5.0 MiB (28 bytes per object + 28 per segment + 32) |
| snapshots written while filling 1 GiB (one per seal, at most one a minute, plus Close) | 2, 5.3 MiB in total = **0.5% of the data written** |
| Close (fsync of the active segment, snapshot write, fsync, rename, directory fsync) | 20.9 ms (18.3–31.1) |
| writer memory | streams through a 1 MiB buffer; no copy of the index |

With `snapshot_interval` = 1 minute the extra writes are bounded by one
snapshot per minute (e.g. 2 GiB / 4.41 KB objects -> ~13 MiB per snapshot,
at most ~13 MiB/min) and only when segments are being sealed.

## Reads, verification, capacity (1 GiB)

| phase | result |
|---|---|
| Put (fill) | 84,762 objects/s (68,754–91,229); p50/p95/p99 8.0/14.9/23.5 µs |
| random Get right after a snapshot open | 25,434 objects/s; p50/p95/p99 6.7/110/136 µs — **partly from the SSD**: after writing 1 GiB, macOS had not kept all of it in the page cache, and a snapshot open reads none of it |
| random Get after a full-scan open | 183,442 objects/s; 4.4/10.4/19.0 µs (the scan had just pulled everything into the page cache) |
| sample check (2,000 objects regenerated and compared byte for byte, per open) | 2,000/2,000 every time, both opens, all sizes |
| Verify (every object: CRC + SHA-256) | 186,909 checked, 0 removed, 1,137 MB/s |
| capacity: reopen with half the space (eviction at open), Zipf reads, miss = store again | open 56 ms, hit 96.8%, 104k objects evicted, 475 MiB used of 512 MiB |
| swap used | 0 MiB throughout |

The first row is the closest this Mac gets to cold reads (SSD p95 ~110 µs).

## Bug found and fixed while measuring

The first snapshot opens were *slower* than full scans (34 ms vs 17 ms at
64 MiB). A profile showed the time in the index table: the snapshot lists
entries in slot order, i.e. sorted by hash, and inserting sorted keys into
a linear-probing table that keeps growing builds long probe runs (11.5 ms
vs 0.8 ms for random order, 0.27 ms when the table is sized once). The
loader now reserves the table before inserting (`table.reserve`), covered
by `TestTableReserveSortedLoad`.

## Crash and corruption recovery (tests, `internal/store/snapshot_test.go`)

| test | what it checks | result |
|---|---|---|
| TestKillDuringWrites | a child process writing objects (snapshot at every seal) is killed with SIGKILL after 900+ acknowledged Puts; the reopened cache uses the snapshot, scans only the newer bytes (633 KB), returns every acknowledged object byte for byte, and has the same object count as a full scan | pass |
| TestSnapshotPlusTailAfterCrash | writes and a delete after the last snapshot, then a crash: base from the snapshot, tail scanned, the delete sticks | pass |
| TestSnapshotCorruptFallsBackToScan | one flipped byte in the snapshot: CRC fails, full scan, all data intact | pass |
| TestSnapshotOtherVersionIgnored | another format version with a valid CRC: ignored | pass |
| TestSnapshotSegmentMismatchRescanned | a segment whose first record header changed is not trusted and is rescanned; no wrong content | pass |
| TestSnapshotMissingSegmentDropped | a deleted segment's entries are dropped (misses, never errors or wrong data) | pass |
| TestSnapshotWrongOffsetsNeverReturnWrongData | a snapshot with valid CRC but wrong offsets: misses only, never wrong content | pass |
| TestPackTornTailRecovered | a torn record after the snapshot point is cut off | pass |
| TestSnapshotOnSeal, TestSnapshotDisabled, TestSnapshotUsedOnReopen | periodic writes, the off switch, a clean reopen scans nothing | pass |

All store tests pass with `-race` (2 runs).

## Recommended conditions for the next VPS run (not run; needs approval)

1. Bundle: `benchmarks/vps/build-vps.sh amd64` (now includes
   `fcns-bigbench`); on the VPS `./run-vps-bench.sh 3 256MiB large`, then,
   if the watchdog log stays clean, `./run-vps-bench.sh 3 1GiB large`.
   `large` mode reads cold (`-dropcache`: only the cache's own files) and
   keeps the existing watchdog (MemAvailable, swap growth, RSS, disk, load).
2. Expected footprint (from the Mac numbers): RSS about 10 MiB (256 MiB) to
   20–35 MiB (1 GiB); disk about 1.1 x data plus a 5 MiB snapshot per GiB;
   the VPS has 23 GB free, so 1 GiB is well inside the 2.5 x + 5 GiB rule.
3. What to look at: cold random-read p50/p95/p99 with a cache larger than
   the 462 MiB of RAM (1 GiB), snapshot open vs full scan on the virtual
   disk (B6S2 measured ~4 s/GiB for the scan), swap growth during the
   1 GiB write.
4. Not before the 256 MiB run is clean; 2 GiB only after 1 GiB.
