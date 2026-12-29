# Making a release

`.github/workflows/release.yml` builds and checks the binaries on every pull request and every push to main. **Only pushing a tag `v*` publishes them.** A tag needs the owner's approval.

| File | What |
|---|---|
| `fcns-gateway-linux-{amd64,arm64}`, `fcns-origin-linux-{amd64,arm64}` | static, with libdeflate 1.23 (`scripts/release-build.sh`, in `golang:1.27.5-trixie`, each on a machine of its own architecture: no cross-compiling) |
| `SHA256SUMS` | checksums of all files |
| `LICENSE`, `THIRD-PARTY-LICENSES.txt` | FCN-S (MIT); everything linked in: Go, golang.org/x, quic-go, BBR, uTLS, brotli, compress, yaml, libdeflate, and the GNU C Library (LGPL: the script is the way to relink it) |

What CI checks on the files themselves, on both architectures (`scripts/release-check.py`): checksums; they start in an image without libraries; players over TCP and QUIC get every byte
right; every delta is a packet-level one and none fails; builds without libdeflate still work, alone and against the release.

## Steps

1. CI on main is green (`CI` and `Release`), `govulncheck ./...` reports nothing called ([update policy](QUIC.md#dependencies)).
2. Try the real files: `gh run download RUN -n release` (RUN: the `Release` run of that commit on main), `sha256sum -c SHA256SUMS`, then what the change needs:
   `benchmarks/f9a12/traffic.py` (traffic with a real Paper), `benchmarks/f9a10/rollout.py` (update and rollback).
3. Update the release notes ([RELEASE-v3-quic.md](RELEASE-v3-quic.md)).
4. With the owner's approval: `git tag -a vX.Y.Z -m vX.Y.Z COMMIT && git push origin vX.Y.Z`. Tags with `-rc`, `-beta` or `-alpha` become pre-releases. The tag's run builds again, checks, and
   publishes only if every check passed. Then put the release notes into the release.
5. Download the published files once and compare them with `SHA256SUMS`.

A published tag is never moved: a mistake gets a new version. Production is a separate step with its own approval ([QUIC.md](QUIC.md#introducing-it-staged-plan-from-tcp-to-quic)).

## Changing the build image

Packet-level deltas need level 6 of libdeflate to give exactly the bytes Paper sent. Another libdeflate, or a Paper with another one, may change them; then `DeltaFails` rises and chunks go in full.
So after changing the image: `release-check.py` is not enough (its world uses the same libdeflate), run `benchmarks/f9a12/traffic.py` with a real Paper and look at `fails`.
