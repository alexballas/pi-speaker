#!/bin/sh
# Build nqptp + shairport-sync (AirPlay 2) from source on Raspberry Pi OS.
# Both are pinned (they must agree on the shared-memory interface, smi11) and patched with
# patches/*.patch, so keep the patches/ directory next to this script. Re-runs start from
# clean sources: checkout -f, then apply the patches again.
set -eux
P=$(cd "$(dirname "$0")" && pwd)/patches
[ -f "$P/nqptp-select-timeout.patch" ] || { echo "pi-build.sh: copy patches/ next to this script" >&2; exit 1; }
NQPTP_COMMIT=ab8fb67483411640fd7f1e193889482f2421c37c          # 1.2.9, smi11
SHAIRPORT_COMMIT=c8ab4bd51e5f0a512b4aaae99593d849b76a3810      # 5.8.2, smi11
sudo apt-get update
sudo DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
	build-essential git autoconf automake libtool pkg-config xxd \
	libpopt-dev libconfig-dev libasound2-dev avahi-daemon libavahi-client-dev \
	libssl-dev libplist-dev libplist-utils libsodium-dev libgcrypt20-dev uuid-dev \
	libavutil-dev libavcodec-dev libavformat-dev libswresample-dev systemd-dev

# fetch DIR URL COMMIT: check out exactly COMMIT (shallow), discarding local changes.
fetch() {
	[ -d "$1/.git" ] || git init -q "$1"
	git -C "$1" cat-file -e "$3^{commit}" 2>/dev/null || git -C "$1" fetch -q --depth 1 "$2" "$3"
	git -C "$1" checkout -q -f "$3"
}

mkdir -p ~/src && cd ~/src
fetch nqptp https://github.com/mikebrady/nqptp.git "$NQPTP_COMMIT"
cd nqptp
git apply "$P/nqptp-select-timeout.patch" # select() sleeps until the next task, not 10 ms
autoreconf -fi
./configure --with-systemd-startup
make -j1
sudo make install

cd ~/src
fetch shairport-sync https://github.com/mikebrady/shairport-sync.git "$SHAIRPORT_COMMIT"
cd shairport-sync
git apply "$P/shairport-sync-idle-wakeups.patch" # no 10 ms polling threads when idle
autoreconf -fi
# No soxr: it only engages above 60 ms of output buffer and the dmix buffer is 27 ms, yet it
# costs a 1.5 s CPU benchmark at every start. Vernier interpolation (what runs today) is the
# default without it.
./configure --sysconfdir=/etc --with-alsa --with-avahi --with-ssl=openssl --with-airplay-2 \
	--with-systemd-startup
make -j1
sudo make install
echo BUILD-DONE
