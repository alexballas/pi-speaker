#!/usr/bin/env python3
"""Pi side of tools/latency-meter.py --pi: an ALSA tap in front of the shared mixer.

Runs as root on the Pi, standard library only. For SECS seconds it:
  - routes bluealsa-aplay through `type file` into a FIFO, then on to the usual mixer
    (a runtime-only drop-in under /run/systemd: gone after a reboot even if this dies);
  - records what arrives, stamping each read with the wall clock (when audio entered the mixer);
  - reads the card's buffer and period size (the queue in front of the DAC is modelled
    from them: dmix keeps its write pointer to itself);
  - answers UDP time pings so the PC can measure the clock offset.
Then restores bluealsa-aplay and prints one JSON line with the stamps; the audio is left
in /run/latmeter/tap.raw (S16_LE stereo 44.1 kHz) for the PC to fetch.

usage: sudo python3 latency-tap.py SECS [PORT]
"""
import json, os, select, signal, socket, struct, subprocess, sys, threading, time

SECS = float(sys.argv[1])
PORT = int(sys.argv[2]) if len(sys.argv) > 2 else 55123
DIR = "/run/latmeter"
FIFO, RAW = DIR + "/tap.fifo", DIR + "/tap.raw"
ALSA_CONF = "/etc/alsa/conf.d/99-latmeter.conf"
DROPIN_DIR = "/run/systemd/system/bluealsa-aplay.service.d"
DROPIN = DROPIN_DIR + "/zz-latmeter.conf"
stop = threading.Event()


def log(*a):
    print(*a, file=sys.stderr, flush=True)


def card_status_path():
    out = ""
    for l in open("/etc/speaker/speaker.conf"):
        if l.startswith("OUTPUT="):
            out = l.split("=", 1)[1].strip().strip('"')
    return f"/proc/asound/{out}/pcm0p/sub0/status"


def setup():
    os.makedirs(DIR, exist_ok=True)
    if os.path.exists(FIFO):
        os.unlink(FIFO)
    os.mkfifo(FIFO, 0o666)
    mixer = "speaker_vol" if "pcm.speaker_vol" in open("/etc/asound.conf").read() else "speaker_mix"
    with open(ALSA_CONF, "w") as f:
        f.write(f"""# latency-meter tap (temporary; removed when the measurement ends)
pcm.latmeter_file {{
	type file
	slave.pcm "{mixer}"
	file "{FIFO}"
	format "raw"
}}
pcm.latmeter_tap {{
	type plug
	slave.pcm "latmeter_file"
}}
""")
    os.makedirs(DROPIN_DIR, exist_ok=True)
    with open(DROPIN, "w") as f:
        f.write("[Service]\nExecStart=\nExecStart=/usr/bin/bluealsa-aplay -S --pcm=latmeter_tap "
                "--volume=${BT_VOLUME} --mixer-device=${BT_MIXER_DEVICE} --mixer-name=${BT_MIXER_NAME}\n")


def restore():
    for p in (DROPIN, ALSA_CONF):
        try:
            os.unlink(p)
        except FileNotFoundError:
            pass
    subprocess.run(["systemctl", "daemon-reload"])
    subprocess.run(["systemctl", "restart", "bluealsa-aplay"])


def reader(chunks):
    """Drain the FIFO into RAW; stamp every read. Reopens if the writer reopens."""
    total = 0
    with open(RAW, "wb") as out:
        while not stop.is_set():
            fd = os.open(FIFO, os.O_RDONLY | os.O_NONBLOCK)
            try:
                while not stop.is_set():
                    r, _, _ = select.select([fd], [], [], 0.2)
                    if not r:
                        continue
                    b = os.read(fd, 65536)
                    t = time.time()
                    if not b:  # writer closed; wait for it to come back
                        time.sleep(0.05)
                        break
                    out.write(b)
                    total += len(b)
                    chunks.append((t, total // 4))
            finally:
                os.close(fd)


def hw_params(path):
    """The card's live buffer and period size (frames), read once the stream runs."""
    hw = {}
    for _ in range(100):
        try:
            for l in open(path.replace("/status", "/hw_params")):
                k, _, v = l.partition(":")
                if k.strip() in ("buffer_size", "period_size"):
                    hw[k.strip()] = int(v)
        except (OSError, ValueError):
            pass
        if hw:
            return hw
        time.sleep(0.1)
    return hw


def pinger():
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.bind(("0.0.0.0", PORT))
    s.settimeout(0.2)
    while not stop.is_set():
        try:
            b, a = s.recvfrom(64)
        except socket.timeout:
            continue
        s.sendto(b[:12] + struct.pack("!d", time.time()), a)


def main():
    chunks, hw = [], {}
    def bail(*_):
        raise SystemExit(1)  # unwinds through the finally below, which restores the speaker
    signal.signal(signal.SIGTERM, bail)
    signal.signal(signal.SIGHUP, bail)
    setup()
    try:
        ths = [threading.Thread(target=reader, args=(chunks,), daemon=True),
               threading.Thread(target=pinger, daemon=True)]
        for t in ths:
            t.start()
        subprocess.run(["systemctl", "daemon-reload"], check=True)
        subprocess.run(["systemctl", "restart", "bluealsa-aplay"], check=True)
        log("READY")
        hw = hw_params(card_status_path())
        time.sleep(SECS)
    finally:
        restore()  # while the reader still drains the FIFO, so the writer never blocks
        stop.set()
    print(json.dumps({"rate": 44100, "chunks": chunks, "hw": hw}))


main()
