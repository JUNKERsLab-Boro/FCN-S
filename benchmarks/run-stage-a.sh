#!/bin/bash
# Stage A: local cache benchmark (synthetic; no Minecraft connection).
#
# usage: scripts/safe-test.sh --class full -- benchmarks/run-stage-a.sh [reps] [bytes] [dump]
#
# For each repetition, every combination of store (pack, files) and RAM cache
# (16 MiB, off) runs in its own process (phases miss_empty, put_empty,
# get_warm, get_reopened, capacity_zipf), then a second, fresh process reopens
# the kept cache (get_restarted). The order of combinations rotates between
# repetitions. Results: benchmarks/results/stage-a-<time>/raw.jsonl, log.txt,
# env.txt and summary.md. Work directories live under $TMPDIR (inside the
# safe-test run directory) and are removed by the benchmark itself.
set -eu
cd "$(dirname "$0")/.."
reps=${1:-3}
bytes=${2:-256MiB}
dump=${3:-}
out="benchmarks/results/stage-a-$(date +%Y%m%d-%H%M%S)"
mkdir -p "$out"
go build -o bin/ ./cmd/...
{
	echo "date: $(date -u +%FT%TZ)"
	echo "host: $(uname -srm)"
	echo "go: $(go version)"
	sysctl -n machdep.cpu.brand_string hw.ncpu hw.memsize 2>/dev/null || true
	echo "reps=$reps bytes=$bytes dump=$(basename "${dump:-none}")"
	echo "page cache: warm (macOS cannot drop it without root); get_restarted reads may come from it"
} >"$out/env.txt"

combos=("pack 16MiB" "pack 0" "files 16MiB" "files 0")
for ((r = 1; r <= reps; r++)); do
	for ((i = 0; i < ${#combos[@]}; i++)); do
		set -- ${combos[$(((i + r - 1) % ${#combos[@]}))]}
		store=$1 ram=$2
		scripts/check-disk.sh --class full --quiet || { echo "stage-a: not enough free disk, stopping" >&2; exit 3; }
		dir="${TMPDIR:-/tmp}/fcns-stage-a-$r-$store-$ram"
		args=(-store "$store" -ram "$ram" -bytes "$bytes" -seed "$r" -rep "$r" -label stage-a -out "$out/raw.jsonl")
		[ -n "$dump" ] && args+=(-dump "$dump")
		echo "== rep $r $store ram=$ram" >>"$out/log.txt"
		bin/fcns-bench -mode run -keep -dir "$dir" "${args[@]}" 2>>"$out/log.txt"
		bin/fcns-bench -mode reopen -dir "$dir" "${args[@]}" 2>>"$out/log.txt"
	done
done
bin/fcns-bench -mode summarize -in "$out/raw.jsonl" >"$out/summary.md"
cat "$out/summary.md"
echo "results: $out"
