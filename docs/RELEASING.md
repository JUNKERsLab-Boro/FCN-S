# Making a release

`.github/workflows/release.yml` builds and checks the binaries on every pull request and every push to main. **Only pushing a tag `v*` publishes them.** A tag needs the owner's approval.

| File | What |
|---|---|
| `fcns-gateway-linux-{amd64,arm64}`, `fcns-origin-linux-{amd64,arm64}` | static, with libdeflate 1.23 (`scripts/release-build.sh`, in `golang:1.27.5-trixie`, each on a machine of its own architecture: no cross-compiling) |
| `SHA256SUMS` | checksums of all files |
| `LICENSE`, `THIRD-PARTY-LICENSES.txt` | FCN-S (MIT); the licence of everything linked in ([THIRD_PARTY.md](../THIRD_PARTY.md)) |
| `glibc-source.tar` | source of the GNU C Library that is linked in, as its licence (LGPL) asks; not needed to run FCN-S |

What CI checks on the files themselves, on both architectures (`scripts/release-check.py`): checksums; they start in an image without libraries; players over TCP and QUIC get every byte
right; every delta is a packet-level one and none fails; builds without libdeflate still work, alone and against the release.

## What a final release has to meet

A tag without `-rc` needs **every** row. "Open" blocks it; a pre-release may go out with open rows if its notes name them.

| # | Condition | How it is shown | State 2026-12-29 |
|---|---|---|---|
| 1 | Every copied or linked part has its notice and licence in the repository and in the release; no unresolved licence question | [THIRD_PARTY.md](../THIRD_PARTY.md), CI | **open**: the bundle still lacks the notices inside Go's standard library, and the owner has to accept the [audit](audits/2026-12-29-third-party-review.md) |
| 2 | CI green on the tagged commit: tests with and without libdeflate, race detector, release check on both architectures; `govulncheck` finds nothing called | CI | met for this commit's CI, repeat for the tag |
| 3 | No wrong byte, no reordering, `Corrupt` 0, `DeltaFails` 0 in every run with the release's own binaries | `release-check.py`, `traffic.py`, soak | met with synthetic players |
| 4 | 4 hours or more under load without growing memory or a lost session | `benchmarks/f9a10` | met (4 h 15 min, 8 players); **open**: days |
| 5 | Update from and rollback to the version in production, with players on | `rollout.py` | met in the test environment |
| 6 | The original Java client plays for an hour over TCP and over QUIC: join, teleport, dimension change, reconnect | by hand, written down | **open** |
| 7 | A Bedrock login beside it works | by hand | **open** |
| 8 | Real traffic: at least 7 days with real players, session bytes with and without FCN-S from the same counters, published whatever they are | `AppIn`, `WireOut` of the origin | **open** (what is known: [PERFORMANCE.md](PERFORMANCE.md#production)) |
| 9 | Every performance figure names version, conditions and number of runs; unfavourable ones stand beside favourable ones | [PERFORMANCE.md](PERFORMANCE.md) | met |
| 10 | Nobody outside has audited the security: either an audit, or the release notes say so at the top | release notes | said in the known limits |

Stop the release if: a licence question comes up, a byte is wrong, a session dies without a cause that is understood, or a published figure cannot be reproduced and the reason is not known.

## Steps

0. The table above, row by row.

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
