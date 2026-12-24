#!/usr/bin/env python3
"""Boot-time milestones of the speaker, seen from this PC and from the Pi itself.

  tools/bench/boot.py [-n RUNS] [--tryboot] [--units] [user@host]

Reboots the Pi, waits until AirPlay answers (light TCP probes and listening to its mDNS
announcements; no SSH until everything has settled, it skews the numbers on one core), then
reads the rest from the Pi. All times are seconds since its kernel started, except the last
two rows. About a minute a run. --tryboot boots once with /boot/firmware/tryboot.txt.
--units also lists start time, ready time and CPU time of every unit.
"""
import argparse, json, select, socket, statistics, subprocess, sys, threading, time

ap = argparse.ArgumentParser(usage=__doc__)
ap.add_argument("pi", nargs="?", default="alex@raspberrypi.local")
ap.add_argument("-n", type=int, default=1)
ap.add_argument("--tryboot", action="store_true")
ap.add_argument("--units", action="store_true")
ap.add_argument("--settle", type=float, default=10, help="seconds from AirPlay to reading the Pi")
a = ap.parse_args()
HOST = socket.gethostbyname(a.pi.split("@")[-1])

# Runs on the Pi once it has settled. Prints JSON.
REMOTE = r'''
import json, os, re, subprocess, time

sh = lambda *c: subprocess.run(c, capture_output=True, text=True).stdout
up = float(open("/proc/uptime").read().split()[0]); r = {"uptime": time.clock_gettime(time.CLOCK_BOOTTIME)}
j = [json.loads(l) for l in sh("journalctl", "-b", "-o", "json", "--no-pager").splitlines()]
mono = lambda e: int(e.get("_SOURCE_MONOTONIC_TIMESTAMP") or e["__MONOTONIC_TIMESTAMP"]) / 1e6
msg = lambda e: e["MESSAGE"] if isinstance(e.get("MESSAGE"), str) else ""
def first(rx):
    for e in j:
        if re.search(rx, msg(e)): return mono(e)
p = dict(l.split("=", 1) for l in sh("systemctl", "show", "-p", "UserspaceTimestampMonotonic,FinishTimestampMonotonic").split())
r["userspace"] = int(p["UserspaceTimestampMonotonic"]) / 1e6
r["finished"] = int(p["FinishTimestampMonotonic"]) / 1e6
# The device node's ctime is when udev gave it to the audio group: from then on the players
# may open it. Turned into boot time with a journal entry written before clock sync.
card = re.search(r'^OUTPUT="?([^"\n]*)', open("/etc/speaker/speaker.conf").read(), re.M).group(1)
idx = os.path.basename(os.readlink("/proc/asound/" + card))[4:]
e = [e for e in j if "Startup finished" in msg(e)] or [e for e in j if e.get("_PID") == "1"][-1:]
off = int(e[0]["__REALTIME_TIMESTAMP"]) / 1e6 - int(e[0]["__MONOTONIC_TIMESTAMP"]) / 1e6
nodes = ["/dev/snd/pcmC%sD0p" % idx, "/dev/snd/controlC%s" % idx]
r["sound"] = max(os.stat(n).st_ctime for n in nodes) - off
r["wifi"] = first(r"DHCPv4 address|^lease of .* obtained")
r["steps"] = [(n, first(x)) for n, x in (("supplicant", r"^Successfully initialized wpa_supplicant"),
    ("associating", r"wlan0: Trying to associate"), ("connected", r"CTRL-EVENT-CONNECTED"), ("address", r"DHCPv4 address|^lease of .* obtained"))]
r["retries"] = sum("ASSOC-REJECT" in msg(e) or "CTRL-EVENT-DISCONNECTED" in msg(e) for e in j)
units, cur = [], {}
for l in sh("systemctl", "show", "*.service", "*.socket", "*.target", "*.mount", "-p", "Id,ActiveEnterTimestampMonotonic,InactiveExitTimestampMonotonic,CPUUsageNSec").splitlines() + [""]:
    if l: k, v = l.split("=", 1); cur[k] = v
    elif cur:
        t0, t1 = (int(cur.get(k, 0)) / 1e6 for k in ("InactiveExitTimestampMonotonic", "ActiveEnterTimestampMonotonic"))
        c = cur.get("CPUUsageNSec", "")
        units.append((t0, t1, int(c) / 1e9 if c.isdigit() else 0, cur["Id"])); cur = {}
r["units"] = sorted(u for u in units if u[0])
r["dlna"] = next((u[1] for u in units if u[3] == "mpd.service" and u[1]), None)
# With Type=notify the unit turns active when Bluetooth is ready; before that, its log says so.
notify = "Type=notify" in sh("systemctl", "show", "speaker-bt.service", "-p", "Type")
r["bt"] = next((u[1] for u in units if u[3] == "speaker-bt.service"), None) if notify else first(r"^ready, not visible")
r["all"] = next((u[1] for u in units if u[3] == "multi-user.target" and u[1]), None)
r["failed"] = sh("systemctl", "--failed", "--no-legend", "--plain").split("\n")[:-1]
io = open("/proc/diskstats").read()
m = re.search(r"mmcblk0 (\d+) \d+ (\d+) (\d+)", io)
r["disk"] = "%s reads, %.1f MB" % (m.group(1), int(m.group(2)) / 2048)
r["cmdline"] = open("/proc/cmdline").read().strip()
print(json.dumps(r))
'''


def ssh(cmd, **kw):
    return subprocess.run(["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", a.pi, cmd],
                          capture_output=True, text=True, **kw)


def airplay(timeout=0.5):
    """Does the AirPlay receiver answer a request?"""
    s = socket.socket()
    s.settimeout(timeout)
    try:
        s.connect((HOST, 7000))
        s.sendall(b"OPTIONS * RTSP/1.0\r\nCSeq: 1\r\n\r\n")
        return b"RTSP/1.0 200" in s.recv(200)
    except OSError:
        return False
    finally:
        s.close()


def kernel_start():
    """This PC's time at which the Pi's kernel started. One open connection, best of several
    round trips: logging in alone takes about a second."""
    p = subprocess.Popen(["ssh", "-o", "BatchMode=yes", a.pi, "while read x; do read u _ < /proc/uptime; echo $u; done"],
                         stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, bufsize=1)
    best = None
    for _ in range(12):
        t = time.time()
        p.stdin.write("x\n")
        u = float(p.stdout.readline())
        rtt = time.time() - t
        if best is None or rtt < best[0]:
            best = rtt, t + rtt / 2 - u
        time.sleep(0.05)
    p.stdin.close()
    return best[1]


def mdns_socket():
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEPORT, 1)
    s.bind(("", 5353))
    route = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    route.connect((HOST, 9))
    me = route.getsockname()[0]
    s.setsockopt(socket.IPPROTO_IP, socket.IP_ADD_MEMBERSHIP, socket.inet_aton("224.0.0.251") + socket.inet_aton(me))
    s.setblocking(False)
    return s


def run():
    if not airplay():
        sys.exit("AirPlay does not answer before the reboot")
    boot_id = ssh("cat /proc/sys/kernel/random/boot_id").stdout.strip()
    md = mdns_socket()
    ssh("sudo sh -c 'sync; (sleep 1; reboot%s) >/dev/null 2>&1 &'" % (' "0 tryboot"' if a.tryboot else ""))
    t0 = down = time.time()
    while airplay():
        down = time.time()
        if down - t0 > 60:
            sys.exit("the Pi did not go down")
        time.sleep(0.1)
    # A new probe every 0.1 s, each with time to get through (one at a time would add up to
    # its timeout). Meanwhile the first mDNS announcement of the AirPlay service.
    time.sleep(1)
    seen, answered = None, []
    probe = lambda: airplay(2) and answered.append(time.time())
    t = down + 240
    while time.time() < t:
        if not answered:
            threading.Thread(target=probe, daemon=True).start()
        elif t > answered[0] + a.settle:
            t = answered[0] + a.settle
        end = time.time() + 0.1
        while select.select([md], [], [], max(0, end - time.time()))[0]:
            data, src = md.recvfrom(9000)
            # The first seconds still bring the old system's goodbye.
            if src[0] == HOST and b"_airplay" in data and data[2] & 0x80 and time.time() > down + 4:
                seen = seen or time.time()
    if not answered:
        sys.exit("the Pi did not come back within 4 minutes")
    up = min(answered)
    md.close()
    for _ in range(20):
        p = subprocess.run(["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", a.pi, "sudo python3 -"],
                           input=REMOTE, capture_output=True, text=True)
        if p.returncode == 0:
            break
        time.sleep(3)
    else:
        sys.exit("cannot read the Pi: " + p.stderr)
    r = json.loads(p.stdout)
    kernel = kernel_start()
    if ssh("cat /proc/sys/kernel/random/boot_id").stdout.strip() == boot_id:
        sys.exit("it did not reboot")
    r["airplay"] = up - kernel
    r["announced"] = seen and seen - kernel
    r["firmware"] = kernel - down
    r["outside"] = up - down
    return r


ROWS = [("userspace", "Kernel, until init starts"), ("sound", "Sound card usable"), ("wifi", "Wi-Fi address"),
        ("airplay", "AirPlay answers a PC"), ("announced", "AirPlay announced (mDNS)"), ("dlna", "DLNA player running"),
        ("bt", "Bluetooth ready"), ("finished", 'systemd "startup finished"'), ("all", "Everything else (multi-user)"),
        ("firmware", "Down until the kernel starts"), ("outside", "Down until AirPlay answers")]
runs = []
for i in range(a.n):
    runs.append(run())
    r = runs[-1]
    if a.units:
        for u in r["units"]:
            if u[0] < 120:
                print("%8.2f %8.2f %6.2f cpu  %s" % tuple(u))
    print("run %d: wlan0 %s, %d retries; disk %s%s" % (i + 1, ", ".join("%s %.1f" % (n, t or 0) for n, t in r["steps"]), r["retries"], r["disk"], "; FAILED: %s" % r["failed"] if r["failed"] else ""), flush=True)
for k, name in ROWS:
    v = [r[k] for r in runs if r[k] is not None]
    print("| %-32s | %s |" % (name, " | ".join(["%.1f" % x for x in v] + (["median %.1f" % statistics.median(v)] if len(v) > 1 else [])) or "-"))
