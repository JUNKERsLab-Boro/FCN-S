#!/bin/sh
# Build FCN-S again with a changed GNU C Library, from the files of a release only. Explained in docs/RELINK.md.
#   relink.sh RELEASE_DIR WORK_DIR [GLIBC_PATCH]     programs: WORK_DIR/bin; works without network once the tools are installed
# Tools (Debian 13): the Go version of BUILD-INFO.json, and  apt-get install gcc make gawk bison python3 dpkg-dev xz-utils gettext linux-libc-dev
set -eu
rel=$(cd "$1" && pwd); mkdir -p "$2"; w=$(cd "$2" && pwd); patch=${3:+$(realpath "$3")}
t=$(gcc -print-multiarch); r=$w/root; lib=$r/usr/lib/$t; jobs=$(nproc)
(cd "$rel" && sha256sum -c --ignore-missing SHA256SUMS)
cd "$w"; mkdir -p "$lib" glibc-build bin
for s in glibc libdeflate; do tar -xf "$rel/$s-source.tar"; dpkg-source --no-check -x "$s"_*.dsc "$s"; done
tar -xzf "$rel/fcns-source.tar.gz"

[ -z "$patch" ] || patch -d glibc -p1 < "$patch"
# the kernel's headers belong to the system, not to glibc
for h in linux asm-generic; do mkdir -p "$r/usr/include"; cp -rL "/usr/include/$h" "$r/usr/include/"; done; cp -rL "/usr/include/$t/asm" "$r/usr/include/"
(cd glibc-build && printf 'slibdir=/usr/lib/%s\nrtlddir=/usr/lib/%s\n' "$t" "$t" > configparms &&
  ../glibc/configure --prefix=/usr --libdir="/usr/lib/$t" --disable-werror --without-selinux CFLAGS='-O2 -g0' > ../glibc.log 2>&1 &&
  make -j"$jobs" >> ../glibc.log 2>&1 && make install DESTDIR="$r" >> ../glibc.log 2>&1) || { tail -40 glibc.log; exit 1; }

# --sysroot alone is not enough: Debian's gcc looks next to itself first and would take the system's libc.a and crt1.o
export CC="gcc --sysroot=$r -B$lib -L$lib"
mkdir libdeflate-build   # lib/arm and lib/x86 have files of the same name
for f in $(cd libdeflate/lib && ls *.c */*.c); do $CC -O2 -c -o "libdeflate-build/$(echo "$f" | tr / _).o" "libdeflate/lib/$f"; done
ar rcs "$lib/libdeflate.a" libdeflate-build/*.o; cp libdeflate/libdeflate.h "$r/usr/include/"

cd fcns-source; export GOFLAGS=-mod=vendor GOPROXY=off GOTOOLCHAIN=local CGO_ENABLED=1; arch=$(go env GOARCH)
for c in fcns-gateway fcns-origin fcns-loadgen; do
  go build -buildvcs=false -trimpath -tags "libdeflate netgo osusergo" -ldflags "-linkmode external -extldflags '-static -Wl,-Map,$w/$c.map'" -o "$w/bin/$c-linux-$arch" "./cmd/$c"
  # every archive and start file linked in must be what was just built; only GCC's own runtime is the system's
  grep -oE '/[^ ()]*/(lib[a-z_]*\.a\(|crt[1in]\.o)' "$w/$c.map" | sort -u > "$w/$c.libs"; cat "$w/$c.libs"
  if ! grep -q "^$r/.*/libc\.a" "$w/$c.libs" || ! grep -q "^$r/.*/crt1\.o" "$w/$c.libs" || grep -v "^$r/" "$w/$c.libs" | grep -qv '/libgcc[_eh]*\.a'; then echo "$c: linked with another C library" >&2; exit 1; fi
done
ls -l "$w/bin"
