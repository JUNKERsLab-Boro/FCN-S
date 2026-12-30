#!/bin/sh
# Build the release binaries for this machine's architecture: static, with libdeflate inside.
#   scripts/release-build.sh dist       (Debian: apt-get install libdeflate-dev python3; CI uses golang:1.27.5-trixie)
# A directory git does not ignore would mark the binaries as built from modified sources.
# It gets fcns-gateway-linux-ARCH, fcns-origin-linux-ARCH and evidence-release-ARCH.json (what they are made of, for scripts/licenses.py).
# The libdeflate version matters: packet deltas only work if level 6 compresses exactly as Paper does.
set -eu
out=$1; arch=$(go env GOARCH); tags="libdeflate netgo osusergo"; mkdir -p "$out"
for cmd in fcns-gateway fcns-origin; do
  CGO_ENABLED=1 GOOS=linux go build -tags "$tags" -trimpath -ldflags "-linkmode external -extldflags '-static -Wl,-Map,/tmp/$cmd.map'" -o "$out/$cmd-linux-$arch" "./cmd/$cmd"
  if readelf -l "$out/$cmd-linux-$arch" | grep -q INTERP; then echo "$cmd is not static" >&2; exit 1; fi
done
python3 scripts/licenses.py collect release "$out" "$out/evidence-release-$arch.json" /tmp/fcns-gateway.map /tmp/fcns-origin.map
ls -l "$out"
