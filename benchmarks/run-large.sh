#!/bin/bash
# Large-cache benchmark (synthetic, streaming: test data is never held in
# memory). Phases run in separate processes: write, open from the snapshot,
# open by full scan, verify, capacity (half the space).
#
# usage: scripts/safe-test.sh --class full -- benchmarks/run-large.sh <bytes> [reps=1] [reads=100000] [extra fcns-bigbench flags...]
#   e.g. benchmarks/run-large.sh 1GiB 3
# On Linux add -dropcache to read cold (only the cache's own files are dropped).
#
# Refuses to start unless free disk >= 10 GiB + 1.2 x bytes. Work data lives
# under $TMPDIR (the safe-test run directory) and is removed after each
# repetition. Results: benchmarks/results/large-<bytes>-<time>/.
set -eu
cd "$(dirname "$0")/.."
bytes=${1:?usage: run-large.sh <bytes> [reps] [reads] [flags]}
reps=${2:-1}
reads=${3:-100000}
shift $(($# < 3 ? $# : 3))
extra=("$@")
if [[ "$bytes" == *GiB ]]; then
	mib=$((${bytes%GiB} * 1024))
elif [[ "$bytes" == *MiB ]]; then
	mib=${bytes%MiB}
else
	echo "run-large: bytes must end in MiB or GiB" >&2
	exit 2
fi
free_kib=$(df -Pk "${TMPDIR:-/tmp}" | awk 'NR==2 {print $4}')
need_kib=$(( (10 * 1024 + mib * 12 / 10) * 1024 ))
if [ "$free_kib" -lt "$need_kib" ]; then
	echo "run-large: free $((free_kib / 1048576)) GiB < needed $((need_kib / 1048576)) GiB (10 GiB + 1.2 x data); not started" >&2
	exit 3
fi
out="benchmarks/results/large-$bytes-$(date +%Y%m%d-%H%M%S)"
mkdir -p "$out"
go build -o bin/ ./cmd/...
{
	echo "date: $(date -u +%FT%TZ)"
	echo "host: $(uname -srm)"
	sysctl -n machdep.cpu.brand_string hw.ncpu hw.memsize 2>/dev/null || grep -m1 'model name' /proc/cpuinfo || true
	echo "go: $(go version)"
	echo "bytes=$bytes reps=$reps reads=$reads extra=${extra[*]:-}"
	echo "free disk at start: $((free_kib / 1048576)) GiB"
} >"$out/env.txt"
for ((r = 1; r <= reps; r++)); do
	work="${TMPDIR:-/tmp}/fcns-large-$r"
	args=(-dir "$work" -seed "$r" -rep "$r" -label "large-$bytes" -out "$out/raw.jsonl" -reads "$reads" ${extra[@]+"${extra[@]}"})
	scripts/check-disk.sh --class full --quiet || { echo "run-large: free disk below 10 GiB, stopping" >&2; exit 3; }
	echo "== rep $r" >>"$out/log.txt"
	bin/fcns-bigbench -phase write -bytes "$bytes" "${args[@]}" 2>>"$out/log.txt"
	bin/fcns-bigbench -phase open -index snapshot "${args[@]}" 2>>"$out/log.txt"
	bin/fcns-bigbench -phase open -index scan "${args[@]}" 2>>"$out/log.txt"
	bin/fcns-bigbench -phase verify "${args[@]}" 2>>"$out/log.txt"
	bin/fcns-bigbench -phase capacity "${args[@]}" 2>>"$out/log.txt"
	[ -f "$work/.fcns-bigbench" ] && rm -rf "$work"
done
bin/fcns-bigbench -phase summarize -in "$out/raw.jsonl" >"$out/summary.md"
cat "$out/summary.md"
echo "results: $out"
