#!/bin/sh
# Install the speaker add-ons (UPnP/DLNA renderer, Bluetooth A2DP sink, web UI) on top of
# the AirPlay 2 build from pi-build.sh. Run from this directory with sudo. Idempotent.
set -eu
cd "$(dirname "$0")"
[ "$(id -u)" = 0 ] || { echo "run with sudo" >&2; exit 1; }

# upmpdcli is not in Raspbian: use its author's repository (ARMv6 builds for Raspbian).
install -m 0644 lesbonscomptes.gpg /usr/share/keyrings/lesbonscomptes.gpg
printf '%s\n' "Types: deb" \
	"URIs: https://www.lesbonscomptes.com/upmpdcli/downloads/raspbian/" \
	"Suites: trixie" "Components: main" \
	"Signed-By: /usr/share/keyrings/lesbonscomptes.gpg" > /etc/apt/sources.list.d/upmpdcli.sources
apt-get update -q
# MPD itself is our own minimal build (deploy/mpd, see build-mpd.sh); these are its libraries.
DEBIAN_FRONTEND=noninteractive apt-get install -y -q --no-install-recommends \
	upmpdcli bluez alsa-utils libsbc1 libdbus-1-3 \
	libfmt10 libcurl3t64-gnutls libasound2t64 libsoxr0 libsystemd0 zlib1g

# Purge packages plus only the dependencies that this purge orphans (never pre-existing
# orphans: they are not ours to remove).
orphans() { apt-get -s autoremove 2>/dev/null | awk '/^Remv/{print $2}' | sort > "$1"; }
purge_own() {
	T=$(mktemp -d)
	orphans "$T/before"
	DEBIAN_FRONTEND=noninteractive apt-get purge -y -q "$@"
	orphans "$T/after"
	new=$(comm -13 "$T/before" "$T/after")
	rm -rf "$T"
	[ -z "$new" ] || DEBIAN_FRONTEND=noninteractive apt-get purge -y -q $new
}

# Debian's MPD links 326 libraries and takes ~19 s to start on a Pi Zero; use our own build.
if dpkg -s mpd >/dev/null 2>&1; then
	systemctl disable --now mpd.service mpd.socket 2>/dev/null || true
	systemctl unmask mpd.socket 2>/dev/null || true
	rm -rf /etc/systemd/system/mpd.service.d
	purge_own mpd
fi
getent passwd mpd >/dev/null || useradd -r -M -g audio -d /nonexistent -s /usr/sbin/nologin mpd

# Earlier versions used gmediarender (GStreamer); remove it.
if dpkg -s gmediarender >/dev/null 2>&1; then
	systemctl disable --now gmediarender.service 2>/dev/null || true
	rm -f /etc/systemd/system/gmediarender.service /etc/speaker/upnp.env
	purge_own gmediarender gstreamer1.0-plugins-base gstreamer1.0-plugins-good \
		gstreamer1.0-alsa gstreamer1.0-libav
	userdel gmediarender 2>/dev/null || true
	rm -rf /var/cache/gmediarender
fi

# One-time backup of everything speakerd will start generating.
B=/root/speakerd-backup
if [ ! -d $B ]; then
	mkdir -p $B
	for f in /etc/shairport-sync.conf /etc/asound.conf /boot/firmware/config.txt /etc/bluetooth/main.conf; do
		[ -f "$f" ] && cp -a "$f" $B/
	done
fi

install -m 0755 speakerd /usr/local/bin/speakerd
install -m 0755 mpd /usr/local/bin/mpd
# Audio-only FFmpeg libraries for shairport-sync instead of Debian's (see build-mpd.sh).
if [ -d av ]; then
	install -d /usr/local/lib/speaker-av /etc/systemd/system/shairport-sync.service.d
	install -m 0644 av/*.so.* /usr/local/lib/speaker-av/
	printf '[Service]\nEnvironment=LD_LIBRARY_PATH=/usr/local/lib/speaker-av\n' \
		> /etc/systemd/system/shairport-sync.service.d/speaker-av.conf
fi
install -m 0755 speaker-bt /usr/local/bin/speaker-bt
# Earlier versions received Bluetooth with BlueALSA, a regulator and an agent in speakerd.
# speaker-bt does all of it, and two receivers must not both register with BlueZ. The
# bluez-alsa-utils package stays installed, disabled: remove it with apt-get if you like.
for u in speaker-bt-agent.service bluealsa-aplay.service bluealsa.service; do
	systemctl disable --now $u 2>/dev/null || true
done
rm -rf /etc/systemd/system/bluealsa.service.d /etc/systemd/system/bluealsa-aplay.service.d \
	/etc/systemd/system/speaker-bt-agent.service /usr/local/lib/speaker \
	/usr/local/bin/bluealsa-aplay /etc/speaker/bluealsa-aplay.env /etc/speaker/bt-volume-aplay
# A mask (symlink to /dev/null) left by older versions would swallow our mpd.socket.
[ -L /etc/systemd/system/mpd.socket ] && rm -f /etc/systemd/system/mpd.socket
install -m 0644 speakerd.socket speakerd.service speaker-bt.service speaker-bt-start.service \
	upmpdcli.service mpd.service mpd.socket /etc/systemd/system/
install -m 0644 speaker-http.avahi.service /etc/avahi/services/speaker-http.service

# Show up as a loudspeaker, and let a phone that forgot us pair again without fuss.
sed -i -E 's/^#?Class = .*/Class = 0x200414/; s/^#?JustWorksRepairing = .*/JustWorksRepairing = always/' /etc/bluetooth/main.conf

# First run: seed the settings from the existing shairport-sync config.
if [ ! -f /etc/speaker/speaker.conf ]; then
	mkdir -p /etc/speaker
	S=$B/shairport-sync.conf
	name=$(sed -n 's/^[[:space:]]*name = "\([^"]*\)".*/\1/p' $S 2>/dev/null | head -1)
	out=$(sed -n 's/^[[:space:]]*output_device = "hw:\([A-Za-z0-9_]*\)".*/\1/p' $S 2>/dev/null | head -1)
	mix=$(sed -n 's/^[[:space:]]*mixer_control_name = "\([^"]*\)".*/\1/p' $S 2>/dev/null | head -1)
	cat > /etc/speaker/speaker.conf <<EOF
NAME="${name:-Pi Speaker}"
AIRPLAY=1
UPNP=1
BLUETOOTH=1
OUTPUT="${out}"
MIXER="${mix}"
DAC_OVERLAY=""
EOF
fi

systemctl daemon-reload
rm -f /etc/modules-load.d/speaker-bluetooth.conf
# A web UI still running the old binary would apply settings with the old code; the socket
# starts the new one on the next request.
systemctl stop speakerd.service 2>/dev/null || true
# Pick up new binaries (interrupts playback for a moment).
systemctl try-restart speaker-bt.service mpd.service shairport-sync.service
systemctl enable --now speakerd.socket
/usr/local/bin/speakerd apply
echo "Done. Web UI: http://$(hostname).local/"
