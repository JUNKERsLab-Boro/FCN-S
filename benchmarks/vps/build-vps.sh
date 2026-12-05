#!/bin/bash
# Build the VPS benchmark bundle on the Mac (no network access, nothing is
# sent anywhere): dist/vps-bench-<arch>/ with fcns-bench for Linux, the run
# script and its README. Copying it to the VPS is a separate, approved step.
#
# usage: benchmarks/vps/build-vps.sh [amd64|arm64]   (default amd64)
set -eu
cd "$(dirname "$0")/../.."
arch=${1:-amd64}
dst="dist/vps-bench-$arch"
mkdir -p "$dst"
GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -trimpath -o "$dst/fcns-bench" ./cmd/fcns-bench
GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -trimpath -o "$dst/fcns-bigbench" ./cmd/fcns-bigbench
cp benchmarks/vps/run-vps-bench.sh benchmarks/vps/README.md "$dst/"
(cd "$dst" && shasum -a 256 fcns-bench fcns-bigbench run-vps-bench.sh >SHA256SUMS)
echo "bundle: $dst"
cat "$dst/SHA256SUMS"
