# Stage B: cache benchmark on the VPS

**Status: run once with approval on 2026-12-05 (64 MiB, 3 repetitions);
results in [../STAGE_B_RESULTS.md](../STAGE_B_RESULTS.md).** Every new run
on the VPS needs the owner's approval first.

What it measures (synthetic, no Minecraft): the same phases as Stage A on the
VPS's ext4 disk and single vCPU, plus `get_restarted` with the cache's own
files dropped from the page cache (`posix_fadvise`), i.e. real disk reads.
Default data: 64 MiB (the benchmark keeps its test data in memory; 256 MiB
would not fit next to the other services in ~512 MB of RAM).

## Steps (each needs approval)

1. On the Mac: `benchmarks/vps/build-vps.sh amd64` (or `arm64`; check
   `uname -m` on the VPS). This builds `dist/vps-bench-<arch>/`.
2. Copy that directory to the VPS user's home over the existing
   WireGuard/SSH access, e.g. `scp -r dist/vps-bench-amd64 vps:fcns-vps-bench`.
   Check `SHA256SUMS` on the VPS (`sha256sum -c SHA256SUMS`).
3. On the VPS, as an unprivileged user: `cd ~/fcns-vps-bench && ./run-vps-bench.sh 3 64MiB`.
4. Copy back `results/vps-*/` (raw.jsonl, summary.md, env.txt,
   watchdog.log, log.txt), then remove `~/fcns-vps-bench` on the VPS.

## Safety built into the script

- Refuses to start unless: free disk >= 2.5 x data + 5 GiB,
  MemAvailable >= 256 MiB, load average < 0.8 x CPUs, no other fcns-bench.
- Runs with `nice 15`, idle I/O class, `GOMEMLIMIT=160MiB`; under
  `systemd-run --user --scope` with `MemoryMax=256M`, `CPUQuota=70%` when the
  user manager is available.
- A watchdog (every second, logged to `watchdog.log`) stops the benchmark's
  own process group if MemAvailable < 128 MiB, swap use grows by more than
  64 MiB, the benchmark's RSS > 240 MiB, free disk < 5 GiB, or the load
  average stays above 2 x CPUs for 10 s. CPU steal time is logged.
- Work data stays in `./work-<time>/` (marked) and is removed on exit; the
  cache phases never write outside it.
- Expected peak disk: about 2.5 x data (main cache, capacity test, kept cache).
