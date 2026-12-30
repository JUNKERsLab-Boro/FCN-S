# Using a changed GNU C Library

The release binaries contain the GNU C Library (LGPL-2.1-or-later), linked statically. You can build them again with a version of it that you changed. A release has everything needed, apart from common tools:

| File in the release | Contents |
|---|---|
| `glibc-source.tar` | the exact Debian source of the C library in the binaries |
| `libdeflate-source.tar` | the same for libdeflate |
| `fcns-source.tar.gz` | FCN-S with all Go modules, this text and `scripts/relink.sh` |
| `SHA256SUMS` | checksums |

## Tools

- Debian 13 (trixie) on the architecture you build for, about 3 GB of disk
- the Go version named in `BUILD-INFO.json`, from [go.dev/dl](https://go.dev/dl/) or the image `golang:VERSION-trixie`
- `apt-get install gcc make gawk bison python3 dpkg-dev xz-utils gettext linux-libc-dev`

After that no network is needed.

## Steps

```sh
tar -xzf release/fcns-source.tar.gz
fcns-source/scripts/relink.sh release work my-glibc.patch
```

`release` holds the files above, `work` is a new directory, `my-glibc.patch` your change (`patch -p1` in the glibc source; leave it out to build the library as it is). The programs are then in `work/bin`.

The script

1. checks the checksums and unpacks the sources, with Debian's patches;
2. applies your patch, builds glibc and installs it into `work/root`, not into your system;
3. builds libdeflate against it;
4. builds FCN-S with the options of the release, but with gcc pointed at `work/root` (`--sysroot`, and also `-B` and `-L`, because Debian's gcc otherwise prefers the system's C library), and stops if the linker took any library from elsewhere. Only GCC's own runtime (libgcc) is the system's.

The programs are used exactly like the released ones. Keep the C library's version close to the original: Go and libdeflate only need its public interface, but a much older one may miss functions.

## How this is tested

On every change, for amd64 and arm64, the job `relink` in `.github/workflows/release.yml` takes the finished release files (no checkout), builds in a container without network with `scripts/relink-test.patch`, which makes every program print a line when it starts, and checks that

- the relinked programs print it and the released ones do not;
- they carry a synthetic Minecraft world over TCP and QUIC, with each other and with a released gateway, with every byte compared (`scripts/release-check.py`).
