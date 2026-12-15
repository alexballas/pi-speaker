#!/bin/sh
# Build nqptp + shairport-sync (AirPlay 2) from source on Raspberry Pi OS.
set -eux
sudo apt-get update
sudo DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
	build-essential git autoconf automake libtool pkg-config xxd \
	libpopt-dev libconfig-dev libasound2-dev avahi-daemon libavahi-client-dev \
	libssl-dev libsoxr-dev libplist-dev libplist-utils libsodium-dev libgcrypt20-dev uuid-dev \
	libavutil-dev libavcodec-dev libavformat-dev libswresample-dev systemd-dev
mkdir -p ~/src && cd ~/src
[ -d nqptp ] || git clone --depth 1 https://github.com/mikebrady/nqptp.git
cd nqptp
autoreconf -fi
./configure --with-systemd-startup
make -j1
sudo make install
cd ~/src
[ -d shairport-sync ] || git clone --depth 1 https://github.com/mikebrady/shairport-sync.git
cd shairport-sync
autoreconf -fi
./configure --sysconfdir=/etc --with-alsa --with-pipe --with-stdout --with-soxr \
	--with-avahi --with-ssl=openssl --with-airplay-2 --with-systemd-startup
make -j1
sudo make install
echo BUILD-DONE
