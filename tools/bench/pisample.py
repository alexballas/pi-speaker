#!/usr/bin/env python3
"""Run on the Pi (as root): what the speaker costs over a window.

usage: sudo python3 pisample.py SECONDS [btfill]
Prints one JSON object: total CPU busy, context switches, interrupts, memory, and per daemon
CPU % and PSS. Sleeps through the window (no polling), except with 'btfill', which samples
the Bluetooth stream pipe's fill (FIONREAD on bluealsa-aplay's pipe; nothing is consumed)
every 100 ms.
"""
import fcntl, glob, json, os, struct, sys, time

NAMES = {"shairport-sync", "nqptp", "upmpdcli", "mpd", "bluealsa", "bluealsa-aplay", "speakerd",
         "btreg", "avahi-daemon", "bluetoothd", "systemd", "dbus-daemon", "systemd-journal",
         "wpa_supplicant", "systemd-network", "systemd-udevd", "systemd-logind",
         "systemd-timesyn", "kworker"}
HZ = os.sysconf("SC_CLK_TCK")


def procs():
    out = {}
    for d in glob.glob("/proc/[0-9]*"):
        try:
            comm = open(d + "/comm").read().strip().split("/")[0]
            if comm not in NAMES:
                continue
            st = open(d + "/stat").read().rsplit(")", 1)[1].split()
            out[int(d[6:])] = (comm, int(st[11]) + int(st[12]))
        except (OSError, IndexError, ValueError):
            pass
    return out


def stat():
    f = {}
    for l in open("/proc/stat"):
        p = l.split()
        if p[0] == "cpu":
            v = list(map(int, p[1:8]))
            f["total"], f["idle"] = sum(v), v[3] + v[4]
        elif p[0] in ("ctxt", "intr"):
            f[p[0]] = int(p[1])
    return f


def pss(pid):
    try:
        for l in open(f"/proc/{pid}/smaps_rollup"):
            if l.startswith("Pss:"):
                return int(l.split()[1])
    except OSError:
        pass
    return 0


def meminfo():
    return {k: int(v.split()[0]) for k, v in (l.split(":") for l in open("/proc/meminfo"))}


def btpipe():
    for d in glob.glob("/proc/[0-9]*"):
        try:
            if open(d + "/comm").read().strip() != "bluealsa-aplay":
                continue
            for fd in glob.glob(d + "/fd/*"):
                if os.readlink(fd).startswith("pipe:"):
                    return os.open(fd, os.O_RDONLY | os.O_NONBLOCK)
        except OSError:
            pass
    return None


def main():
    secs = float(sys.argv[1])
    p0, s0, t0 = procs(), stat(), time.monotonic()
    fills = []
    if "btfill" in sys.argv[2:]:
        fd, end = btpipe(), t0 + secs
        while fd is not None and time.monotonic() < end:
            n = struct.unpack("i", fcntl.ioctl(fd, 0x541B, b"\0\0\0\0"))[0]
            fills.append(n / 4 / 44.1)  # ms at 44.1 kHz S16 stereo
            time.sleep(0.1)
        if fd is not None:
            os.close(fd)
        time.sleep(max(0, end - time.monotonic()))
    else:
        time.sleep(secs)
    p1, s1, t1 = procs(), stat(), time.monotonic()
    el, dt = t1 - t0, s1["total"] - s0["total"]
    per = {}
    for pid, (comm, ticks) in p1.items():
        if pid in p0:
            a = per.setdefault(comm, {"cpu_pct": 0.0, "pss_kb": 0})
            a["cpu_pct"] += 100.0 * (ticks - p0[pid][1]) / HZ / el
            a["pss_kb"] += pss(pid)
    for a in per.values():
        a["cpu_pct"] = round(a["cpu_pct"], 2)
    m = meminfo()
    r = {"secs": round(el, 1),
         "cpu_busy_pct": round(100.0 * (dt - (s1["idle"] - s0["idle"])) / dt, 2),
         "ctxt_per_s": round((s1["ctxt"] - s0["ctxt"]) / el, 1),
         "intr_per_s": round((s1["intr"] - s0["intr"]) / el, 1),
         "mem_used_mb": round((m["MemTotal"] - m["MemAvailable"]) / 1024, 1),
         "procs": dict(sorted(per.items(), key=lambda kv: -kv[1]["cpu_pct"]))}
    if fills:
        fills.sort()
        q = lambda f: round(fills[min(len(fills) - 1, int(len(fills) * f))], 1)
        r["btpipe_ms"] = {"min": q(0), "p50": q(.5), "p95": q(.95), "max": q(1), "n": len(fills)}
    print(json.dumps(r))


main()
