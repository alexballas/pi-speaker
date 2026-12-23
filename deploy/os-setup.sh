#!/bin/sh
# Base OS setup for the speaker, on a fresh Raspberry Pi OS Lite (trixie) for the Zero W.
# Run it first, before pi-build.sh / install.sh / boot-tune.sh (see README: Replicate from
# scratch). Idempotent; changes take effect at the next reboot.
#
#   sudo ./os-setup.sh [--ssid NAME --psk PASSWORD [--hidden]] [--country CC]
#   sudo ./os-setup.sh --check     report what would change, change nothing (exit 1 if any)
#   sudo ./os-setup.sh --undo      give Wi-Fi back to NetworkManager, unmask/re-enable units
#
# What it does, and why:
# - Wi-Fi via systemd-networkd + wpa_supplicant@wlan0 instead of NetworkManager. NM (and the
#   netplan generator it runs) costs seconds of CPU on every boot on the one core. The
#   network is the one NetworkManager is connected to now (Raspberry Pi Imager's), unless
#   --ssid/--psk name another (WPA2-Personal). wpa_supplicant checks the new configuration
#   before NM is turned off, and for the first boot after the switch a watchdog brings
#   NetworkManager back if wlan0 gets no address within 3 minutes. /etc/resolv.conf becomes
#   a plain file with the current name servers (nothing else maintains it without
#   NetworkManager or systemd-resolved).
# - config.txt (top section): no onboard audio, no camera/display auto-detection, no
#   initramfs, no GPU (KMS) driver, no splash, no boot delay. cmdline.txt: quiet boot.
# - Loads the Wi-Fi driver early (modules-load.d) instead of waiting for udev coldplug.
# - Turns Wi-Fi power saving off whenever wlan0 appears (a udev rule): the radio is shared
#   with Bluetooth, and a speaker has no battery to save.
# - Masks and disables what a headless speaker does not use: console/keyboard setup,
#   EEPROM updates (the Zero W has none), binfmt, the netplan generator, the apt/man-db/
#   e2scrub timers, udisks2, systemd-networkd-wait-online (the receivers wait for wlan0
#   themselves).
# - Purges cloud-init (it only applies Imager's settings on the first boot).
set -eu
CHECK=0 UNDO=0 SSID="" PSK="" COUNTRY="" HIDDEN=0
while [ $# -gt 0 ]; do
	case $1 in
	--check) CHECK=1 ;;
	--undo) UNDO=1 ;;
	--ssid) SSID=$2; shift ;;
	--psk) PSK=$2; shift ;;
	--hidden) HIDDEN=1 ;;
	--country) COUNTRY=$2; shift ;;
	*) echo "usage: $0 [--check|--undo] [--ssid NAME --psk PASSWORD [--hidden]] [--country CC]" >&2; exit 2 ;;
	esac
	shift
done
[ "$(id -u)" = 0 ] || { echo "run with sudo" >&2; exit 1; }
[ -z "$PSK" ] || [ -n "$SSID" ] || { echo "--psk needs --ssid" >&2; exit 2; }

# Paths can be overridden (for testing against copies).
CFG=${CFG:-/boot/firmware/config.txt} CMD=${CMD:-/boot/firmware/cmdline.txt}
WPA=${WPA:-/etc/wpa_supplicant/wpa_supplicant-wlan0.conf} NET=${NET:-/etc/systemd/network/25-wlan0.network}
RESOLV=${RESOLV:-/etc/resolv.conf} PSRULE=${PSRULE:-/etc/udev/rules.d/70-wifi-powersave.rules}
MASK="console-setup.service keyboard-setup.service rpi-eeprom-update.service systemd-binfmt.service proc-sys-fs-binfmt_misc.automount"
OFF="apt-daily.timer apt-daily-upgrade.timer man-db.timer e2scrub_all.timer udisks2.service systemd-networkd-wait-online.service"
GUARD=/etc/systemd/system/speaker-net-guard.service ARMED=/var/lib/speaker/net-guard-armed
pending=0
todo() { pending=1; printf '  would: %s\n' "$*"; }
ok() { [ $CHECK = 1 ] && printf '  ok: %s\n' "$*" || true; }
enabled() { case $(systemctl is-enabled "$1" 2>/dev/null || true) in enabled|enabled-runtime) return 0 ;; esac; return 1; }

if [ $UNDO = 1 ]; then
	if ! ls /etc/NetworkManager/system-connections/*.nmconnection >/dev/null 2>&1; then
		echo "NetworkManager has no saved connection: add one first (nmcli connection add ...)," >&2
		echo "or the Pi would have no network after the reboot." >&2
		exit 1
	fi
	systemctl enable NetworkManager.service NetworkManager-wait-online.service 2>/dev/null || true
	systemctl disable wpa_supplicant@wlan0.service systemd-networkd.service systemd-networkd.socket 2>/dev/null || true
	for u in $MASK; do systemctl unmask "$u" 2>/dev/null || true; done
	for u in $OFF; do systemctl enable "$u" 2>/dev/null || true; done
	rm -f "$PSRULE" /etc/modules-load.d/brcmfmac.conf /etc/systemd/system-generators/netplan
	echo "NetworkManager is back on the next boot. config.txt/cmdline.txt, resolv.conf and the"
	echo "cloud-init purge are not undone. Reboot to apply."
	exit 0
fi

echo "== Wi-Fi: systemd-networkd + wpa_supplicant@wlan0"
switching=0
enabled NetworkManager.service && switching=1
if [ -z "$SSID" ] && ! grep -q "network={" "$WPA" 2>/dev/null; then
	# Take the Wi-Fi connection NetworkManager is using now (Raspberry Pi Imager's).
	if command -v nmcli >/dev/null && nmcli -t general status >/dev/null 2>&1; then
		uuid=$(nmcli -t -g UUID,TYPE connection show --active | sed -n 's/:802-11-wireless$//p' | head -1)
		if [ -n "$uuid" ]; then
			SSID=$(nmcli -e no -g 802-11-wireless.ssid connection show "$uuid")
			PSK=$(nmcli -e no -s -g 802-11-wireless-security.psk connection show "$uuid")
			km=$(nmcli -e no -g 802-11-wireless-security.key-mgmt connection show "$uuid")
			case $(nmcli -e no -g 802-11-wireless.hidden connection show "$uuid") in yes|true) HIDDEN=1 ;; esac
			[ "$km" = wpa-psk ] || { printf "the active network uses '%s', not WPA2-Personal: pass --ssid/--psk\n" "$km" >&2; exit 1; }
		fi
	fi
	[ -n "$SSID" ] || { echo "no Wi-Fi network to take over (NetworkManager is not connected): pass --ssid and --psk" >&2; exit 1; }
fi
if [ -z "$COUNTRY" ]; then
	COUNTRY=$(sed -n 's/.*cfg80211.ieee80211_regdom=\([A-Z][A-Z]\).*/\1/p' "$CMD")
	[ -n "$COUNTRY" ] || COUNTRY=$(sed -n 's/^country=//p' "$WPA" 2>/dev/null || true)
	if [ -z "$COUNTRY" ] && command -v iw >/dev/null; then
		COUNTRY=$(iw reg get 2>/dev/null | sed -n 's/^country \([A-Z][A-Z]\).*/\1/p' | head -1)
	fi
fi
if [ -n "$SSID" ]; then
	[ -n "$PSK" ] || { printf "no password for '%s': pass --psk\n" "$SSID" >&2; exit 1; }
	[ -n "$COUNTRY" ] || { echo "no Wi-Fi country: pass --country (e.g. GR)" >&2; exit 1; }
	# SSID and key in hex: no quoting or comment rule of the config format can touch them.
	ssidhex=$(printf %s "$SSID" | od -An -v -tx1 | tr -d ' \n')
	if printf %s "$PSK" | grep -qxE '[0-9a-fA-F]{64}'; then pskhex=$PSK
	else
		[ ${#PSK} -ge 8 ] && [ ${#PSK} -le 63 ] || { echo "a WPA2 password has 8 to 63 characters" >&2; exit 1; }
		pskhex=$(printf %s "$PSK" | wpa_passphrase "$SSID" 2>/dev/null | sed -n 's/^\tpsk=//p')
	fi
	[ -n "$pskhex" ] || { echo "wpa_passphrase failed" >&2; exit 1; }
	scan=""; [ $HIDDEN = 1 ] && scan="	scan_ssid=1
"
	want="ctrl_interface=DIR=/run/wpa_supplicant GROUP=netdev
update_config=0
country=$COUNTRY
p2p_disabled=1

network={
	ssid=$ssidhex
${scan}	psk=$pskhex
	key_mgmt=WPA-PSK
}"
	if [ "$(cat "$WPA" 2>/dev/null)" = "$want" ]; then ok "$WPA"
	elif [ $CHECK = 1 ]; then todo "write $WPA for '$SSID'"
	else
		install -d "$(dirname "$WPA")"
		tmp=$(mktemp "$WPA.XXXXXX"); chmod 600 "$tmp"; printf '%s\n' "$want" > "$tmp"
		if wpa_supplicant -c "$tmp" -i nonexistent0 -dd 2>&1 | grep -q "Failed to read or parse"; then
			rm -f "$tmp"; echo "wpa_supplicant cannot read the generated configuration; nothing changed" >&2; exit 1
		fi
		mv "$tmp" "$WPA"; printf "  wrote %s ('%s', %s)\n" "$WPA" "$SSID" "$COUNTRY"
	fi
elif grep -q "network={" "$WPA" 2>/dev/null; then
	ok "$WPA (existing network, kept)"
fi
if [ -f "$WPA" ] && [ "$(stat -c %a "$WPA")" != 600 ]; then
	if [ $CHECK = 1 ]; then todo "chmod 600 $WPA"; else chmod 600 "$WPA"; fi
fi
want='[Match]
Name=wlan0

[Network]
DHCP=ipv4
LinkLocalAddressing=ipv6
IPv6AcceptRA=no

[DHCPv4]
ClientIdentifier=mac
UseDomains=no'
if [ "$(cat "$NET" 2>/dev/null)" = "$want" ]; then ok "$NET"
elif [ $CHECK = 1 ]; then todo "write $NET"
else install -d "$(dirname "$NET")"; printf '%s\n' "$want" > "$NET"; echo "  wrote $NET"; fi
# DNS: without NetworkManager or systemd-resolved nothing maintains resolv.conf.
if { [ -L "$RESOLV" ] || grep -q "NetworkManager" "$RESOLV" 2>/dev/null; } && ! grep -q "^# Static" "$RESOLV" 2>/dev/null; then
	if [ $CHECK = 1 ]; then todo "make $RESOLV a static file with the current name servers"
	else
		ns=$(grep "^nameserver" "$(readlink -f "$RESOLV")" 2>/dev/null || true)
		[ -n "$ns" ] || ns="nameserver $(ip -4 route show default | awk '{print $3; exit}')"
		tmp=$(mktemp "$(dirname "$RESOLV")/resolv.conf.XXXXXX")
		printf '# Static: NetworkManager replaced by systemd-networkd (deploy/os-setup.sh)\n%s\n' "$ns" > "$tmp"
		chmod 644 "$tmp"; mv "$tmp" "$RESOLV"; echo "  $RESOLV: $(echo "$ns" | tr '\n' ' ')"
	fi
else ok "$RESOLV static"; fi
for u in systemd-networkd.service wpa_supplicant@wlan0.service; do
	if enabled "$u"; then ok "$u enabled"
	elif [ $CHECK = 1 ]; then todo "enable $u"; else systemctl enable "$u"; fi
done
for u in NetworkManager.service NetworkManager-wait-online.service wpa_supplicant.service; do
	if enabled "$u"; then
		if [ $CHECK = 1 ]; then todo "disable $u"; else systemctl disable "$u"; fi
	else ok "$u off"; fi
done
# First boot after the switch: if wlan0 has no IPv4 address after 3 minutes, bring
# NetworkManager back and reboot, so a headless Pi never stays off the network.
if [ $switching = 1 ] && [ $CHECK = 0 ]; then
	cat > /usr/local/sbin/speaker-net-guard <<'GUARD'
#!/bin/sh
# Installed by os-setup.sh; runs on the first boot after the switch to systemd-networkd.
A=/var/lib/speaker/net-guard-armed
[ -f $A ] || exit 0
i=0
while [ $i -lt 36 ]; do
	if ip -4 addr show wlan0 2>/dev/null | grep -q " inet "; then
		rm -f $A; logger -t speaker-net-guard "wlan0 is up: systemd-networkd kept"; exit 0
	fi
	i=$((i + 1)); sleep 5
done
logger -t speaker-net-guard "wlan0 got no address in 3 min: back to NetworkManager"
systemctl disable wpa_supplicant@wlan0.service systemd-networkd.service systemd-networkd.socket
systemctl enable NetworkManager.service
rm -f $A; sync; systemctl reboot
GUARD
	chmod 755 /usr/local/sbin/speaker-net-guard
	printf '[Unit]\nDescription=Bring NetworkManager back if Wi-Fi does not come up (os-setup.sh)\nConditionPathExists=%s\n\n[Service]\nType=simple\nExecStart=/usr/local/sbin/speaker-net-guard\n\n[Install]\nWantedBy=multi-user.target\n' "$ARMED" > "$GUARD"
	install -d "$(dirname "$ARMED")"; touch "$ARMED"
	systemctl enable speaker-net-guard.service >/dev/null 2>&1
	echo "  watchdog armed for the first boot (speaker-net-guard.service)"
fi

want='# Installed by os-setup.sh: Wi-Fi power saving off (the radio is shared with Bluetooth).
ACTION=="add", SUBSYSTEM=="net", KERNEL=="wlan0", RUN+="/usr/sbin/iw dev wlan0 set power_save off"'
if [ "$(cat "$PSRULE" 2>/dev/null)" = "$want" ]; then ok "Wi-Fi power saving off"
elif [ $CHECK = 1 ]; then todo "turn Wi-Fi power saving off ($PSRULE)"
else printf '%s\n' "$want" > "$PSRULE"; echo "  Wi-Fi power saving off from the next boot"; fi

echo "== config.txt / cmdline.txt"
# topcfg KEY VALUE: KEY=VALUE for every board. Already there if it is in the top section
# (before the first [filter]) or in an [all] section; otherwise an existing (or commented)
# KEY line in the top section is changed, or the line is added at the end of that section.
topcfg() {
	if awk -v l="$1=$2" '/^\[/{sec=$1} (sec=="" || sec=="[all]") && $0==l{f=1; exit} END{exit !f}' "$CFG"; then ok "$1=$2"; return; fi
	if [ $CHECK = 1 ]; then todo "config.txt: $1=$2"; return; fi
	tmp=$(mktemp "$CFG.XXXXXX")
	awk -v k="$1" -v l="$1=$2" '
		!top && /^\[/ { if (!done) print l; done = 1; top = 1 }
		!top && !done && ($0 ~ "^#?" k "=") { print l; done = 1; next }
		{ print }
		END { if (!done) print l }' "$CFG" > "$tmp"
	cat "$tmp" > "$CFG"; rm -f "$tmp"; echo "  config.txt: $1=$2"
}
topcfg dtparam=audio off
topcfg camera_auto_detect 0
topcfg display_auto_detect 0
topcfg auto_initramfs 0
topcfg disable_splash 1
topcfg boot_delay 0
if awk '/^\[/{exit} /^dtoverlay=vc4-kms-v3d/{f=1; exit} END{exit !f}' "$CFG"; then
	if [ $CHECK = 1 ]; then todo "config.txt: comment out dtoverlay=vc4-kms-v3d"
	else sed -i -E '0,/^\[/{s/^(dtoverlay=vc4-kms-v3d.*)$/#\1  # headless speaker: GPU driver disabled/; s/^max_framebuffers=/#max_framebuffers=/}' "$CFG"; echo "  config.txt: GPU driver disabled"; fi
else ok "GPU (KMS) driver off"; fi
for w in quiet loglevel=3; do
	if tr ' ' '\n' < "$CMD" | grep -qx "$w"; then ok "cmdline: $w"
	elif [ $CHECK = 1 ]; then todo "cmdline.txt: add $w"
	else sed -i "1s/\$/ $w/" "$CMD"; echo "  cmdline.txt: added $w"; fi
done

echo "== boot: early Wi-Fi driver, unused units"
if [ -f /etc/modules-load.d/brcmfmac.conf ]; then ok "brcmfmac loaded early"
elif [ $CHECK = 1 ]; then todo "load brcmfmac early"
else printf '# Load the Wi-Fi driver early instead of waiting for udev coldplug (~20 s later on a Pi Zero)\nbrcmfmac\n' > /etc/modules-load.d/brcmfmac.conf; echo "  brcmfmac loaded early"; fi
if [ -L /etc/systemd/system-generators/netplan ]; then ok "netplan generator masked"
elif [ $CHECK = 1 ]; then todo "mask the netplan generator"
else install -d /etc/systemd/system-generators; ln -sf /dev/null /etc/systemd/system-generators/netplan; echo "  netplan generator masked"; fi
for u in $MASK; do
	if [ "$(systemctl is-enabled "$u" 2>/dev/null || true)" = masked ]; then ok "$u masked"
	elif [ $CHECK = 1 ]; then todo "mask $u"; else systemctl mask "$u"; fi
done
for u in $OFF; do
	if enabled "$u"; then
		if [ $CHECK = 1 ]; then todo "disable $u"; else systemctl disable "$u"; fi
	else ok "$u off"; fi
done

echo "== cloud-init"
if dpkg -s cloud-init >/dev/null 2>&1; then
	if [ $CHECK = 1 ]; then todo "purge cloud-init"
	else
		cloud-init status --wait >/dev/null 2>&1 || true
		pk="cloud-init"; dpkg -s rpi-cloud-init-mods >/dev/null 2>&1 && pk="$pk rpi-cloud-init-mods"
		DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=180 purge -y -q $pk
		install -d /etc/cloud; touch /etc/cloud/cloud-init.disabled
	fi
else ok "cloud-init not installed"; fi

if [ $CHECK = 1 ]; then
	[ $pending = 0 ] && echo "Nothing to change." || { echo "Changes pending (run without --check)."; exit 1; }
else
	echo "Done. Reboot to apply (Wi-Fi then comes from wpa_supplicant@wlan0)."
fi
