#!/bin/bash
# Report free disk space and what FCN work it allows.
#
# usage: scripts/check-disk.sh [--class edit|verify|light|full|mc] [--quiet]
#
# Without --class: prints the report; exits 4 below 2 GiB, else 0.
# With --class:    exits 0 if that class of work may start, 3 if not,
#                  4 below 2 GiB (stop all work).
# Nothing is created or deleted.
set -u
. "$(dirname "$0")/lib/disk.sh"

class=""
quiet=0
while [ $# -gt 0 ]; do
	case "$1" in
	--class) class=${2:-}; shift 2 ;;
	--quiet) quiet=1; shift ;;
	-h | --help) sed -n '2,10p' "$0"; exit 0 ;;
	*) echo "check-disk: unknown argument $1" >&2; exit 2 ;;
	esac
done
if [ -n "$class" ] && ! class_min_gib "$class" >/dev/null; then
	echo "check-disk: unknown class $class (edit, verify, light, full, mc)" >&2
	exit 2
fi

IFS='
'
free=$(min_free_kib $(fcn_watch_paths))
unset IFS
tier=$(tier_of "$free")

if [ "$quiet" -eq 0 ]; then
	echo "free:     $(kib_to_gib "$free") GiB (lowest over repo, temp dir, Go caches)"
	echo "tier:     $tier: $(tier_text "$tier")"
	if command -v go >/dev/null 2>&1; then
		gc=$(go env GOCACHE 2>/dev/null)
		echo "GOCACHE:  $(kib_to_gib "$(dir_kib "$gc")") GiB  $gc"
	fi
	echo "run tmp:  $(kib_to_gib "$(dir_kib "$FCN_TMP_ROOT")") GiB  $FCN_TMP_ROOT"
fi

if [ "$tier" = stop ]; then
	echo "check-disk: free space below ${FCN_STOP_GIB} GiB: stop all work and report to the user" >&2
	exit 4
fi
if [ -n "$class" ]; then
	need=$(gib_to_kib "$(class_min_gib "$class")")
	if [ "$free" -lt "$need" ]; then
		echo "check-disk: '$class' needs $(class_min_gib "$class") GiB free, have $(kib_to_gib "$free") GiB: not started" >&2
		exit 3
	fi
	[ "$quiet" -eq 0 ] && echo "class:    $class allowed (needs $(class_min_gib "$class") GiB)"
fi
exit 0
