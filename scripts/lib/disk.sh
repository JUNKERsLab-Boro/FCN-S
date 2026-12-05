# Disk-space policy for FCN development. Sourced by check-disk.sh,
# safe-test.sh and clean-tmp.sh (bash 3.2 compatible).
#
# Free space (GiB) on the volume holding the repository, the Go caches and
# the temp directory decides what work is allowed:
#
#   >= 10   full     normal development: go test ./..., -race, benchmarks,
#                    fcnctl replay, Minecraft benchmark (testbed)
#   5..10   light    go build and small tests (one or a few packages, no -race)
#   3..5    verify   editing, review, small checks (go vet, one package's test)
#   2..3    edit     no new builds, no race tests, no benchmarks
#   < 2     stop     stop all work and report to the user
#
# The same thresholds apply while work runs: safe-test.sh stops a command as
# soon as free space drops below the minimum of its class.

FCN_STOP_GIB=2

# Minimum free GiB for each class.
class_min_gib() {
	case "$1" in
	edit) echo 2 ;;
	verify) echo 3 ;;
	light) echo 5 ;;
	full | mc) echo 10 ;;
	*) return 1 ;;
	esac
}

# KiB available to unprivileged users on the filesystem holding $1.
free_kib() {
	df -Pk "$1" 2>/dev/null | awk 'NR==2 {print $4}'
}

# Lowest free KiB over the given paths (missing paths are checked at their
# nearest existing parent).
min_free_kib() {
	min=""
	for p in "$@"; do
		while [ ! -e "$p" ] && [ "$p" != "/" ]; do p=$(dirname "$p"); done
		k=$(free_kib "$p")
		[ -z "$k" ] && continue
		if [ -z "$min" ] || [ "$k" -lt "$min" ]; then min=$k; fi
	done
	# Test hook: FCN_FAKE_FREE_FILE names a file holding a KiB value. It can
	# only lower the reading (to exercise the stop path without filling the
	# disk), never raise it.
	if [ -n "${FCN_FAKE_FREE_FILE:-}" ] && [ -r "$FCN_FAKE_FREE_FILE" ]; then
		f=$(tr -cd '0-9' <"$FCN_FAKE_FREE_FILE")
		if [ -n "$f" ] && { [ -z "$min" ] || [ "$f" -lt "$min" ]; }; then min=$f; fi
	fi
	echo "${min:-0}"
}

# Size of a directory tree in KiB (0 if missing).
dir_kib() {
	if [ -d "$1" ]; then du -sk "$1" 2>/dev/null | awk '{print $1}'; else echo 0; fi
}

kib_to_gib() { awk -v k="$1" 'BEGIN {printf "%.2f", k/1048576}'; }
gib_to_kib() { awk -v g="$1" 'BEGIN {printf "%d", g*1048576}'; }

# Tier name for a free-space value in KiB.
tier_of() {
	g=$(awk -v k="$1" 'BEGIN {print int(k/1048576*100)}') # GiB*100
	if [ "$g" -ge 1000 ]; then echo full
	elif [ "$g" -ge 500 ]; then echo light
	elif [ "$g" -ge 300 ]; then echo verify
	elif [ "$g" -ge 200 ]; then echo edit
	else echo stop
	fi
}

tier_text() {
	case "$1" in
	full) echo "normal development and tests allowed (incl. -race, benchmarks, Minecraft benchmark)" ;;
	light) echo "light builds and small tests only (no -race, no benchmarks)" ;;
	verify) echo "editing, review and small checks only (go vet, one package's test)" ;;
	edit) echo "no new builds, race tests or benchmarks" ;;
	stop) echo "STOP: stop all work and report to the user" ;;
	esac
}

# Paths whose filesystem matters: repo, temp dir, Go caches.
fcn_watch_paths() {
	echo "$FCN_ROOT"
	echo "${TMPDIR:-/tmp}"
	if command -v go >/dev/null 2>&1; then
		go env GOCACHE GOMODCACHE 2>/dev/null
	fi
}

FCN_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)
FCN_TMP_ROOT="$FCN_ROOT/.tmp"
