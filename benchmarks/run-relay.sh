#!/bin/bash
# Synthetic relay benchmark: FCN-S vs FCN v4 vs no relay, with
# Minecraft-shaped traffic from fcns-loadgen (no Minecraft server).
#
# usage: scripts/safe-test.sh --class full -- benchmarks/run-relay.sh [modes=fcns,v4,raw] [areas=20] [chunks=400] [rate=0]
#
# Phases per mode, each reading every area once (session i -> area i):
#   cold        empty caches
#   warm        the same areas again
#   gw_restart  after restarting the gateway (VPS side) only
#   both_restart after restarting gateway and origin
# The tunnel (gateway -> origin) goes through testbed/bench/b8x4/shaper.mjs,
# which counts bytes per direction (rate 0 = unlimited). Every received byte
# is checked against what the fake server sent. Results:
# benchmarks/results/relay-<time>/raw.jsonl, summary.md. FCN v4 binaries
# (bin/fcn-gateway, bin/fcn-origin) are built from a read-only FCN snapshot.
set -eu
cd "$(dirname "$0")/.."
modes=${1:-fcns,v4,raw}
areas=${2:-20}
chunks=${3:-400}
rate=${4:-0}
out="benchmarks/results/relay-$(date +%Y%m%d-%H%M%S)"
mkdir -p "$out"
work="${TMPDIR:-/tmp}/fcns-relay-bench"
rm -rf "$work"
mkdir -p "$work"
go build -o bin/ ./cmd/...
for b in fcn-gateway fcn-origin; do
	[ -x "bin/$b" ] || { echo "run-relay: bin/$b missing (FCN v4 build)" >&2; exit 2; }
done
{
	echo "date: $(date -u +%FT%TZ)"
	uname -srm
	sysctl -n machdep.cpu.brand_string hw.ncpu 2>/dev/null || true
	echo "modes=$modes areas=$areas chunks=$chunks rate=$rate (bytes/s, 0 = unlimited)"
	echo "synthetic: fcns-loadgen fake server and client, no Minecraft"
} >"$out/env.txt"

PSERVER=25710 PGW=25787 PORIGIN=17810 PSHAPER=17820
pids=()
cleanup() { for p in "${pids[@]:-}"; do [ -n "$p" ] && kill "$p" 2>/dev/null; done; wait 2>/dev/null; }
trap cleanup EXIT

bin/fcns-loadgen -role server -listen 127.0.0.1:$PSERVER -areas "$areas" -chunks "$chunks" 2>>"$out/log.txt" &
pids+=($!)
sleep 0.5

key="$work/key"
printf '%s' "$(openssl rand -hex 24)" >"$key"
chmod 600 "$key"

start_shaper() {
	mkfifo "$work/shaper.in" 2>/dev/null || true
	node testbed/bench/b8x4/shaper.mjs $PSHAPER $PORIGIN "$rate" <"$work/shaper.in" >"$work/shaper.out" 2>>"$out/log.txt" &
	shaper=$!
	exec 7>"$work/shaper.in"
	pids+=($shaper)
	sleep 0.3
}
shaper_down() { : >"$work/shaper.out"; echo stats >&7; sleep 0.3; tail -1 "$work/shaper.out" | sed -E 's/.*"down":([0-9]+).*"up":([0-9]+).*/\1 \2/'; }

write_configs() { # $1 mode
	case "$1" in
	fcns)
		cat >"$work/gw.yaml" <<EOF
gateway:
  listen: "127.0.0.1:$PGW"
  origin_addr: "127.0.0.1:$PSHAPER"
  auth_key_file: "$key"
cache:
  dir: "$work/cache"
  max_bytes: 512MiB
  min_free_bytes: 5GiB
  segment_bytes: 64MiB
  ram_cache_bytes: 8MiB
EOF
		cat >"$work/or.yaml" <<EOF
origin:
  listen: "127.0.0.1:$PORIGIN"
  target_addr: "127.0.0.1:$PSERVER"
  auth_key_file: "$key"
  known_file: "$work/known.fcsk"
EOF
		;;
	v4)
		cat >"$work/gw.yaml" <<EOF
gateway:
  listen: "127.0.0.1:$PGW"
  origin_addr: "127.0.0.1:$PSHAPER"
  mode: "v4"
  chunk_size: 4096
  cache_bytes: 67108864
  cache_resume: false
EOF
		cat >"$work/or.yaml" <<EOF
origin:
  listen: "127.0.0.1:$PORIGIN"
  target_addr: "127.0.0.1:$PSERVER"
  chunk_size: 4096
  cache_bytes: 67108864
  cache_resume: false
EOF
		;;
	esac
}

gw_pid="" or_pid=""
start_side() { # $1 mode $2 gw|or
	local b
	if [ "$1" = fcns ]; then b=fcns; else b=fcn; fi
	if [ "$2" = or ]; then
		bin/$b-origin -c "$work/or.yaml" 2>>"$work/or.log" &
		or_pid=$!
		pids+=($or_pid)
	else
		bin/$b-gateway -c "$work/gw.yaml" 2>>"$work/gw.log" &
		gw_pid=$!
		pids+=($gw_pid)
	fi
	sleep 0.5
}
stop_side() { # $1 pid
	kill -TERM "$1" 2>/dev/null
	for _ in $(seq 1 50); do kill -0 "$1" 2>/dev/null || return 0; sleep 0.1; done
	kill -KILL "$1" 2>/dev/null
}
proc_stat() { # pid -> "rss_kib cpu_time"
	ps -o rss=,time= -p "$1" 2>/dev/null | awk '{print $1, $2}'
}
dump() { # $1 pid $2 log -> the process's counters (JSON) via SIGUSR1; {} for FCN v4
	[ "$mode" = fcns ] || { echo '{}'; return; }
	kill -USR1 "$1" 2>/dev/null; sleep 0.3
	python3 -c 'import sys,shlex
l=[x for x in open(sys.argv[1]) if "stats dump" in x]
t=[w[7:] for w in shlex.split(l[-1]) if w.startswith("tunnel=")] if l else []
print(t[0] if t else "{}")' "$2"
}
peak_rss() { # pid seconds -> background sampler writing max RSS KiB to file
	local f="$work/peak.$1"
	echo 0 >"$f"
	( while kill -0 "$1" 2>/dev/null; do r=$(ps -o rss= -p "$1" 2>/dev/null | tr -d ' '); [ -n "$r" ] && [ "$r" -gt "$(cat "$f")" ] && echo "$r" >"$f"; sleep 0.2; done ) &
}

for mode in $(echo "$modes" | tr ',' ' '); do
	rm -rf "$work/cache" "$work/known.fcsk"
	: >"$work/gw.log"
	: >"$work/or.log"
	start_shaper
	if [ "$mode" = raw ]; then
		target=$PSHAPER
		# raw: client -> shaper -> fake server (the shaper counts what home would send)
		kill "$shaper" 2>/dev/null
		exec 7>&-
		mkfifo "$work/shaper.in" 2>/dev/null || true
		node testbed/bench/b8x4/shaper.mjs $PGW $PSERVER "$rate" <"$work/shaper.in" >"$work/shaper.out" 2>>"$out/log.txt" &
		shaper=$!
		exec 7>"$work/shaper.in"
		pids+=($shaper)
		sleep 0.3
	else
		write_configs "$mode"
		start_side "$mode" or
		start_side "$mode" gw
	fi
	for phase in cold warm gw_restart both_restart; do
		if [ "$mode" != raw ]; then
			if [ "$phase" = gw_restart ]; then stop_side "$gw_pid"; start_side "$mode" gw; fi
			if [ "$phase" = both_restart ]; then stop_side "$gw_pid"; stop_side "$or_pid"; start_side "$mode" or; start_side "$mode" gw; fi
			peak_rss "$gw_pid"
			peak_rss "$or_pid"
		fi
		gwd0='{}' ord0='{}'
		[ "$mode" != raw ] && { gwd0=$(dump "$gw_pid" "$work/gw.log"); ord0=$(dump "$or_pid" "$work/or.log"); }
		read -r d0 u0 < <(shaper_down)
		gw0=$([ -n "$gw_pid" ] && proc_stat "$gw_pid" || echo "0 0")
		res=$(bin/fcns-loadgen -role client -connect 127.0.0.1:$PGW -sessions "$areas" -parallel 4 -areas "$areas" -chunks "$chunks" 2>>"$out/log.txt") || { echo "run-relay: $mode $phase failed: $res" >&2; exit 4; }
		read -r d1 u1 < <(shaper_down)
		gwd1='{}' ord1='{}'
		[ "$mode" != raw ] && { gwd1=$(dump "$gw_pid" "$work/gw.log"); ord1=$(dump "$or_pid" "$work/or.log"); }
		gw_stat="0 0" or_stat="0 0" gw_peak=0 or_peak=0
		if [ "$mode" != raw ]; then
			gw_stat=$(proc_stat "$gw_pid")
			or_stat=$(proc_stat "$or_pid")
			gw_peak=$(cat "$work/peak.$gw_pid")
			or_peak=$(cat "$work/peak.$or_pid")
		fi
		cache_mib=$(du -sk "$work/cache" 2>/dev/null | awk '{printf "%.1f", $1/1024}')
		echo "{\"mode\":\"$mode\",\"phase\":\"$phase\",\"link_down\":$((d1 - d0)),\"link_up\":$((u1 - u0)),\"client\":$res,\"gw_rss_kib\":${gw_stat%% *},\"gw_cpu\":\"${gw_stat##* }\",\"gw_peak_rss_kib\":$gw_peak,\"or_rss_kib\":${or_stat%% *},\"or_cpu\":\"${or_stat##* }\",\"or_peak_rss_kib\":$or_peak,\"cache_mib\":\"${cache_mib:-0}\",\"gw_before\":$gwd0,\"gw_after\":$gwd1,\"or_before\":$ord0,\"or_after\":$ord1}" >>"$out/raw.jsonl"
		echo "$mode $phase: link down $((d1 - d0)) B, up $((u1 - u0)) B; gw rss ${gw_stat%% *} KiB" >&2
	done
	[ -n "$gw_pid" ] && stop_side "$gw_pid"
	[ -n "$or_pid" ] && stop_side "$or_pid"
	gw_pid="" or_pid=""
	kill "$shaper" 2>/dev/null
	exec 7>&-
	cp "$work/gw.log" "$out/$mode-gateway.log" 2>/dev/null || true
	cp "$work/or.log" "$out/$mode-origin.log" 2>/dev/null || true
done
python3 - "$out/raw.jsonl" >"$out/summary.md" <<'PY'
import json,sys
rows=[json.loads(l) for l in open(sys.argv[1])]
print("| mode | phase | home->VPS link bytes | VPS->home | sessions ok | client p50 / p95 ms | gateway RSS (peak) MiB | origin RSS (peak) MiB | gateway CPU | cache MiB |")
print("|---|---|---|---|---|---|---|---|---|---|")
for r in rows:
    c=r["client"]
    print(f"| {r['mode']} | {r['phase']} | {r['link_down']:,} | {r['link_up']:,} | {c['Sessions']-c['Errors']-c['Mismatches']}/{c['Sessions']} | {c['P50ms']:.0f} / {c['P95ms']:.0f} | {r['gw_rss_kib']/1024:.1f} ({r['gw_peak_rss_kib']/1024:.1f}) | {r['or_rss_kib']/1024:.1f} ({r['or_peak_rss_kib']/1024:.1f}) | {r['gw_cpu']} | {r['cache_mib']} |")
PY
cat "$out/summary.md"
echo "results: $out"
cleanup || true
trap - EXIT
exit 0
