#!/bin/sh
# Boot-time tuning for the Pi Zero W speaker (separate from install.sh because it
# changes system-wide behaviour). Run with sudo, then reboot. "--undo" reverts it.
# "--try" only prepares one test boot with the fast boot (last item below): it changes nothing
# that a normal boot uses, and any boot after the test is a normal one.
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
# - Loads the USB sound driver early and makes udev handle sound and Wi-Fi first, two devices
#   at a time, skipping devices without hardware (speaker-udev-trigger.conf): the card used to
#   become usable ~10 s after AirPlay was already visible.
# - Tries the current Wi-Fi channel first (wpa_supplicant's initial_freq_list); if the network
#   is not there it scans every channel, ~5 s later. Run this again after a channel change.
# - Trims bluetoothd's plugins (speaker-bluetoothd.conf), starts clock sync and the login
#   manager 45 s after boot (speaker-late.timer), masks mounts and units nothing here uses.
# - Zero W only: skips two kernel tracing initcalls (1.8 s of the 4.2 s kernel start; kprobe
#   events and enum names in traces are lost) and reboots 10 s after a kernel panic.
# - gpu_mem=16: the small GPU firmware, and 44 MB more RAM.
# - The fast boot (fast/), if Wi-Fi is set up as os-setup.sh does it, with DHCP: starts drivers,
#   sound card and Wi-Fi before systemd, boots into a target with only what the speaker needs,
#   and starts udev, journal, networkd and the rest after it. It lives in
#   /usr/local/lib/speaker-boot; "init=" in cmdline.txt is its only switch. If it ever fails,
#   delete that one word there (the card's boot partition opens on any PC) for a normal boot.
set -eu
cd "$(dirname "$0")"
[ "$(id -u)" = 0 ] || { echo "run with sudo" >&2; exit 1; }

GENS="rpi-swap-generator zram-generator systemd-gpt-auto-generator systemd-tpm2-generator
systemd-hibernate-resume-generator netplan dpkg-limit systemd-rc-local-generator
systemd-sysv-generator systemd-system-update-generator systemd-ssh-generator systemd-run-generator"
MASK="sys-kernel-debug.mount sys-kernel-tracing.mount sys-kernel-config.mount
sys-fs-fuse-connections.mount dev-mqueue.mount systemd-network-generator.service
systemd-networkd-persistent-storage.service systemd-udev-load-credentials.service
systemd-pstore.service"
S=/etc/systemd/system
CFG=/boot/firmware/config.txt CMD=/boot/firmware/cmdline.txt
WPA=/etc/wpa_supplicant/wpa_supplicant-wlan0.conf
KARGS="panic=10 initcall_blacklist=trace_eval_init,init_kprobe_trace"
FAST=/usr/local/lib/speaker-boot BOOT=/boot/firmware
FASTARGS="rfkill.default_state=1 init=$FAST/init"

add_args() { for w in $2; do tr ' ' '\n' < "$1" | grep -qxF "$w" || sed -i "1s#\$# $w#" "$1"; done; }
del_args() { for w in $2; do sed -i "1s# $w\\( \\|\$\\)#\\1#" "$1"; done; }
try_off() { ! grep -qs "^cmdline=speaker-try.txt" $BOOT/tryboot.txt || rm -f $BOOT/tryboot.txt $BOOT/speaker-try.txt; }
fast_possible() {
	net=$(grep -lx "Name=wlan0" /etc/systemd/network/*.network 2>/dev/null | head -1)
	[ -f $WPA ] && [ -n "$net" ] && grep -qxE 'DHCP=(yes|ipv4)' "$net" &&
		systemctl -q is-enabled systemd-networkd.service && command -v busybox >/dev/null &&
		! tr ' ' '\n' < $CMD | grep '^init=' | grep -qvxF "init=$FAST/init"
}
# Install the fast boot's files, all in $FAST but for the kernel hooks. Does not switch it on.
fast_install() {
	rm -rf $FAST/units; install -d $FAST; cp -r fast/units $FAST/; chmod -R u=rwX,go=rX $FAST/units
	for f in init early wifi sound airplay bluetooth modules; do install -m 0755 fast/$f $FAST/$f; done
	getent passwd nqptp >/dev/null || useradd -r -M -U -d /nonexistent -s /usr/sbin/nologin nqptp
	# systemd loads every unit that a loaded unit mentions; through these four that would be
	# 140 more (1.2 s). So: copies of the installed ones without those mentions.
	copy() { { echo "# Made by boot-tune.sh from /usr/lib/systemd/system, see there."; sed "$2" "/usr/lib/systemd/system/$1"; } > "$FAST/units/$1"; }
	copy systemd-journald.service '/^\(Before\|Conflicts\)=/d; s/^After=.*/After=speaker-rest.service systemd-journald.socket/'
	copy systemd-journald.socket '/^\(Before\|After\)=/d'
	copy systemd-journald-dev-log.socket '/^\(Before\|After\)=/d'
	copy emergency.service '/=rescue\.service$/d'
	ln -sf /dev/null $FAST/units/systemd-journal-flush.service # the journal is in RAM
	SYSTEMD_UNIT_PATH=$FAST/units: systemd-analyze verify --man=no $FAST/units/speaker.target
	echo "Unpacking the kernel modules in use (~20 s)..."
	for m in $(cut -d' ' -f1 /proc/modules); do
		f=$(modinfo -n "$m" 2>/dev/null) && f=${f##*/} && echo "/${f%.xz}.xz"
	done > $FAST/modules.list
	$FAST/modules
	[ -e "$FAST/kmod/lib/modules/$(uname -r)/modules.dep.bin" ] || echo "No uncompressed modules: the fast boot will be ~1 s slower." >&2
	for d in postinst.d postrm.d; do ln -sf $FAST/modules /etc/kernel/$d/zz-speaker-modules; done
	sync
}
fast_off() {
	del_args $CMD "$FASTARGS"; try_off; sync
	rm -f /etc/kernel/postinst.d/zz-speaker-modules /etc/kernel/postrm.d/zz-speaker-modules
	rm -rf $FAST
}

if [ "${1:-}" = "--try" ]; then
	fast_possible || { echo "The fast boot needs wlan0 on systemd-networkd with DHCP (os-setup.sh)." >&2; exit 1; }
	try_off
	[ ! -e $BOOT/tryboot.txt ] || { echo "$BOOT/tryboot.txt exists and is not ours." >&2; exit 1; }
	fast_install
	tr -d '\n' < $CMD > $BOOT/speaker-try.txt; echo >> $BOOT/speaker-try.txt
	add_args $BOOT/speaker-try.txt "$FASTARGS speaker.try"
	{ cat $CFG; printf '\n[all]\ncmdline=speaker-try.txt\n'; } > $BOOT/tryboot.txt
	sync
	echo "Ready. One test boot: sudo reboot '0 tryboot'. Any boot after it is a normal one."
	exit 0
fi

if [ "${1:-}" = "--undo" ]; then
	fast_off
	for g in $GENS; do rm -f "/etc/systemd/system-generators/$g"; done
	rm -f /etc/modprobe.d/speaker-no-camera.conf
	rm -f /etc/systemd/journald.conf.d/99-speaker-volatile.conf
	systemctl restart systemd-journald
	rm -f /etc/udev/rules.d/60-ondemand-governor.rules
	echo ondemand > /sys/devices/system/cpu/cpufreq/policy0/scaling_governor 2>/dev/null || true
	rm -f /etc/systemd/network/*.network.d/99-speaker-carrier.conf
	networkctl reload 2>/dev/null || true
	systemctl --no-reload enable ssh.service && systemctl --no-reload disable ssh.socket
	systemctl --no-reload unmask $MASK
	systemctl --no-reload disable speaker-late.timer 2>/dev/null || true
	rm -f $S/speaker-late.timer $S/speaker-late.target $S/multi-user.target.wants/systemd-logind.service
	systemctl --no-reload enable systemd-timesyncd.service
	rm -f $S/systemd-udev-trigger.service.d/speaker.conf $S/bluetooth.service.d/speaker.conf
	rmdir $S/systemd-udev-trigger.service.d $S/bluetooth.service.d 2>/dev/null || true
	rm -f /etc/udev/udev.conf.d/speaker.conf /etc/udev/rules.d/69-libmtp.rules
	rm -f /etc/modules-load.d/speaker-sound.conf /etc/modules-load.d/20-zram-generator.conf
	[ ! -f $WPA ] || sed -i '/^initial_freq_list=/d' $WPA
	for w in $KARGS; do sed -i "1s/ $w\\( \\|\$\\)/\\1/" $CMD; done
	sed -i '/^# boot-tune.sh:/,+1d' $CFG
	systemctl daemon-reload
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
if cat /proc/asound/card*/usbid >/dev/null 2>&1; then
	echo snd-usb-audio > /etc/modules-load.d/speaker-sound.conf
fi
ln -sf /dev/null /etc/modules-load.d/20-zram-generator.conf # no swap, see above
ln -sf /dev/null /etc/udev/rules.d/69-libmtp.rules          # probed the sound card for MTP
install -d /etc/udev/udev.conf.d $S/systemd-udev-trigger.service.d $S/bluetooth.service.d $S/multi-user.target.wants
echo children_max=2 > /etc/udev/udev.conf.d/speaker.conf
install -m 0644 speaker-udev-trigger.conf $S/systemd-udev-trigger.service.d/speaker.conf
install -m 0644 speaker-bluetoothd.conf $S/bluetooth.service.d/speaker.conf
install -m 0644 speaker-late.timer speaker-late.target $S/
systemctl --no-reload mask $MASK
systemctl --no-reload disable systemd-timesyncd.service
ln -sf /dev/null $S/multi-user.target.wants/systemd-logind.service
systemctl --no-reload enable speaker-late.timer
F=$(wpa_cli -i wlan0 status 2>/dev/null | sed -n 's/^freq=//p')
if [ -n "$F" ] && [ -f $WPA ]; then
	sed -i -e '/^initial_freq_list=/d' -e "/^country=/a initial_freq_list=$F" $WPA
fi
if [ "$(uname -m)" = armv6l ]; then
	for w in $KARGS; do tr ' ' '\n' < $CMD | grep -qxF "$w" || sed -i "1s/\$/ $w/" $CMD; done
fi
grep -q '^gpu_mem' $CFG || sed -i '1i # boot-tune.sh: the small GPU firmware, 44 MB more RAM\ngpu_mem=16' $CFG
if fast_possible; then
	fast_install
	add_args $CMD "$FASTARGS"
else
	echo "Fast boot not used: it needs wlan0 on systemd-networkd with DHCP (os-setup.sh)."
	fast_off
fi
try_off
# Without --now: the running sshd (and this session) are left alone until the reboot.
systemctl --no-reload enable ssh.socket && systemctl --no-reload disable ssh.service
systemctl daemon-reload
echo "Done. Reboot to apply."
