#!/bin/sh
# Cross-compile the Bluetooth receiver (btd/, Rust) for the Pi Zero W (ARMv6) on a Linux PC.
# Needs: cargo with the arm-unknown-linux-gnueabihf target (rustup target add ...), clang,
# rsync, pkg-config, ssh access to the Pi. The linker is the lld that ships with Rust.
#
#   ./build-bt.sh user@raspberrypi.local     -> deploy/speaker-bt
#   ./build-bt.sh test                       unit tests, on this PC
#
# The Pi needs libasound2-dev and libdbus-1-dev once (libsbc1 comes with bluez-alsa-utils or
# on its own). The libraries are copied once; delete ~/.cache/pi-speaker-bt to refresh them.
set -eu
PI=${1:?usage: build-bt.sh user@pi | test}
HERE=$(cd "$(dirname "$0")" && pwd)
W=${XDG_CACHE_HOME:-$HOME/.cache}/pi-speaker-bt
export CARGO_TARGET_DIR="$W/target"

if [ "$PI" = test ]; then
	# Distributions put the unversioned libsbc.so in a -dev package; link to the library itself.
	mkdir -p "$W/hostlib"
	SBC=$(ldconfig -p | sed -n 's/.*libsbc\.so\.1 .*x86-64.* => //p' | head -1)
	[ -z "$SBC" ] || ln -sf "$SBC" "$W/hostlib/libsbc.so"
	export CARGO_TARGET_DIR="$W/target-test"
	RUSTFLAGS="-L native=$W/hostlib" exec cargo test --manifest-path "$HERE/btd/Cargo.toml"
fi

SYS=$W/sysroot
A=usr/lib/arm-linux-gnueabihf
if [ ! -e "$SYS/.complete" ]; then
	mkdir -p "$SYS/$A" "$SYS/usr/lib/gcc"
	rsync -aR "$PI:/$A/./crt1.o" ":/$A/./Scrt1.o" ":/$A/./crti.o" ":/$A/./crtn.o" \
		":/$A/./libc.so" ":/$A/./libc.so.6" ":/$A/./libc_nonshared.a" \
		":/$A/./libm.so" ":/$A/./libm.so.6" ":/$A/./libdl.a" ":/$A/./libpthread.a" \
		":/$A/./librt.a" ":/$A/./libutil.a" ":/$A/./libgcc_s.so.1" \
		":/$A/./libasound.so*" ":/$A/./libdbus-1.so*" ":/$A/./libsbc.so.1*" \
		":/$A/./pkgconfig/alsa.pc" ":/$A/./pkgconfig/dbus-1.pc" "$SYS/$A/"
	rsync -a --include='/14/' --include='/14/libgcc*' --include='/14/crt*.o' --exclude='*' \
		"$PI:/usr/lib/gcc/arm-linux-gnueabihf/" "$SYS/usr/lib/gcc/arm-linux-gnueabihf/"
	rsync -aL "$PI:/usr/lib/ld-linux-armhf.so.3" "$SYS/usr/lib/"
	ln -sfn usr/lib "$SYS/lib"
	ln -sf libsbc.so.1 "$SYS/$A/libsbc.so"
	sed -i '/^Requires.private/d' "$SYS/$A/pkgconfig/"*.pc # static linking only
	touch "$SYS/.complete"
fi

LLD=$(find "$(rustc --print sysroot)" -path '*gcc-ld/ld.lld' | head -1)
[ -n "$LLD" ] || { echo "Rust's bundled lld not found" >&2; exit 1; }
export PKG_CONFIG_ALLOW_CROSS=1 PKG_CONFIG_SYSROOT_DIR="$SYS" PKG_CONFIG_LIBDIR="$SYS/$A/pkgconfig"
export CARGO_TARGET_ARM_UNKNOWN_LINUX_GNUEABIHF_LINKER=clang
export CARGO_TARGET_ARM_UNKNOWN_LINUX_GNUEABIHF_RUSTFLAGS="-C target-cpu=arm1176jzf-s \
-C link-arg=--target=arm-linux-gnueabihf -C link-arg=--sysroot=$SYS -C link-arg=--ld-path=$LLD \
-L native=$SYS/$A"
cargo build --release --target arm-unknown-linux-gnueabihf --manifest-path "$HERE/btd/Cargo.toml"
install -m 0755 "$CARGO_TARGET_DIR/arm-unknown-linux-gnueabihf/release/speaker-bt" "$HERE/deploy/speaker-bt"
ls -l "$HERE/deploy/speaker-bt"
