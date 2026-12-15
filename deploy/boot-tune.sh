#!/bin/sh
# Boot-time tuning for the Pi Zero W speaker (separate from install.sh because it
# changes system-wide behaviour). Run with sudo, then reboot. "--undo" reverts it.
#
# - Masks systemd generators that do nothing useful here. rpi-swap-generator alone is a
#   shell script that took ~3.4 s per boot, and the zram swap it sets up sat on the path
#   to local-fs.target. Masking it means no swap (the speaker uses ~120 of 426 MB).
# - Stops the camera / video codec / onboard audio drivers from loading during udev
#   coldplug (speaker-no-camera.conf).
# - Starts sshd on the first connection (ssh.socket) instead of at boot, where it was the
#   last link of multi-user.target and competed with Wi-Fi bring-up for the single core.
# - Keeps the journal in RAM only, capped at 8 MB (speaker-journal.conf): no log writes to
#   the SD card, so less wear and less at risk when the power is pulled. Applied right away.
# - Runs the CPU at full speed ("performance" governor instead of "ondemand", see
#   60-ondemand-governor.rules). Applied right away.
# - Keeps wlan0's address through a brief loss of the Wi-Fi link (IgnoreCarrierLoss=10s, a
#   drop-in for whichever .network file matches wlan0): a 3 s reassociation otherwise drops
#   the DHCP lease and every mDNS record, and needs ~4 s more to get them back. Applied
#   right away.
set -eu
cd "$(dirname "$0")"
[ "$(id -u)" = 0 ] || { echo "run with sudo" >&2; exit 1; }

GENS="rpi-swap-generator zram-generator systemd-gpt-auto-generator systemd-tpm2-generator
systemd-hibernate-resume-generator netplan dpkg-limit systemd-rc-local-generator
systemd-sysv-generator systemd-system-update-generator systemd-ssh-generator systemd-run-generator"

if [ "${1:-}" = "--undo" ]; then
	for g in $GENS; do rm -f "/etc/systemd/system-generators/$g"; done
	rm -f /etc/modprobe.d/speaker-no-camera.conf
	rm -f /etc/systemd/journald.conf.d/99-speaker-volatile.conf
	systemctl restart systemd-journald
	rm -f /etc/udev/rules.d/60-ondemand-governor.rules
	echo ondemand > /sys/devices/system/cpu/cpufreq/policy0/scaling_governor 2>/dev/null || true
	rm -f /etc/systemd/network/*.network.d/99-speaker-carrier.conf
	networkctl reload 2>/dev/null || true
	systemctl enable ssh.service && systemctl disable ssh.socket
	echo "Reverted. Reboot to apply."
	exit 0
fi

mkdir -p /etc/systemd/system-generators
for g in $GENS; do ln -sf /dev/null "/etc/systemd/system-generators/$g"; done
install -m 0644 speaker-no-camera.conf /etc/modprobe.d/
install -d /etc/systemd/journald.conf.d
install -m 0644 speaker-journal.conf /etc/systemd/journald.conf.d/99-speaker-volatile.conf
systemctl restart systemd-journald
install -m 0644 60-ondemand-governor.rules /etc/udev/rules.d/
echo performance > /sys/devices/system/cpu/cpufreq/policy0/scaling_governor 2>/dev/null || true
for n in /etc/systemd/network/*.network; do
	grep -qx "Name=wlan0" "$n" 2>/dev/null || continue
	install -d "$n.d"
	printf '[Network]\nIgnoreCarrierLoss=10s\n' > "$n.d/99-speaker-carrier.conf"
done
networkctl reload 2>/dev/null || true
# Without --now: the running sshd (and this session) are left alone until the reboot.
systemctl enable ssh.socket && systemctl disable ssh.service
echo "Done. Reboot to apply."
