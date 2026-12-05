#!/bin/bash
# FCN-S Stage B: cache benchmark on the VPS (Debian 13, 1 vCPU, ~512 MB RAM,
# ext4). Synthetic: no Minecraft connection. NOT RUN YET: copying this
# directory to the VPS and running it needs the owner's approval.
#
# usage (on the VPS, as an unprivileged user, from this directory):
#   ./run-vps-bench.sh [reps=3] [bytes=64MiB] [mode=small|large]
#
# small: fcns-bench (holds its test data in memory: keep bytes <= 64MiB).
# large: fcns-bigbench (streaming; phases write, open from snapshot, open by
#        full scan, verify, capacity; reads cold: only the cache's own files
#        are dropped from the page cache). Suits 256MiB-2GiB.
#
# Needs: ./fcns-bench and ./fcns-bigbench (linux binaries for this machine's
# architecture, from build-vps.sh). Writes ./results/vps-<time>/ (raw.jsonl, log.txt, env.txt,
# watchdog.log, summary.md). Work data lives in ./work-<time>/ and is removed
# at the end; nothing else is deleted.
#
# Safety:
#   - refuses to start without enough free disk (2.5 x bytes + 5 GiB),
#     enough available memory (MemAvailable >= 256 MiB) and a quiet CPU
#   - runs at low priority (nice 15, idle I/O class) with GOMEMLIMIT, and
#     under systemd-run --user --scope with MemoryMax/CPUQuota when available
#   - a watchdog checks every second and stops the benchmark (only its own
#     process group) if MemAvailable < 128 MiB, swap use grows by more than
#     64 MiB, the benchmark's RSS > 240 MiB, free disk < 5 GiB, or the load
#     average stays above 2 x CPUs for 10 s. CPU steal time is logged.
set -u
cd "$(dirname "$0")"
reps=${1:-3}
bytes=${2:-64MiB}
mode=${3:-small}
bin=./fcns-bench
big=./fcns-bigbench
case "$mode" in small | large) ;; *) echo "vps-bench: mode must be small or large" >&2; exit 2 ;; esac
stamp=$(date +%Y%m%d-%H%M%S)
out="results/vps-$stamp"
work="$PWD/work-$stamp"

die() { echo "vps-bench: $*" >&2; exit 2; }
[ -x "$bin" ] || die "missing $bin (build it with build-vps.sh for $(uname -m))"
[ "$mode" = small ] || [ -x "$big" ] || die "missing $big"
mem_avail_mib() { awk '/^MemAvailable:/ {print int($2/1024)}' /proc/meminfo; }
swap_used_mib() { awk '/^SwapTotal:/ {t=$2} /^SwapFree:/ {f=$2} END {print int((t-f)/1024)}' /proc/meminfo; }
cpu_ticks() { awk '/^cpu / {print $2+$3+$4+$5+$6+$7+$8+$9, $9}' /proc/stat; }
free_gib() { df -Pk "$1" | awk 'NR==2 {printf "%.2f", $4/1048576}'; }
to_mib() { case "$1" in *GiB) echo $((${1%GiB} * 1024)) ;; *MiB) echo "${1%MiB}" ;; *) die "bytes must end in MiB or GiB" ;; esac; }

data_mib=$(to_mib "$bytes")
need_gib=$(awk -v d="$data_mib" 'BEGIN {printf "%.2f", d*2.5/1024 + 5}')
[ "$(awk -v f="$(free_gib .)" -v n="$need_gib" 'BEGIN {print (f >= n)}')" = 1 ] || die "free disk $(free_gib .) GiB < needed $need_gib GiB"
[ "$(mem_avail_mib)" -ge 256 ] || die "MemAvailable $(mem_avail_mib) MiB < 256 MiB"
ncpu=$(nproc)
load1=$(cut -d' ' -f1 /proc/loadavg)
[ "$(awk -v l="$load1" -v n="$ncpu" 'BEGIN {print (l < 0.8*n)}')" = 1 ] || die "load average $load1 too high for $ncpu CPU(s)"
pgrep -x fcns-bench >/dev/null && die "another fcns-bench is running"
pgrep -x fcns-bigbench >/dev/null && die "another fcns-bigbench is running"

mkdir -p "$out" "$work"
touch "$work/.vps-bench-work"
cleanup() {
	[ -n "${wd:-}" ] && kill "$wd" 2>/dev/null
	[ -f "$work/.vps-bench-work" ] && rm -rf "$work"
}
trap cleanup EXIT
trap 'echo "vps-bench: interrupted" >&2; exit 130' INT TERM

{
	echo "date: $(date -u +%FT%TZ)"
	uname -srm
	grep -m1 'model name' /proc/cpuinfo || true
	echo "cpus: $ncpu"
	grep -E '^(MemTotal|MemAvailable|SwapTotal):' /proc/meminfo
	df -h . | tail -1
	findmnt -no FSTYPE,OPTIONS -T . 2>/dev/null || true
	echo "reps=$reps bytes=$bytes"
	echo "get_restarted: page cache dropped for the cache's own files (posix_fadvise); other reads may be page-cache warm"
} >"$out/env.txt"

# low priority, memory-capped runner
run_limited() {
	local cmd=(nice -n 15 ionice -c 3 env GOMEMLIMIT=160MiB GOGC=50 "$@")
	if command -v systemd-run >/dev/null && systemd-run --user --scope --quiet -p MemoryMax=256M true 2>/dev/null; then
		cmd=(systemd-run --user --scope --quiet -p MemoryMax=256M -p CPUQuota=70% "${cmd[@]}")
	fi
	setsid "${cmd[@]}" &
	local pid=$!
	wait "$pid"
}

# watchdog: stops the benchmark's process group, never anything else
watchdog() {
	local high=0 swap0 t0 st0 t1 st1
	swap0=$(swap_used_mib)
	read -r t0 st0 < <(cpu_ticks)
	while sleep 1; do
		local m d l r pids
		m=$(mem_avail_mib)
		d=$(free_gib .)
		l=$(cut -d' ' -f1 /proc/loadavg)
		pids=$(pgrep -x fcns-bench; pgrep -x fcns-bigbench)
		r=0
		for p in $pids; do r=$((r + $(awk '/^VmRSS:/ {print int($2/1024)}' /proc/$p/status 2>/dev/null || echo 0))); done
		local sw steal
		sw=$(swap_used_mib)
		read -r t1 st1 < <(cpu_ticks)
		steal=$(awk -v a="$((st1 - st0))" -v b="$((t1 - t0))" 'BEGIN {printf "%.1f", b ? 100*a/b : 0}')
		t0=$t1 st0=$st1
		echo "$(date +%T) mem_avail=${m}MiB swap_used=${sw}MiB free=${d}GiB load=$l steal=${steal}% bench_rss=${r}MiB" >>"$out/watchdog.log"
		reason=""
		[ "$m" -lt 128 ] && reason="MemAvailable $m MiB < 128 MiB"
		[ $((sw - swap0)) -gt 64 ] && reason="swap use grew by $((sw - swap0)) MiB"
		[ "$r" -gt 240 ] && reason="benchmark RSS $r MiB > 240 MiB"
		[ "$(awk -v f="$d" 'BEGIN {print (f < 5)}')" = 1 ] && reason="free disk $d GiB < 5 GiB"
		if [ "$(awk -v l="$l" -v n="$ncpu" 'BEGIN {print (l > 2*n)}')" = 1 ]; then high=$((high + 1)); else high=0; fi
		[ "$high" -ge 10 ] && reason="load average above $((2 * ncpu)) for 10 s"
		if [ -n "$reason" ]; then
			echo "$(date +%T) STOP: $reason" | tee -a "$out/watchdog.log" >&2
			for p in $pids; do kill -TERM -- "-$(ps -o pgid= -p "$p" | tr -d ' ')" 2>/dev/null; done
			touch "$out/STOPPED"
		fi
	done
}
watchdog &
wd=$!

if [ "$mode" = large ]; then
	for ((r = 1; r <= reps; r++)); do
		[ -e "$out/STOPPED" ] && { echo "vps-bench: stopped by the watchdog, see $out/watchdog.log" >&2; exit 75; }
		d="$work/large-$r"
		args=(-dir "$d" -seed "$r" -rep "$r" -label vps-large -out "$out/raw.jsonl" -reads 20000 -dropcache)
		echo "== rep $r large $bytes" >>"$out/log.txt"
		for ph in "write -bytes $bytes" "open -index snapshot" "open -index scan" "verify" "capacity"; do
			[ -e "$out/STOPPED" ] && break
			TMPDIR="$work" run_limited "$big" -phase $ph "${args[@]}" 2>>"$out/log.txt"
		done
		rm -rf "$d"
	done
	"$big" -phase summarize -in "$out/raw.jsonl" >"$out/summary.md"
	echo "results: $out"
	exit 0
fi

combos=("pack 16MiB" "pack 0" "files 16MiB" "files 0")
for ((r = 1; r <= reps; r++)); do
	for ((i = 0; i < ${#combos[@]}; i++)); do
		[ -e "$out/STOPPED" ] && { echo "vps-bench: stopped by the watchdog, see $out/watchdog.log" >&2; exit 75; }
		set -- ${combos[$(((i + r - 1) % ${#combos[@]}))]}
		store=$1 ram=$2
		dir="$work/$r-$store-$ram"
		args=(-store "$store" -ram "$ram" -bytes "$bytes" -seed "$r" -rep "$r" -label vps -out "$out/raw.jsonl")
		echo "== rep $r $store ram=$ram" >>"$out/log.txt"
		TMPDIR="$work" run_limited "$bin" -mode run -keep -dir "$dir" "${args[@]}" 2>>"$out/log.txt"
		TMPDIR="$work" run_limited "$bin" -mode reopen -dropcache -dir "$dir" "${args[@]}" 2>>"$out/log.txt"
	done
done
"$bin" -mode summarize -in "$out/raw.jsonl" >"$out/summary.md"
echo "results: $out"
