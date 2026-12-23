#!/bin/sh
# Cross-compile a minimal MPD for the Pi Zero W (ARMv6, Raspbian trixie) on a Linux PC.
# Needs: clang, meson, ninja, make, llvm-ar/nm/ranlib/strip, curl, gpg, rsync, ssh access to the
# Pi. No root needed on the PC: lld is unpacked from Ubuntu's package into the work dir.
# FFmpeg is built here too, static and audio-only: Debian's shared one drags ~140 libraries
# (x264, x265, aom, rsvg, X11, bluray...) into MPD, about 1 s of relocations per start.
#
#   ./build-mpd.sh user@raspberrypi.local [workdir]     -> deploy/mpd, deploy/av/
#
# The Pi needs these headers once (they define the sysroot ABI):
#   sudo apt-get install libfmt-dev libcurl4-gnutls-dev libsystemd-dev libasound2-dev libsoxr-dev \
#     zlib1g-dev
set -eu
PI=${1:?usage: build-mpd.sh user@pi [workdir]}
W=${2:-${TMPDIR:-/tmp}/mpd-xbuild}
V=0.24.5
HERE=$(cd "$(dirname "$0")" && pwd)
mkdir -p "$W/sysroot/usr/lib" "$W/sysroot/usr/share" "$W/lld" "$W/src"
SYS=$W/sysroot

# 1. Sysroot: the Pi's headers, top-level libraries, GCC runtime and kernel uapi headers.
# (Not the biggest libraries, half of the total: nothing here uses them and the Zero's Wi-Fi is slow.)
rsync -a --delete -e ssh --exclude='/libLLVM*' --exclude='/libgallium*' --exclude='/libicudata*' \
	--exclude='/libz3*' --exclude='/libcodec2*' --include='/*.so*' --include='/*.a' --include='/*.o' \
	--include='/pkgconfig/***' --exclude='/*/' --exclude='/*' \
	"$PI:/usr/lib/arm-linux-gnueabihf/" "$SYS/usr/lib/arm-linux-gnueabihf/"
rsync -a -e ssh "$PI:/usr/lib/gcc" "$PI:/usr/lib/linux" "$SYS/usr/lib/"
rsync -aL -e ssh "$PI:/usr/lib/ld-linux-armhf.so.3" "$SYS/usr/lib/"
rsync -a -e ssh "$PI:/usr/include" "$SYS/usr/"
rsync -a -e ssh "$PI:/usr/share/pkgconfig" "$SYS/usr/share/"
ln -sfn usr/lib "$SYS/lib"
# Never let MPD find Debian's shared FFmpeg (it would load next to the static copy).
for p in libav libsw libpostproc; do rm -f "$SYS/usr/lib/arm-linux-gnueabihf/pkgconfig/$p"*.pc; done

# 2. lld, matching the local clang version.
CLANGV=$(clang --version | sed -n 's/.*clang version \([0-9]*\).*/\1/p' | head -1)
LLD=$W/lld/root/usr/lib/llvm-$CLANGV/bin/ld.lld
if [ ! -x "$LLD" ]; then
	(cd "$W/lld" && apt-get download "lld-$CLANGV" && dpkg -x lld-"$CLANGV"_*.deb root)
fi

# fetch URL SIGURL FINGERPRINT DIR: download a tarball, require a good signature made by
# exactly that key (whatever the keyserver returns), then unpack it via a temp dir so an
# interrupted run never leaves a half-extracted DIR that later runs would trust.
fetch() {
	t=${1##*/}
	curl -sfLO "$1"
	curl -sfL -o "$t.sig" "$2"
	G=$(mktemp -d)
	curl -sfL "https://keyserver.ubuntu.com/pks/lookup?op=get&search=0x$3" | GNUPGHOME=$G gpg -q --import
	GNUPGHOME=$G gpg --status-fd 1 --verify "$t.sig" "$t" 2>/dev/null |
		grep -q "^\[GNUPG:\] VALIDSIG $3 " || { rm -rf "$G"; echo "bad signature on $t" >&2; exit 1; }
	rm -rf "$G" "$4.tmp"
	mkdir "$4.tmp"
	tar xf "$t" -C "$4.tmp"
	mv "$4.tmp/$4" "$4"
	rm -rf "$4.tmp"
}

# 3. Source, signature-checked (Max Kellermann).
cd "$W/src"
[ -d mpd-$V ] || fetch https://www.musicpd.org/download/mpd/0.24/mpd-$V.tar.xz \
	https://www.musicpd.org/download/mpd/0.24/mpd-$V.tar.xz.sig \
	0392335A78083894A4301C43236E8A58C6DB4512 mpd-$V

# 3b. FFmpeg 7.1 (same major as Debian's libavcodec61), signature-checked (FFmpeg release
# signing key, FCF986EA15E6E293A5644F10B4322F04D67658D8), as static audio-only libraries.
# MPD feeds FFmpeg through its own AVIO with curl doing the network, so no protocols: only
# the URL schemes MPD's "ffmpeg" input plugin added (rtsp, rtp, srtp, mms, hls) go away.
# The format list is wider than MP3/AAC/FLAC/Ogg/Opus/WAV/ALAC so that what DLNA servers
# serve keeps playing: WMA, APE, WavPack, AC3/E-AC3, DTS, TrueHD, Musepack, TAK, Shorten,
# AIFF, CAF, DSF/DFF. Decoded PCM is bit-identical to Debian's 7.1.6 build.
FV=7.1.6
[ -d ffmpeg-$FV ] || fetch https://ffmpeg.org/releases/ffmpeg-$FV.tar.xz \
	https://ffmpeg.org/releases/ffmpeg-$FV.tar.xz.asc \
	FCF986EA15E6E293A5644F10B4322F04D67658D8 ffmpeg-$FV
# Plain shell flags (F below is meson-quoted). Installed into the sysroot under /opt so that
# PKG_CONFIG_SYSROOT_DIR maps its .pc paths like the Pi's own.
SF="--target=arm-linux-gnueabihf -march=armv6kz -mfpu=vfp -mfloat-abi=hard --sysroot=$SYS"
FF=/opt/ffmpeg
rm -rf "$W/ffbuild" "$SYS$FF"
mkdir -p "$W/ffbuild"
cd "$W/ffbuild"
"$W/src/ffmpeg-$FV/configure" --prefix=$FF --enable-cross-compile --arch=arm --cpu=arm1176jzf-s \
	--target-os=linux --cc=clang --cxx=clang++ --host-cc=clang --ar=llvm-ar --nm=llvm-nm \
	--ranlib=llvm-ranlib --strip=llvm-strip \
	--extra-cflags="$SF" --extra-ldflags="$SF --ld-path=$LLD" \
	--enable-static --disable-shared --enable-pic --enable-pthreads --disable-debug \
	--disable-programs --disable-doc --disable-network --disable-autodetect --disable-everything \
	--disable-avdevice --disable-avfilter --disable-swscale --disable-postproc --enable-zlib \
	--enable-decoder=mp3float,mp3,mp2float,mp1float,aac,aac_latm,alac,flac,vorbis,opus,wavpack,ape \
	--enable-decoder=wmav1,wmav2,wmapro,wmalossless,ac3,eac3,dca,truehd,mlp,tta,tak,shorten,mpc7,mpc8 \
	--enable-decoder=pcm_s8,pcm_u8,pcm_s16le,pcm_s16be,pcm_s24le,pcm_s24be,pcm_s32le,pcm_s32be \
	--enable-decoder=pcm_f32le,pcm_f32be,pcm_f64le,pcm_f64be,pcm_alaw,pcm_mulaw \
	--enable-decoder=dsd_lsbf,dsd_msbf,dsd_lsbf_planar,dsd_msbf_planar,dst \
	--enable-decoder=mjpeg,png,bmp \
	--enable-demuxer=mp3,aac,loas,flac,ogg,mov,wav,w64,aiff,caf,au,ape,wv,asf,ac3,eac3,dts \
	--enable-demuxer=truehd,matroska,tta,tak,shorten,mpc,mpc8,dsf,iff \
	--enable-parser=mpegaudio,aac,aac_latm,flac,vorbis,opus,ac3,dca,mlp,tak
# (libswresample stays: FFmpeg's Opus decoder needs it.) The image decoders are for cover
# art: MP3 (ID3 APIC) and M4A (covr) show it as an attached-picture stream, and without a
# decoder avformat_find_stream_info cannot size it, so it reads 5 s of audio (max_analyze_
# duration) and logs a warning before every such track starts, instead of ~50 frames.
# The ARM11 has ARMv6 and VFPv2 but neither NEON nor Thumb-2. FFmpeg may use ARMv6/VFP asm
# unconditionally (_EXTERNAL 1) and NEON/ARMv6T2 code only behind its runtime CPU check
# (HAVE_NEON stays 1 on Linux, as in Debian's build: those paths are never selected here).
for d in 'HAVE_ARMV6 1' 'HAVE_VFP 1' 'HAVE_ARMV6_EXTERNAL 1' 'HAVE_VFP_EXTERNAL 1' \
	'HAVE_ARMV6T2_EXTERNAL 0' 'HAVE_NEON_EXTERNAL 0' 'HAVE_NEON_INLINE 0' \
	'CONFIG_RUNTIME_CPUDETECT 1' 'HAVE_PTHREADS 1' 'CONFIG_OPUS_DECODER 1' \
	'CONFIG_MJPEG_DECODER 1' 'CONFIG_PNG_DECODER 1'; do
	grep -qh "^#define $d\$" config.h config_components.h || { echo "FFmpeg config lacks '$d'" >&2; exit 1; }
done
make -j"$(nproc)"
make install DESTDIR="$SYS" >/dev/null

# 4. Cross file and build.
F="'--target=arm-linux-gnueabihf', '-march=armv6kz', '-mfpu=vfp', '-mfloat-abi=hard', '--sysroot=$SYS'"
cat > "$W/cross-armv6.txt" <<EOF
[binaries]
c = ['clang', $F]
cpp = ['clang++', $F]
strip = 'llvm-strip'
pkg-config = 'pkg-config'

[built-in options]
# Static FFmpeg's own dependencies (zlib and libm stay shared; curl loads them anyway).
c_link_args = ['--ld-path=$LLD', '-lz', '-lm']
cpp_link_args = ['--ld-path=$LLD', '-lz', '-lm']
# fmt 10.1's consteval format checks trip over newer clang; runtime behaviour is the same.
cpp_args = ['-DFMT_CONSTEVAL=']

[properties]
sys_root = '$SYS'
pkg_config_libdir = ['$SYS$FF/lib/pkgconfig', '$SYS/usr/lib/arm-linux-gnueabihf/pkgconfig', '$SYS/usr/share/pkgconfig']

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
	-Dcurl=enabled -Dffmpeg=enabled -Dalsa=enabled -Dsoxr=enabled
ninja -C "$W/build"
llvm-strip -o "$HERE/deploy/mpd" "$W/build/mpd"
readelf -A "$HERE/deploy/mpd" | grep -q "Tag_CPU_arch: v6" || { echo "not an ARMv6 binary" >&2; exit 1; }
if readelf -d "$HERE/deploy/mpd" | grep -E 'NEEDED.*lib(av|sw|postproc)'; then
	echo "MPD links a shared FFmpeg" >&2; exit 1
fi
echo "Built $HERE/deploy/mpd"

# 5. The same FFmpeg as shared libraries for shairport-sync, which loads them through its unit
# (install.sh). It only decodes AAC, ALAC and PCM, but Debian's libavcodec.so.61 brings in
# ~100 more libraries: at boot, reading them all kept AirPlay from answering for ~5 s after
# the network was up. Same version, so the same ABI; its AAC and ALAC output is bit-identical.
rm -rf "$W/avbuild" "$W/avout" "$HERE/deploy/av"
mkdir -p "$W/avbuild" "$HERE/deploy/av"
cd "$W/avbuild"
"$W/src/ffmpeg-$FV/configure" --prefix=/av --enable-cross-compile --arch=arm --cpu=arm1176jzf-s \
	--target-os=linux --cc=clang --cxx=clang++ --host-cc=clang --ar=llvm-ar --nm=llvm-nm \
	--ranlib=llvm-ranlib --strip=llvm-strip \
	--extra-cflags="$SF" --extra-ldflags="$SF --ld-path=$LLD" \
	--disable-static --enable-shared --enable-pic --enable-pthreads --disable-debug \
	--disable-programs --disable-doc --disable-network --disable-autodetect --disable-everything \
	--disable-avdevice --disable-avfilter --disable-avformat --disable-swscale --disable-postproc \
	--enable-decoder=aac,alac,pcm_s16be
for d in 'HAVE_ARMV6T2_EXTERNAL 0' 'HAVE_NEON_EXTERNAL 0' 'HAVE_NEON_INLINE 0' \
	'CONFIG_AAC_DECODER 1' 'CONFIG_ALAC_DECODER 1' 'CONFIG_PCM_S16BE_DECODER 1'; do
	grep -qh "^#define $d\$" config.h config_components.h || { echo "FFmpeg config lacks '$d'" >&2; exit 1; }
done
make -j"$(nproc)"
make install DESTDIR="$W/avout" >/dev/null
for l in libavcodec.so.61 libavutil.so.59 libswresample.so.5; do
	llvm-strip --strip-unneeded -o "$HERE/deploy/av/$l" "$W/avout/av/lib/$l"
done
echo "Built $HERE/deploy/av"
