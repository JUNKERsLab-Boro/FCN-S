#!/bin/bash
# Run a build, test or benchmark under disk-space supervision.
#
# usage: scripts/safe-test.sh [options] -- command [args...]
#
#   --class C            edit|verify|light|full|mc (default full); see
#                        scripts/lib/disk.sh for the free space each needs
#   --interval S         seconds between free-space checks (default 2)
#   --max-tmp GIB        stop if this run's temp directory grows past GIB (default 2)
#   --max-cache-growth GIB
#                        stop if the Go build cache grows by more than GIB (default 2)
#   --isolated-cache     use a Go build cache inside this run's temp directory
#                        (removed afterwards; slower, nothing left behind)
#   --keep-tmp           keep this run's temp directory
#
# Before starting, the class's minimum free space is required (scripts/check-disk.sh).
# While the command runs, it is stopped as soon as free space drops below that
# minimum (or below 2 GiB, the stop level), or a size limit above is passed.
# Stopping sends SIGTERM, then SIGKILL after 10 s, only to the command's own
# process group and its descendants: never to any other process.
#
# The command gets TMPDIR and GOTMPDIR inside a new directory
# .tmp/safe-run.XXXXXX of the repository. Only that directory is removed at
# the end, after checking its location and its marker file. Nothing else is
# deleted (the shared Go cache is measured, never cleaned).
#
# Exit status: the command's own; 2 usage; 3 not enough space to start;
# 4 below 2 GiB at start; 75 stopped for low space or a size limit;
# 76 stopped because free space fell below 2 GiB (report to the user);
# 130 interrupted.
set -u
. "$(dirname "$0")/lib/disk.sh"

class=full
interval=2
max_tmp_gib=2
max_cache_gib=2
isolated=0
keep=0
while [ $# -gt 0 ]; do
	case "$1" in
	--class) class=${2:-}; shift 2 ;;
	--interval) interval=${2:-}; shift 2 ;;
	--max-tmp) max_tmp_gib=${2:-}; shift 2 ;;
	--max-cache-growth) max_cache_gib=${2:-}; shift 2 ;;
	--isolated-cache) isolated=1; shift ;;
	--keep-tmp) keep=1; shift ;;
	--) shift; break ;;
	-h | --help) sed -n '2,31p' "$0"; exit 0 ;;
	*) echo "safe-test: unknown option $1 (put the command after --)" >&2; exit 2 ;;
	esac
done
if [ $# -eq 0 ]; then
	echo "usage: scripts/safe-test.sh [options] -- command [args...]" >&2
	exit 2
fi
if ! class_min_gib "$class" >/dev/null; then
	echo "safe-test: unknown class $class" >&2
	exit 2
fi
case "$interval" in '' | *[!0-9]* | 0) echo "safe-test: --interval must be a positive integer" >&2; exit 2 ;; esac

log() { echo "safe-test: $*" >&2; }

# ---- preflight ----
"$(dirname "$0")/check-disk.sh" --class "$class" --quiet || exit $?

need_kib=$(gib_to_kib "$(class_min_gib "$class")")
stop_kib=$(gib_to_kib "$FCN_STOP_GIB")
max_tmp_kib=$(gib_to_kib "$max_tmp_gib")
max_cache_kib=$(gib_to_kib "$max_cache_gib")

if [ -L "$FCN_TMP_ROOT" ]; then
	log "$FCN_TMP_ROOT is a symlink: refusing to use it"
	exit 2
fi
mkdir -p "$FCN_TMP_ROOT" || exit 1
run=$(mktemp -d "$FCN_TMP_ROOT/safe-run.XXXXXX") || exit 1
token="fcn-safe-run pid=$$ start=$(date +%s)"
echo "$token" >"$run/.fcn-safe-run"
mkdir "$run/tmp"

IFS='
'
watch=$(fcn_watch_paths; echo "$run")
unset IFS
export TMPDIR="$run/tmp" GOTMPDIR="$run/tmp"
if [ "$isolated" -eq 1 ]; then
	export GOCACHE="$run/gocache"
fi
gocache=""
command -v go >/dev/null 2>&1 && gocache=$(go env GOCACHE 2>/dev/null)
cache0=$(dir_kib "$gocache")

free_now() {
	IFS='
'
	min_free_kib $watch
	unset IFS
}
free0=$(free_now)

# ---- cleanup of this run's directory only ----
remove_run_dir() {
	if [ "$keep" -eq 1 ]; then
		log "kept $run ($(kib_to_gib "$(dir_kib "$run")") GiB)"
		return
	fi
	case "$run" in
	"$FCN_TMP_ROOT"/safe-run.??????) ;;
	*) log "not removing unexpected path $run"; return ;;
	esac
	if [ -L "$run" ] || [ -L "$FCN_TMP_ROOT" ] || [ ! -d "$run" ]; then
		log "not removing $run: not a plain directory"
		return
	fi
	if [ "$(cd "$run/.." && pwd -P)" != "$FCN_TMP_ROOT" ]; then
		log "not removing $run: it is not inside $FCN_TMP_ROOT"
		return
	fi
	if [ "$(cat "$run/.fcn-safe-run" 2>/dev/null)" != "$token" ]; then
		log "not removing $run: marker does not belong to this run"
		return
	fi
	size=$(dir_kib "$run")
	chmod -R u+w "$run" 2>/dev/null
	rm -rf "$run" && log "removed this run's temp directory ($(kib_to_gib "$size") GiB)"
}

# ---- process control: only what this script started ----
child=""
pgid=""
mypgid=$(ps -o pgid= -p $$ | tr -d ' ')

descendants() { # all descendants of pid $1
	ps -axo pid=,ppid= | awk -v root="$1" '
		{ parent[$1] = $2 }
		END {
			found[root] = 1; changed = 1
			while (changed) {
				changed = 0
				for (p in parent) if (!(p in found) && (parent[p] in found)) { found[p] = 1; changed = 1 }
			}
			for (p in found) if (p != root) print p
		}'
}

group_members() {
	[ -n "$pgid" ] || return 0
	ps -axo pid=,pgid= | awk -v g="$pgid" '$2 == g {print $1}'
}

stop_children() {
	[ -n "$child" ] || return 0
	tree=$(descendants "$child")
	own_group=0
	if [ -n "$pgid" ] && [ "$pgid" != "$mypgid" ] && [ "$pgid" -gt 1 ] && [ "$pgid" = "$child" ]; then
		own_group=1
	fi
	targets=$( (kill -0 "$child" 2>/dev/null && echo "$child"; echo "$tree"; [ "$own_group" -eq 1 ] && group_members) | grep -v '^$' | sort -u)
	[ -n "$targets" ] || return 0
	log "stopping processes started by this run:"
	for p in $targets; do ps -o pid=,command= -p "$p" 2>/dev/null | cut -c1-150 | sed 's/^/    /' >&2; done
	[ "$own_group" -eq 1 ] && kill -TERM -- "-$pgid" 2>/dev/null
	for p in $targets; do kill -TERM "$p" 2>/dev/null; done
	i=0
	while [ $i -lt 10 ]; do
		alive=""
		for p in $targets; do kill -0 "$p" 2>/dev/null && alive="$alive $p"; done
		[ -z "$alive" ] && return 0
		sleep 1
		i=$((i + 1))
	done
	log "still running after 10 s, sending SIGKILL:$alive"
	[ "$own_group" -eq 1 ] && kill -KILL -- "-$pgid" 2>/dev/null
	for p in $alive; do kill -KILL "$p" 2>/dev/null; done
}

status=""
on_signal() {
	log "interrupted"
	stop_children
	status=130
	exit 130
}
finish() {
	trap - EXIT INT TERM
	remove_run_dir
	free1=$(free_now)
	cache1=$(dir_kib "$gocache")
	log "free $(kib_to_gib "$free0") -> $(kib_to_gib "$free1") GiB; Go cache $(kib_to_gib "$cache0") -> $(kib_to_gib "$cache1") GiB; run tmp peak $(kib_to_gib "${peak_tmp:-0}") GiB"
}
trap finish EXIT
trap on_signal INT TERM

# ---- start ----
log "class $class (needs $(class_min_gib "$class") GiB), free $(kib_to_gib "$free0") GiB, temp $run"
set -m # the command gets its own process group
"$@" </dev/null &
child=$!
set +m
pgid=$(ps -o pgid= -p "$child" 2>/dev/null | tr -d ' ')

# ---- watch ----
reason=""
abort_status=75
peak_tmp=0
last=0
last_cache=$(date +%s)
while kill -0 "$child" 2>/dev/null; do
	sleep 1
	now=$(date +%s)
	[ $((now - last)) -lt "$interval" ] && continue
	last=$now
	free=$(free_now)
	if [ "$free" -lt "$stop_kib" ]; then
		reason="free space fell to $(kib_to_gib "$free") GiB, below ${FCN_STOP_GIB} GiB: STOP all work and report to the user"
		abort_status=76
		break
	fi
	if [ "$free" -lt "$need_kib" ]; then
		reason="free space fell to $(kib_to_gib "$free") GiB, below the $(class_min_gib "$class") GiB that '$class' work needs"
		break
	fi
	t=$(dir_kib "$run")
	[ "$t" -gt "$peak_tmp" ] && peak_tmp=$t
	if [ "$t" -gt "$max_tmp_kib" ]; then
		reason="this run's temp directory reached $(kib_to_gib "$t") GiB (limit $max_tmp_gib GiB)"
		break
	fi
	if [ -n "$gocache" ] && [ $((now - last_cache)) -ge 15 ]; then
		last_cache=$now
		c=$(dir_kib "$gocache")
		if [ $((c - cache0)) -gt "$max_cache_kib" ]; then
			reason="Go build cache grew by $(kib_to_gib $((c - cache0))) GiB (limit $max_cache_gib GiB)"
			break
		fi
	fi
done

if [ -n "$reason" ]; then
	log "STOPPING: $reason"
	stop_children
	wait "$child" 2>/dev/null
	status=$abort_status
	if [ "$status" -eq 76 ]; then
		log "free space is below ${FCN_STOP_GIB} GiB. Do not start more work; report to the user."
	fi
	exit "$status"
fi

wait "$child"
status=$?
# Anything the command left running in its group was started by it.
if [ -n "$(group_members)" ] && [ "$pgid" != "$mypgid" ]; then
	stop_children
fi
log "command exited with status $status"
exit "$status"
