#!/bin/bash
# List, and with --delete remove, temp directories left by safe-test.sh runs
# that did not finish (for example after a crash or a forced shutdown).
#
# usage: scripts/clean-tmp.sh [--delete]
#
# Only directories named .tmp/safe-run.XXXXXX inside this repository, carrying
# the marker file safe-test.sh writes, whose run is no longer alive, are
# candidates. Everything else is left alone and listed as "skipped".
# The Go build cache is shared with other Go projects: it is only reported.
# Remove it yourself with `go clean -cache` if you decide to.
set -u
. "$(dirname "$0")/lib/disk.sh"

delete=0
case "${1:-}" in
--delete) delete=1 ;;
"") ;;
-h | --help) sed -n '2,12p' "$0"; exit 0 ;;
*) echo "usage: scripts/clean-tmp.sh [--delete]" >&2; exit 2 ;;
esac

if command -v go >/dev/null 2>&1; then
	gc=$(go env GOCACHE 2>/dev/null)
	echo "Go build cache: $(kib_to_gib "$(dir_kib "$gc")") GiB in $gc (shared, not touched)"
fi

if [ -L "$FCN_TMP_ROOT" ]; then
	echo "$FCN_TMP_ROOT is a symlink: not touching it" >&2
	exit 1
fi
[ -d "$FCN_TMP_ROOT" ] || { echo "no $FCN_TMP_ROOT: nothing to clean"; exit 0; }

total=0
found=0
for d in "$FCN_TMP_ROOT"/* "$FCN_TMP_ROOT"/.[!.]*; do
	[ -e "$d" ] || [ -L "$d" ] || continue
	name=$(basename "$d")
	size=$(dir_kib "$d")
	why=""
	case "$name" in
	safe-run.??????) ;;
	*) why="not a safe-test run directory" ;;
	esac
	if [ -z "$why" ] && { [ -L "$d" ] || [ ! -d "$d" ]; }; then why="not a plain directory"; fi
	marker=$(cat "$d/.fcn-safe-run" 2>/dev/null)
	if [ -z "$why" ]; then
		case "$marker" in
		"fcn-safe-run pid="*) ;;
		*) why="no safe-test marker" ;;
		esac
	fi
	if [ -z "$why" ]; then
		pid=$(echo "$marker" | sed -n 's/.*pid=\([0-9][0-9]*\).*/\1/p')
		if [ -n "$pid" ] && ps -o command= -p "$pid" 2>/dev/null | grep -q 'safe-test.sh'; then
			why="its run (pid $pid) is still active"
		fi
	fi
	if [ -n "$why" ]; then
		echo "skipped  $(kib_to_gib "$size") GiB  $d  ($why)"
		continue
	fi
	found=$((found + 1))
	total=$((total + size))
	if [ "$delete" -eq 1 ]; then
		chmod -R u+w "$d" 2>/dev/null
		rm -rf "$d" && echo "removed  $(kib_to_gib "$size") GiB  $d"
	else
		echo "stale    $(kib_to_gib "$size") GiB  $d"
	fi
done
if [ "$delete" -eq 1 ]; then
	echo "removed $found stale run directories, $(kib_to_gib "$total") GiB"
else
	echo "$found stale run directories, $(kib_to_gib "$total") GiB; run with --delete to remove them"
fi
