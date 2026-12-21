#!/bin/sh
# Build bluealsa-aplay (BlueALSA's player) from source on Raspberry Pi OS, at the version of
# Debian's bluez-alsa-utils (4.3.1) and patched with patches/bluealsa-aplay-prebuffer.patch,
# so keep the patches/ directory next to this script. Installs /usr/local/bin/bluealsa-aplay;
# Debian's /usr/bin/bluealsa-aplay stays as it is (the daemon, bluealsa, is Debian's too).
# Only the player's own ten source files are compiled, straight with cc: its autoconf build
# would want the whole daemon's dependencies. ~2 min on a Pi Zero W. Re-runs start from
# clean sources. libbluetooth-dev must match libbluetooth3, so apt may upgrade bluez with it
# and restart bluetoothd (senders reconnect); bluealsa-aplay itself is restarted by
# install.sh, or: sudo systemctl restart bluealsa-aplay
set -eux
P=$(cd "$(dirname "$0")" && pwd)/patches
[ -f "$P/bluealsa-aplay-prebuffer.patch" ] || { echo "pi-build-aplay.sh: copy patches/ next to this script" >&2; exit 1; }
BLUEALSA_COMMIT=f11569451b98a765adf9abc081632bb013f89f57       # v4.3.1
sudo apt-get update
sudo DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
	build-essential git pkg-config libasound2-dev libdbus-1-dev libbluetooth-dev

mkdir -p ~/src && cd ~/src
[ -d bluez-alsa/.git ] || git init -q bluez-alsa
cd bluez-alsa
git cat-file -e "$BLUEALSA_COMMIT^{commit}" 2>/dev/null ||
	git fetch -q --depth 1 https://github.com/arkq/bluez-alsa.git "$BLUEALSA_COMMIT"
git checkout -q -f "$BLUEALSA_COMMIT"
git apply "$P/bluealsa-aplay-prebuffer.patch" # collect 100 ms before a stream's first write
# DEBUG: like Debian's build, log underruns and stream events (bench.sh counts them).
cc -O2 -D_GNU_SOURCE -DDEBUG=1 -DPACKAGE_VERSION='"v4.3.1"' -Isrc \
	$(pkg-config --cflags alsa dbus-1 bluez) -o bluealsa-aplay \
	src/shared/a2dp-codecs.c src/shared/dbus-client.c src/shared/dbus-client-pcm.c \
	src/shared/ffb.c src/shared/log.c src/shared/nv.c \
	utils/aplay/alsa-mixer.c utils/aplay/alsa-pcm.c utils/aplay/dbus.c utils/aplay/aplay.c \
	$(pkg-config --libs alsa dbus-1 bluez) -lm -lpthread
sudo install -m 0755 bluealsa-aplay /usr/local/bin/bluealsa-aplay
echo BUILD-DONE
