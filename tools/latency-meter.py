#!/usr/bin/env python3
"""End-to-end Bluetooth latency meter for pi-speaker, run on a Linux PC with PipeWire.

Plays short tone bursts to the speaker's Bluetooth sink and finds each one again further
down the path. Both ends are found with a matched filter (precise to a sample) and with a
level meter (first 1 ms window 12 dB over the noise floor), shown as bars.

  --pi HOST (default; no microphone needed)
      PC:  records the sink's monitor, stamped against the wall clock = burst leaves the PC
      Pi:  tools/latency-tap.py routes bluealsa-aplay through an ALSA file tap for the run
           = burst reaches the shared mixer; plus the mixer's ring buffer, modelled from the
           card's live buffer and period sizes (dmix keeps its write pointer private).
           Clocks are aligned by UDP pings (uncertainty: half the best round trip).
      latency = Bluetooth link + Pi (stream pipe, bluealsa-aplay) + mixer ring buffer.
  --mic NODE (acoustic)
      Records the sink's monitor and a microphone in ONE PipeWire stream (shared clock).
      Adds the DAC, the air path and the mic's own capture latency.

The stream is kept running (silence) for --warmup s first, so bursts are measured in the
steady state the speaker settles into (bt-agent trims the start-up backlog over ~10 s).
Other audio playing to the same sink is fine for the matched filter; the level meter
needs quiet between bursts.

usage: latency-meter.py [--pi alex@raspberrypi.local] [--bursts 20] [--json]
       latency-meter.py --mic alsa_input.usb-...  [--sink "Pi Speaker"]
Needs: pw-play, pw-record, pw-link, numpy; for --pi: ssh with sudo on the Pi, python3 there.
"""
import argparse, json, os, re, socket, statistics, struct, subprocess, sys, tempfile, threading, time, wave
import numpy as np

RATE = 48000
HERE = os.path.dirname(os.path.abspath(__file__))


def sh(*a):
    return subprocess.run(a, capture_output=True, text=True).stdout


def node_name(desc_or_name):
    """Accept a node.name or a description ('Pi Speaker'); return node.name."""
    if desc_or_name + ":" in sh("pw-link", "-o"):
        return desc_or_name
    for blk in sh("pw-cli", "ls", "Node").split("\tid "):
        if f'node.description = "{desc_or_name}"' in blk:
            m = re.search(r'node.name = "([^"]+)"', blk)
            if m:
                return m.group(1)
    sys.exit(f"node not found: {desc_or_name}")


def ports(node, direction, prefix):
    return [p for p in sh("pw-link", "-o" if direction == "out" else "-i").split()
            if p.startswith(node + ":" + prefix)]


def make_burst(rate, freq, dur):
    t = np.arange(int(dur * rate)) / rate
    return np.sin(2 * np.pi * freq * t) * np.hanning(len(t)) * 0.5


def stimulus(path, n, interval, freq, dur, lead):
    burst = make_burst(RATE, freq, dur)
    x = np.zeros(int((lead + n * interval + 1.0) * RATE))
    for k in range(n):
        i = int((lead + k * interval) * RATE)
        x[i:i + len(burst)] += burst
    pcm = (np.repeat(x[:, None], 2, axis=1) * 32767).astype("<i2")
    with wave.open(path, "wb") as w:
        w.setnchannels(2), w.setsampwidth(2), w.setframerate(RATE)
        w.writeframes(pcm.tobytes())


def env_db(x, rate):
    """Level meter: dB per ~1 ms window; returns (levels, window length in samples)."""
    w = max(1, int(0.001 * rate))
    k = len(x) // w
    return 10 * np.log10(np.mean(x[:k * w].reshape(k, w) ** 2, axis=1) + 1e-12), w


def find_bursts(x, rate, freq, dur, interval):
    """Matched-filter peaks (sample index of the burst centre) with their SNR in dB."""
    tmpl = make_burst(rate, freq, dur)[::-1]
    c = np.abs(np.convolve(x, tmpl, "same"))
    if c.max() == 0:
        return []
    thr, gap = c.max() * 0.25, int(interval * rate / 2)
    noise = np.median(c[c > 0]) + 1e-12
    out, i = [], 0
    while i < len(c):
        if c[i] > thr:
            j = i + int(np.argmax(c[i:i + gap]))
            out.append((j, 20 * np.log10(c[j] / noise)))
            i = j + gap
        else:
            i += 1
    return out


def onset_ms(x, rate, centre, dur):
    """Level meter: ms from the burst's nominal start to the first window 12 dB over the
    floor just before it; also the burst's peak level (dBFS)."""
    e, w = env_db(x, rate)
    ms = w / rate * 1000  # exact window length
    start = int((centre - dur * rate / 2) / w)  # in windows
    pad, pre_n = int(40 / ms), int(400 / ms)
    lo = max(0, start - pad)
    seg = e[lo:start + int(dur * 1000 / ms) + pad]
    if not len(seg):
        return None, -120.0
    pre = e[max(0, start - pre_n):max(1, start - int(20 / ms))]
    floor = np.percentile(pre if len(pre) else e, 30)
    hit = np.where(seg > floor + 12)[0]
    return ((lo + hit[0] - start) * ms if len(hit) else None), float(seg.max())


def bar(db, lo=-70, hi=0, width=20):
    f = min(1, max(0, (db - lo) / (hi - lo)))
    return "#" * int(f * width) + "." * (width - int(f * width))


class Stamped:
    """Read a raw S16 stream from a process, stamping each read with the wall clock."""

    def __init__(self, cmd, channels):
        self.p = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
        self.ch, self.buf, self.chunks, self.n = channels, bytearray(), [], 0
        threading.Thread(target=self._run, daemon=True).start()

    def _run(self):
        fd = self.p.stdout.fileno()
        while True:
            b = os.read(fd, 8192)
            t = time.time()
            if not b:
                return
            self.buf += b
            self.n = len(self.buf) // (2 * self.ch)
            self.chunks.append((t, self.n))

    def stop(self):
        self.p.terminate()
        self.p.wait()
        time.sleep(0.1)
        a = np.frombuffer(bytes(self.buf[:self.n * 2 * self.ch]), "<i2").astype(np.float64) / 32768
        return a.reshape(-1, self.ch)


def clock_map(chunks, rate):
    """Wall-clock time of sample k: k/rate plus the earliest (least delayed) chunk base
    within 2 s. Each read is stamped late by scheduling; the earliest one is closest."""
    t = np.array([c[0] for c in chunks])
    end = np.array([c[1] for c in chunks], dtype=float)
    base = t - end / rate

    def at(k):
        near = np.abs(end - k) < 2 * rate
        return k / rate + (base[near].min() if near.any() else base.min())
    return at


def ping_offset(host, port, n=200):
    """(Pi clock - PC clock, best round trip), from the least-delayed round trips."""
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.settimeout(0.3)
    t0 = time.time()
    res = []
    for seq in range(n):
        t1 = time.time()
        try:
            s.sendto(struct.pack("!Id", seq, t1), (host, port))
            while True:  # skip late replies to earlier pings
                b, _ = s.recvfrom(64)
                if struct.unpack("!I", b[:4])[0] == seq:
                    break
        except (socket.timeout, OSError):
            continue
        t3 = time.time()
        t2 = struct.unpack("!d", b[12:20])[0]
        res.append((t3 - t1, t2 - (t1 + t3) / 2))
        time.sleep(0.005)
    if not res:
        sys.exit(f"no UDP ping replies from {host}:{port}")
    res.sort()
    best = res[:max(3, len(res) // 10)]
    return statistics.median(o for _, o in best), best[0][0], (t0 + time.time()) / 2


def summary(vals):
    v = np.array([x for x in vals if x is not None])
    if not len(v):
        return None
    return {"median": round(float(np.median(v)), 1), "min": round(float(v.min()), 1),
            "max": round(float(v.max()), 1), "stdev": round(float(v.std()), 1)}


def run_pi(a, sink, stim):
    host = a.pi.split("@")[-1]
    ip = socket.gethostbyname(host)
    secs = a.warmup + a.bursts * a.interval + 6
    with open(os.path.join(HERE, "latency-tap.py")) as src:
        tap = subprocess.Popen(["ssh", a.pi, f"sudo python3 - {secs} {a.port}"], stdin=src,
                               stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    for line in tap.stderr:
        if "READY" in line:
            break
        print("pi:", line.rstrip(), file=sys.stderr)
    else:
        sys.exit("Pi tap did not start")
    off1, rtt1, pt1 = ping_offset(ip, a.port)
    rec = Stamped(["pw-record", "--target", sink, "-P", "{ stream.capture.sink = true }", "--latency", "5ms",
                   "--rate", str(RATE), "--channels", "2", "--format", "s16", "--raw", "-"], 2)
    time.sleep(0.5)
    print(f"playing {a.warmup:.0f} s of silence, then {a.bursts} x {a.freq:.0f} Hz bursts...", file=sys.stderr)
    subprocess.run(["pw-play", "--target", sink, "--volume", str(a.volume), stim])
    time.sleep(1.0)
    pc = rec.stop()
    off2, rtt2, pt2 = ping_offset(ip, a.port)
    out, _ = tap.communicate()
    meta = json.loads(out.strip().splitlines()[-1])
    raw = subprocess.run(["ssh", a.pi, "cat /run/latmeter/tap.raw; sudo rm -rf /run/latmeter"],
                         capture_output=True).stdout
    pr = meta["rate"]
    pi = (np.frombuffer(raw[:len(raw) // 4 * 4], "<i2").astype(np.float64) / 32768).reshape(-1, 2)
    if not len(pi) or not meta["chunks"]:
        sys.exit("the Pi tap captured nothing: is this PC connected to the Pi over Bluetooth?")
    pc_at, pi_at = clock_map(rec.chunks, RATE), clock_map(meta["chunks"], pr)
    # dmix keeps its write pointer private (the kernel's appl_ptr stays 0), so the queue
    # in front of the DAC is modelled: blocking period-sized writes keep the client's
    # buffer between (buffer - period) and buffer frames full.
    hw = meta.get("hw", {})
    ring_ms = (hw["buffer_size"] - hw["period_size"] / 2) / pr * 1000 if hw.get("buffer_size") else 0.0
    drift = off2 - off1
    pcb = find_bursts(pc[:, 0], RATE, a.freq, a.dur, a.interval)
    pib = find_bursts(pi[:, 0], pr, a.freq, a.dur, a.interval)
    rows = []
    for k, (c, snr) in enumerate(pcb):
        t_pc = pc_at(c)
        off = off1 + drift * (t_pc - pt1) / (pt2 - pt1)  # offset interpolated in time
        best = next(((j, s2, pi_at(j) - off) for j, s2 in pib if 0 < pi_at(j) - off - t_pc < a.maxlat), None)
        if not best:
            rows.append((k, None))
            continue
        j, s2, t_pi = best
        dac = ring_ms
        o_pc, l_pc = onset_ms(pc[:, 0], RATE, c, a.dur)
        o_pi, l_pi = onset_ms(pi[:, 0], pr, j, a.dur)
        link = (t_pi - t_pc) * 1000
        meter = link + dac + (o_pi - o_pc) if o_pc is not None and o_pi is not None else None
        rows.append((k, dict(link=link, dac=dac, total=link + dac, meter=meter, lpc=l_pc, lpi=l_pi)))
    unc = min(rtt1, rtt2) * 500
    print(f"\nclock offset Pi-PC {off1 * 1000:+.1f} ms (drift {drift * 1000:+.2f} ms over the run); "
          f"best round trip {min(rtt1, rtt2) * 1000:.1f} ms, so about +/-{unc:.1f} ms")
    print(f"bursts sent {a.bursts}, seen leaving the PC {len(pcb)}, reaching the Pi mixer {len(pib)}\n")
    print(f"mixer ring buffer: {hw.get('buffer_size')} frames, period {hw.get('period_size')} -> {ring_ms:.1f} ms queued before the DAC (model)")
    print("  #  PC->mixer  +ring buf =  total ms  meter ms  level at PC sink      level at Pi mixer")
    good = []
    for k, r in rows:
        if r is None:
            print(f"{k + 1:3d}  not found at the Pi")
            continue
        good.append(r)
        m = "%8.0f" % r["meter"] if r["meter"] is not None else "       -"
        print(f"{k + 1:3d}  {r['link']:8.1f}  {r['dac']:9.1f}  {r['total']:9.1f}  {m}  {bar(r['lpc'])}  {bar(r['lpi'])}")
    if a.keep:
        os.makedirs(a.keep, exist_ok=True)
        for name, x, r in (("pc-monitor.wav", pc, RATE), ("pi-mixer.wav", pi, pr)):
            with wave.open(os.path.join(a.keep, name), "wb") as w:
                w.setnchannels(2), w.setsampwidth(2), w.setframerate(r)
                w.writeframes((np.clip(x, -1, 1) * 32767).astype("<i2").tobytes())
    if not good:
        sys.exit(2)
    return {"mode": "pi", "n": len(good), "total_ms": summary(r["total"] for r in good),
            "link_ms": summary(r["link"] for r in good), "ringbuf_ms": summary(r["dac"] for r in good),
            "meter_ms": summary(r["meter"] for r in good), "clock_uncertainty_ms": round(unc, 1)}


def run_mic(a, sink, stim):
    mic = node_name(a.mic)
    mon, micp = ports(sink, "out", "monitor_"), ports(mic, "out", "capture_")
    if not mon or not micp:
        sys.exit(f"ports missing: monitor={mon} mic={micp}")
    name = f"latmeter{os.getpid()}"
    rec = Stamped(["pw-record", "-P", f"{{ node.name = {name} node.autoconnect = false }}", "--latency", "5ms",
                   "--rate", str(RATE), "--channels", "2", "--format", "s16", "--raw", "-"], 2)
    for _ in range(50):
        ins = sorted(ports(name, "in", "input_"))
        if len(ins) >= 2:
            break
        time.sleep(0.1)
    else:
        sys.exit("recorder ports did not appear")
    subprocess.run(["pw-link", mon[0], ins[0]], check=True)
    subprocess.run(["pw-link", micp[0], ins[1]], check=True)
    print(f"playing {a.warmup:.0f} s of silence, then {a.bursts} x {a.freq:.0f} Hz bursts...", file=sys.stderr)
    subprocess.run(["pw-play", "--target", sink, "--volume", str(a.volume), stim])
    time.sleep(a.maxlat + 0.3)
    d = rec.stop()
    pcb = find_bursts(d[:, 0], RATE, a.freq, a.dur, a.interval)
    cm = np.abs(np.convolve(d[:, 1], make_burst(RATE, a.freq, a.dur)[::-1], "same"))
    good = []
    print("  #  latency ms  meter ms   SNR dB  mic level")
    for k, (c, _) in enumerate(pcb):
        seg = cm[c:c + int(a.maxlat * RATE)]
        p = int(np.argmax(seg))
        snr = 20 * np.log10(seg[p] / (np.median(seg) + 1e-12))
        o_pc, _ = onset_ms(d[:, 0], RATE, c, a.dur)
        o_m, lvl = onset_ms(d[:, 1], RATE, c + p, a.dur)
        meter = p / RATE * 1000 + (o_m - o_pc) if o_m is not None and o_pc is not None else None
        ok = snr >= 15
        print(f"{k + 1:3d}  {p / RATE * 1000:9.1f}  {('%8.0f' % meter) if meter is not None else '       -'}  "
              f"{snr:7.1f}  {bar(lvl)}{'' if ok else '  (weak, ignored)'}")
        if ok:
            good.append((p / RATE * 1000, meter))
    if not good:
        sys.exit("no clean arrivals: is the mic switched on (alsamixer capture) and near the speaker?")
    return {"mode": "mic", "n": len(good), "total_ms": summary(g[0] for g in good),
            "meter_ms": summary(g[1] for g in good)}


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--pi", default="alex@raspberrypi.local", help="ssh target of the speaker (default mode)")
    ap.add_argument("--mic", help="acoustic mode: microphone node.name or description")
    ap.add_argument("--sink", default="Pi Speaker", help="sink node.name or description")
    ap.add_argument("--port", type=int, default=55123, help="UDP port for clock pings (--pi)")
    ap.add_argument("--bursts", type=int, default=20)
    ap.add_argument("--interval", type=float, default=0.75)
    ap.add_argument("--warmup", type=float, default=30, help="seconds of silence before the bursts")
    ap.add_argument("--freq", type=float, default=2000)
    ap.add_argument("--dur", type=float, default=0.03, help="burst length, s")
    ap.add_argument("--volume", type=float, default=0.5, help="pw-play volume for the bursts")
    ap.add_argument("--maxlat", type=float, default=0.8, help="longest latency to search, s")
    ap.add_argument("--keep", help="save the recordings (WAV) in this directory")
    ap.add_argument("--json", action="store_true", help="print the summary as one JSON line at the end")
    a = ap.parse_args()

    sink = node_name(a.sink)
    stim = os.path.join(tempfile.mkdtemp(prefix="latmeter-"), "stim.wav")
    stimulus(stim, a.bursts, a.interval, a.freq, a.dur, a.warmup)
    s = run_mic(a, sink, stim) if a.mic else run_pi(a, sink, stim)
    t = s["total_ms"]
    print(f"\nend-to-end latency: median {t['median']} ms (min {t['min']}, max {t['max']}, jitter stdev {t['stdev']})")
    if s["mode"] == "pi":
        print(f"  = PC sink -> Pi mixer {s['link_ms']['median']} ms + mixer ring buffer {s['ringbuf_ms']['median']} ms"
              f"   (level-meter estimate {s['meter_ms']['median'] if s['meter_ms'] else '-'} ms)")
    if a.json:
        print(json.dumps(s))


main()
