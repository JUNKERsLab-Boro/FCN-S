#!/bin/sh
# Build the release binaries for this machine's architecture: static, with libdeflate inside.
#   scripts/release-build.sh dist       (Debian: apt-get install libdeflate-dev; CI uses golang:1.27.5-trixie)
# A directory git does not ignore would mark the binaries as built from modified sources.
# It gets fcns-gateway-linux-ARCH, fcns-origin-linux-ARCH and THIRD-PARTY-LICENSES.txt.
# The libdeflate version matters: packet deltas only work if level 6 compresses exactly as Paper does.
set -eu
out=$1; arch=$(go env GOARCH); tags="libdeflate netgo osusergo"; mkdir -p "$out"
for cmd in fcns-gateway fcns-origin; do
  CGO_ENABLED=1 GOOS=linux go build -tags "$tags" -trimpath -ldflags "-linkmode external -extldflags -static" -o "$out/$cmd-linux-$arch" "./cmd/$cmd"
  if readelf -l "$out/$cmd-linux-$arch" | grep -q INTERP; then echo "$cmd is not static" >&2; exit 1; fi
done
{
  echo "FCN-S is MIT licensed (LICENSE). Its release binaries contain the following software."
  echo "They link the GNU C Library (LGPL 2.1 or later) statically. Its source is glibc-source.tar in the"
  echo "same release; to relink with a changed version, build FCN-S from the source of the same tag with"
  echo "scripts/release-build.sh. You may modify the binaries for your own use and reverse engineer them"
  echo "to debug such modifications. Parts of libgcc are linked under the GCC Runtime Library Exception."
  put() { printf '\n==== %s ====\n\n' "$1"; shift; cat "$@"; }
  put "Go $(go env GOVERSION)" "$(go env GOROOT)/LICENSE"
  put "BBR: Hysteria 2 (internal/bbr)" internal/bbr/LICENSE
  put "BBR: Chromium QUIC, which Hysteria's is ported from" internal/bbr/LICENSE.chromium
  put "BBR: parts from quic-go" internal/bbr/LICENSE.quic-go
  go list -deps -tags "$tags" -f '{{with .Module}}{{if .Version}}{{.Path}} {{.Version}}|{{.Dir}}{{end}}{{end}}' ./cmd/fcns-gateway ./cmd/fcns-origin | sort -u |
    while IFS='|' read -r name dir; do
      set --
      for f in "$dir"/LICEN[SC]E* "$dir"/COPYING* "$dir"/NOTICE*; do if [ -f "$f" ]; then set -- "$@" "$f"; fi; done
      [ $# -gt 0 ] || { echo "no licence file: $name" >&2; exit 1; }
      put "$name" "$@"
    done
  put "libdeflate $(dpkg-query -W -f '${Version}' libdeflate-dev)" /usr/share/doc/libdeflate-dev/copyright
  put "GNU C Library $(dpkg-query -W -f '${Version}' libc6-dev)" /usr/share/doc/libc6-dev/copyright /usr/share/common-licenses/LGPL-2.1
} > "$out/THIRD-PARTY-LICENSES.txt"
ls -l "$out"
