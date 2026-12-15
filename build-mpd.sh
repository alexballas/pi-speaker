#!/bin/sh
# Cross-compile a minimal MPD for the Pi Zero W (ARMv6, Raspbian trixie) on a Linux PC.
# Needs: clang, meson, ninja, llvm-strip, curl, rsync, ssh access to the Pi. No root needed
# on the PC: lld is unpacked from Ubuntu's package into the work dir.
#
#   ./build-mpd.sh user@raspberrypi.local [workdir]     -> deploy/mpd
#
# The Pi needs these headers once (they define the sysroot ABI):
#   sudo apt-get install libfmt-dev libcurl4-gnutls-dev libsystemd-dev libasound2-dev \
#        libavformat-dev libavcodec-dev libavutil-dev
set -eu
PI=${1:?usage: build-mpd.sh user@pi [workdir]}
W=${2:-${TMPDIR:-/tmp}/mpd-xbuild}
V=0.24.5
HERE=$(cd "$(dirname "$0")" && pwd)
mkdir -p "$W/sysroot/usr/lib" "$W/sysroot/usr/share" "$W/lld" "$W/src"
SYS=$W/sysroot

# 1. Sysroot: the Pi's headers, top-level libraries, GCC runtime and kernel uapi headers.
rsync -a --delete -e ssh --include='/*.so*' --include='/*.a' --include='/*.o' \
	--include='/pkgconfig/***' --exclude='/*/' --exclude='/*' \
	"$PI:/usr/lib/arm-linux-gnueabihf/" "$SYS/usr/lib/arm-linux-gnueabihf/"
rsync -a -e ssh "$PI:/usr/lib/gcc" "$PI:/usr/lib/linux" "$SYS/usr/lib/"
rsync -aL -e ssh "$PI:/usr/lib/ld-linux-armhf.so.3" "$SYS/usr/lib/"
rsync -a -e ssh "$PI:/usr/include" "$SYS/usr/"
rsync -a -e ssh "$PI:/usr/share/pkgconfig" "$SYS/usr/share/"
ln -sfn usr/lib "$SYS/lib"

# 2. lld, matching the local clang version.
CLANGV=$(clang --version | sed -n 's/.*clang version \([0-9]*\).*/\1/p' | head -1)
LLD=$W/lld/root/usr/lib/llvm-$CLANGV/bin/ld.lld
if [ ! -x "$LLD" ]; then
	(cd "$W/lld" && apt-get download "lld-$CLANGV" && dpkg -x lld-"$CLANGV"_*.deb root)
fi

# 3. Source, signature-checked (Max Kellermann, 0392335A78083894A4301C43236E8A58C6DB4512).
cd "$W/src"
if [ ! -d mpd-$V ]; then
	curl -sfLO https://www.musicpd.org/download/mpd/0.24/mpd-$V.tar.xz
	curl -sfLO https://www.musicpd.org/download/mpd/0.24/mpd-$V.tar.xz.sig
	G=$(mktemp -d)
	curl -sfL "https://keyserver.ubuntu.com/pks/lookup?op=get&search=0x0392335A78083894A4301C43236E8A58C6DB4512" |
		GNUPGHOME=$G gpg -q --import
	GNUPGHOME=$G gpg --verify mpd-$V.tar.xz.sig mpd-$V.tar.xz
	rm -rf "$G"
	tar xf mpd-$V.tar.xz
fi

# 4. Cross file and build.
F="'--target=arm-linux-gnueabihf', '-march=armv6kz', '-mfpu=vfp', '-mfloat-abi=hard', '--sysroot=$SYS'"
cat > "$W/cross-armv6.txt" <<EOF
[binaries]
c = ['clang', $F]
cpp = ['clang++', $F]
strip = 'llvm-strip'
pkg-config = 'pkg-config'

[built-in options]
c_link_args = ['--ld-path=$LLD']
cpp_link_args = ['--ld-path=$LLD']
# fmt 10.1's consteval format checks trip over newer clang; runtime behaviour is the same.
cpp_args = ['-DFMT_CONSTEVAL=']

[properties]
sys_root = '$SYS'
pkg_config_libdir = ['$SYS/usr/lib/arm-linux-gnueabihf/pkgconfig', '$SYS/usr/share/pkgconfig']

[host_machine]
system = 'linux'
cpu_family = 'arm'
cpu = 'armv6kz'
endian = 'little'
EOF
rm -rf "$W/build"
PKG_CONFIG_SYSROOT_DIR=$SYS meson setup "$W/build" "$W/src/mpd-$V" --cross-file "$W/cross-armv6.txt" \
	--buildtype=release -Db_ndebug=true -Dauto_features=disabled \
	-Ddocumentation=disabled -Dhtml_manual=false -Dmanpages=false -Dtest=false \
	-Ddatabase=false -Dneighbor=false -Ddsd=false -Dcue=false -Dinotify=false -Ddaemon=false \
	-Dsystemd=enabled -Dtcp=true -Dlocal_socket=true -Dipv6=enabled \
	-Depoll=true -Deventfd=true -Dsignalfd=true \
	-Dcurl=enabled -Dffmpeg=enabled -Dalsa=enabled
ninja -C "$W/build"
llvm-strip -o "$HERE/deploy/mpd" "$W/build/mpd"
readelf -A "$HERE/deploy/mpd" | grep -q "Tag_CPU_arch: v6" || { echo "not an ARMv6 binary" >&2; exit 1; }
echo "Built $HERE/deploy/mpd"
