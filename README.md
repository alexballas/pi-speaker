# pi-speaker

Turn a **Raspberry Pi Zero W** and a USB sound card (or an I2S DAC) into a wireless speaker
that plays from **AirPlay 2**, **UPnP/DLNA** and **Bluetooth**, all at once, through one
mixer, with one volume control, and a small web page to set it up.

It is built for the Zero W's limits (one ARMv6 core, 426 MB of RAM, Wi-Fi and Bluetooth
on one chip): about **115 MB of RAM in use**, **~7% CPU when idle** and **~35% while
Bluetooth plays**, the web UI costs nothing until it is opened, the receivers start after
Wi-Fi rather than on the boot path, and Bluetooth plays about **113 ms** after a PipeWire
laptop sends it (see [Bluetooth latency](#bluetooth-latency) and [Performance](#performance)).

```mermaid
flowchart LR
  A["iPhone / Mac"] -- "AirPlay 2" --> S["shairport-sync<br/>+ nqptp"]
  D["DLNA app / TV"] -- "UPnP :49494" --> U["upmpdcli → MPD<br/>(minimal build)"]
  P["Phone / laptop"] -- "A2DP" --> B["BlueALSA →<br/>bluealsa-aplay"]
  W["Browser"] -- "HTTP :80" --> K["speakerd serve<br/>(Go web UI)"]
  S --> X["ALSA dmix<br/>44.1 kHz"]
  U --> X
  B --> X
  X --> C["USB card / I2S DAC<br/>one volume control"]
  K -. "writes configs,<br/>restarts services" .-> S & U & B
  K -. "volume" .-> C
  G["speakerd bt-agent"] -. "pairing, latency control,<br/>Bluetooth volume sync" .-> B
```

## Features

- **Three receivers, one output.** AirPlay 2 (shairport-sync), UPnP/DLNA MediaRenderer
  (upmpdcli + MPD) and Bluetooth A2DP sink (BlueALSA) all play into one ALSA `dmix`, so
  they can even play at the same time.
- **One volume.** The web UI slider, the AirPlay slider, a DLNA app's volume and the
  phone's Bluetooth volume all move the same control (the card's hardware mixer, or a
  `softvol` when it has none). Dragging a sender's slider follows smoothly, without echoes
  or dropouts (see [Bluetooth volume](#bluetooth-volume)).
- **Web UI** at `http://<hostname>.local/`: speaker name, turn receivers on or off, pick
  the output card, volume control and DAC overlay, set the volume, open a 3-minute
  Bluetooth pairing window, forget paired devices, reboot. It shows what is playing, boot
  times, temperature and uptime.
- **One settings file.** `/etc/speaker/speaker.conf` is the only thing to edit; every
  service config is generated from it.
- **Low-latency Bluetooth** for any sender and sample rate, without dropouts (see
  [Bluetooth latency](#bluetooth-latency)).
- **Light.** The web UI is socket-activated and exits after 3 idle minutes; the AirPlay
  daemons are patched not to poll when idle; our own MPD build (static, audio-only FFmpeg)
  starts in about 1 s instead of 19 s and needs 11 MB.
- **Gentle on the SD card.** The system journal can be kept in RAM (`boot-tune.sh`).

## Requirements

| | |
|---|---|
| Board | Raspberry Pi Zero W (tuned for it; `speakerd` is built for ARMv6) |
| OS | Raspberry Pi OS Lite, Debian 13 "trixie" |
| Network | Wi-Fi managed by `systemd-networkd` + `wpa_supplicant@wlan0`, set up by `deploy/os-setup.sh` (the receivers wait for `wlan0` with `systemd-networkd-wait-online`) |
| Audio | A USB sound card, or a supported I2S DAC (HiFiBerry, IQaudIO, JustBoom, Allo Boss, MAX98357A, Google Voice HAT) |
| To build | A Linux PC with Go ≥ 1.24; for MPD also clang, lld (fetched by the script), llvm-ar/nm/ranlib, meson, ninja, make, rsync, gpg. The Pi needs the header packages listed at the top of `build-mpd.sh` |

## Install

These steps go on top of a Pi that already runs the base OS set up by `deploy/os-setup.sh`;
for a new card start with [Replicate from scratch](#replicate-from-scratch).

1. **AirPlay 2 base** (on the Pi, once). Builds nqptp and shairport-sync from source, at
   pinned commits with the small patches in `patches/` (copy that directory along):

   ```sh
   scp -r pi-build.sh patches user@raspberrypi.local:
   ssh user@raspberrypi.local sh pi-build.sh
   ```

   Running it again is safe: it resets both source trees to the pinned commits and applies
   the patches again.

   The patched Bluetooth player is a separate, short build (~2 min; see
   [Bluetooth latency](#bluetooth-latency)). Without it `install.sh` uses Debian's player:

   ```sh
   scp -r pi-build-aplay.sh patches user@raspberrypi.local:
   ssh user@raspberrypi.local sh pi-build-aplay.sh
   ```

2. **Build** (on the PC):

   ```sh
   CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=6 \
     go build -trimpath -ldflags="-s -w" -o deploy/speakerd .
   ./build-mpd.sh user@raspberrypi.local     # static FFmpeg, then MPD -> deploy/mpd (~1 min)
   ```

3. **Deploy:**

   ```sh
   scp -r deploy user@raspberrypi.local:speaker-deploy
   ssh user@raspberrypi.local sudo speaker-deploy/install.sh
   ```

   `install.sh` can be run again at any time. On its first run it backs up every file it
   will start generating to `/root/speakerd-backup/` and takes the speaker name and output
   from the existing `shairport-sync.conf`. It also compiles the Bluetooth regulator's small
   C helper (`deploy/btreg.c`) with the Pi's own `cc`.

4. **Optional boot tuning** (see [Boot time](#boot-time)); reversible with `--undo`:

   ```sh
   ssh user@raspberrypi.local sudo speaker-deploy/boot-tune.sh
   ```

Then open `http://raspberrypi.local/`.

## Replicate from scratch

Everything this speaker runs is reproduced by the scripts in this repository, in this order:

1. **Flash** Raspberry Pi OS Lite (32-bit), Debian 13 "trixie", with Raspberry Pi Imager.
   In its settings set the hostname, your user and an SSH key, the Wi-Fi network and its
   country, and the time zone and keyboard. Boot it once and log in over SSH.
2. **Base OS** (on the Pi): Wi-Fi through systemd-networkd + wpa_supplicant instead of
   NetworkManager (it takes over the network NetworkManager is connected to; WPA2-Personal,
   hidden networks too), DNS as a static `/etc/resolv.conf`, config.txt and cmdline.txt for a
   headless speaker, the Wi-Fi driver loaded early, unused units masked, cloud-init removed.
   wpa_supplicant checks the new configuration before NetworkManager is turned off, and on
   the first boot after the switch a watchdog brings NetworkManager back (and reboots) if
   wlan0 has no address within 3 minutes. Then reboot:

   ```sh
   scp deploy/os-setup.sh user@raspberrypi.local:
   ssh user@raspberrypi.local sudo ./os-setup.sh   # or --ssid NAME --psk PASS [--hidden] [--country CC]
   ssh user@raspberrypi.local sudo reboot
   ```

   `sudo ./os-setup.sh --check` lists what it would change and changes nothing;
   `--undo` gives Wi-Fi back to NetworkManager.
3. **AirPlay 2**: `pi-build.sh` with `patches/`, and the patched Bluetooth player:
   `pi-build-aplay.sh` (see [Install](#install), step 1).
4. **Build** `deploy/speakerd` and `deploy/mpd` on the PC, then **deploy** with
   `install.sh` (Install, steps 2-3).
5. **Boot tuning**: `boot-tune.sh` (Install, step 4), then reboot.
6. Open `http://raspberrypi.local/` and choose the output card.

What a fresh install does not bring back, because it belongs to one device: Bluetooth
pairings (`/var/lib/bluetooth`), SSH host keys, the Wi-Fi password, `/etc/speaker/speaker.conf`
(the web UI writes it) and the saved mixer volume (`/var/lib/alsa/asound.state`). Copy those
across if you want the same identity. Packages also move on: apt installs the current
versions of upmpdcli, BlueALSA and the kernel, while shairport-sync, nqptp, MPD and FFmpeg
are pinned.

For an exact copy of a working card, image it from the PC (card in a reader, `/dev/sdX` as
listed by `lsblk`):

```sh
sudo dd if=/dev/sdX bs=4M status=progress | zstd -T0 > pi-speaker.img.zst   # back up
zstd -dc pi-speaker.img.zst | sudo dd of=/dev/sdX bs=4M status=progress       # restore
```

## Configuration

Use the web UI, or edit `/etc/speaker/speaker.conf` and run `sudo speakerd apply`:

```sh
NAME="Pi Speaker"
AIRPLAY=1
UPNP=1
BLUETOOTH=1
OUTPUT="Device"        # ALSA card id; empty = discard audio
MIXER="Speaker"        # hardware volume control; empty = software volume
DAC_OVERLAY=""         # I2S DAC dtoverlay; empty = USB audio
```

`speakerd apply` rewrites only the files whose content changed and restarts only the
services affected. Generated, so don't edit them by hand:

| File | Holds |
|---|---|
| `/etc/shairport-sync.conf` | name, output, hardware mixer |
| `/etc/asound.conf` | `dmix` on the chosen card, plus `softvol` without a hardware mixer |
| `/etc/upmpdcli.conf` | name |
| `/etc/mpd.conf` | output and volume control |
| `/etc/speaker/bluealsa-aplay.env` | Bluetooth volume control (synced by `speakerd bt-agent`) |
| end of `/boot/firmware/config.txt` | DAC overlay; `disable-bt` when Bluetooth is off (needs a reboot) |

Pick the card's **hardware** volume control when it has one (the UI preselects it): then
AirPlay moves the shared volume too. With software volume, AirPlay still attenuates per
stream.

## How it works

### Processes and ports

| Port | Process | Notes |
|---|---|---|
| 80 | `speakerd serve` | Started by `speakerd.socket` on the first request; exits after 3 idle min |
| 7000 + others | `shairport-sync`, `nqptp` | AirPlay 2 |
| 49494 | `upmpdcli` | One UPnP MediaRenderer (OpenHome off) |
| 6600 (localhost) | `mpd` | Started by `mpd.socket` when upmpdcli connects (at boot: upmpdcli keeps a connection open) |
| — | `bluealsa`, `bluealsa-aplay` | A2DP sink, SBC |
| — | `speakerd bt-agent` | Pairing agent ("Just Works"), Bluetooth latency regulator (one `btreg` helper per stream), Bluetooth volume sync, 44.1 kHz request |
| 5353/udp | `avahi-daemon` | Announces the host, AirPlay and the web UI |

### Why our own MPD

Debian's MPD links 326 libraries and needs about 19 s (9 s of CPU) and 46 MB just to start
on the Zero W. `build-mpd.sh` cross-compiles a minimal MPD 0.24.5 (curl input, FFmpeg
decoders for MP3/AAC/FLAC/Ogg/Opus/WAV/ALAC, ALSA output, systemd) with clang and lld,
against a sysroot copied from the Pi, from a signature-checked tarball.

FFmpeg is built too: static and audio-only (signature-checked 7.1.6, the same version as
Debian's, with the ARMv6/VFP assembly), because Debian's shared FFmpeg pulled ~140 more
libraries (x264, x265, aom, rsvg, X11, bluray…) into MPD. On the Zero W, MPD now starts in
about 1 s (it took 4–10 s, and upmpdcli's first connection timed out at boot), uses
11 MB (RSS) instead of 29 MB when idle, and 15–30% less CPU while playing. Decoded audio
is bit-identical to Debian's FFmpeg. Formats: MP3, AAC/ALAC (m4a/mp4), FLAC, Ogg Vorbis,
Opus, WAV/W64/AIFF/CAF/AU, WMA (incl. Pro and Lossless), APE, WavPack, AC3/E-AC3, DTS,
TrueHD, TTA, TAK, Shorten, Musepack, DSF/DFF; JPEG/PNG/BMP decoders are there only so that
files with cover art open quickly. FFmpeg's network protocols are left out (curl does the
HTTP), so rtsp://, rtp://, mms:// and HLS URLs do not play; DLNA does not use them.
MPD's output and ALSA I/O threads run at real-time priority 40 (`LimitRTPRIO=40`), below
Bluetooth's 50: the shared mixer's buffer is only 27 ms.

During playback MPD keeps an 8 MiB buffer of decoded audio, and downloads each HTTP track
of up to 128 MiB whole into RAM (a compile-time constant in MPD 0.24): a 24/96 FLAC can
take ~70 MB while it plays.

### AirPlay idle cost

shairport-sync c8ab4bd (5.8.2) and nqptp ab8fb67 (1.2.9) are pinned together (their shared
memory interface, smi11, must match) and patched (`patches/`):

- `shairport-sync-idle-wakeups.patch`: the exit manager waits on a semaphore instead of
  waking every 10 ms, and the ALSA buffer-monitor thread is only started when
  `disable_standby_mode` needs it (here dmix and the other receivers keep the card running).
- `nqptp-select-timeout.patch`: nqptp sleeps up to 1 s instead of a fixed 10 ms; it wakes
  every 50 ms only while a sender's clock has gone silent and needs a wake-up announcement.

On the Zero W every clock read is a system call (no vDSO timer), so these loops were not
cheap: shairport-sync and nqptp used ~2% CPU each with nothing playing; now ~0% and nqptp
wakes about once a second. shairport-sync is also built without soxr: it only uses soxr
interpolation above 60 ms of output buffer, and the dmix buffer is 27 ms, yet with soxr
compiled in it ran a 1.5 s CPU benchmark at every start. (If the dmix buffer is ever raised
above 60 ms, reconsider this.)

### Bluetooth latency

`tools/latency-meter.py` measures it end to end: it plays tone bursts to the speaker from a
PipeWire PC and finds each one in the PC's sink monitor and, through a temporary ALSA tap,
on its way into the Pi's mixer (clocks aligned by UDP pings to about ±1 ms), plus the
mixer's ring buffer. From a PipeWire laptop: **~113 ms** (103–122 ms across connections) from
the PC's Bluetooth output to the DAC. Of that, the Pi holds ~50 ms in the stream pipe
(median; the regulator keeps its *lowest* fill near 20 ms, and the sender's clumps sit on
top) and ~23 ms in the mixer's ring buffer; the rest is the sender's own buffering and the
radio, and it varies by connection.

| Stage | Setting | Why |
|---|---|---|
| Stream pipe (BlueALSA → bluealsa-aplay) | Regulated by `speakerd bt-agent` (`btlatency.go`); the per-stream 50 ms loop runs in a small C helper, `/usr/local/lib/speaker/btreg` (`deploy/btreg.c`) | Senders deliver audio in clumps (gaps up to ~60 ms), and the backlog that forms when a stream starts never drains by itself. The regulator gives the pipe room for 186 ms but holds its lowest fill over each 10 s near 20 ms (882 frames at 44.1 kHz, 960 at 48 kHz), discarding the excess 10 frames (~0.2 ms) at a time, which is inaudible. After a start or a pause the first window is only 2 s (keeping ~60 ms), and it cuts 20 frames at a time while more than 45 ms is pending, so a backlog clears in ~10–20 s instead of 20–40 s. It also absorbs a sender whose clock runs fast. The helper exists because Go's runtime made ~20 clock system calls per tick on this board: the agent went from 2.4% CPU while streaming to 0.7% with the helper (speakerd falls back to its own identical loop without it). |
| Stream start | `bluealsa-aplay` patched (`patches/bluealsa-aplay-prebuffer.patch`, built by `pi-build-aplay.sh` into `/usr/local/bin`) to collect ~85 ms in the pipe before its first write (100 ms asked, capped at half the pipe; a sound shorter than that plays after 250 ms) | ALSA starts playing once the mixer's 27 ms buffer is full, and at that moment that is the whole reserve: the next gap between the sender's clumps ran it dry, again and again until the stalls had built a backlog. Ten starts from a PipeWire laptop: 7 underran with Debian's player (35 underruns), none with the patch. The first sound comes ~70–110 ms later; the regulator then trims the pipe to the same level as before. |
| Shared mixer (`dmix`) | 1176-frame buffer (27 ms), 294-frame period | 294 = 147 × 2 and 44100/48000 = 147/160, so a 48 kHz stream gets exact 320-frame periods through ALSA's rate converter instead of a rounded, drifting ratio. |
| Scheduling | Real-time priority for `bluealsa-aplay` and BlueALSA's IO threads | Debian's `bluealsa` unit forbids real-time scheduling; the drop-in re-allows it. |
| Sample rate | `--a2dp-force-audio-cd` | Asks senders for 44.1 kHz so nothing is resampled. Senders that start the connection (a PipeWire laptop) still pick 48 kHz, which the settings above handle. `speakerd bt-agent` asks such senders to switch (`btcodec.go`, through BlueALSA's SelectCodec with the same bitpool; a ~1 s gap at the start): that removes ALSA's linear resampler and measured ~8 points less CPU while streaming, but from a PipeWire laptop ~20 ms *more* end-to-end latency (the laptop resamples and buffers instead), and BlueALSA 4.3.1 often refuses the request right after a connection ("SEP codec not available"); the stream then stays at 48 kHz. It is on by default: speaker-bt-agent.service sets `Environment=SPEAKER_BT_PREFER_44K=1`, to keep 48 kHz streams off the 44.1 kHz mixer. Set it to `0` there to turn it off. |

What is left is set by the radio: packets arrive 2–3 at a time with spreads of 45–69 ms
(measured with `btmon`), and the Zero W's Wi-Fi and Bluetooth share one chip. Expect an
occasional short glitch when the link stalls. Wi-Fi power saving made no difference, to
Bluetooth latency or to network round trips.

### Bluetooth volume

`bluealsa-aplay --volume=mixer` keeps the sender's Bluetooth volume and the card's volume
control in step itself, but it writes every change of the card's control back to BlueALSA as
the new Bluetooth volume. While someone drags a laptop's volume slider, those write-backs
carry stale values; they fight the incoming steps (the volume goes up and down and keeps
moving for ~25 s after the slider stops), and each one makes BlueALSA call BlueZ
synchronously, which fails ("Unable to set volume") and starves the audio pipe (dropouts).
One minute of dragging measured 240 stale write-backs, 758 dropped-frame overruns and 21
underruns.

So `speakerd bt-agent` does the sync instead (`btvol.go`), and bluealsa-aplay runs with
`--volume=none`: it applies only the latest Bluetooth volume to the card (one writer,
latest value wins), never echoes its own writes back, and reports real changes made
elsewhere (web UI, AirPlay, DLNA) to the senders. It talks to the card through ALSA control
ioctls (`alsactl.go`), with alsa-lib's own dB mapping ported line by line (`alsatlv.go`,
checked against ~50,000 values from libasound), so every volume position is exactly what it
was. The same 15 s rough drag: 0 overruns, 0 underruns, 35 card writes instead of 729, and
the volume settles 0.24 s after the slider stops.

To hand the sync back to bluealsa-aplay: `sudo touch /etc/speaker/bt-volume-aplay`, then
`sudo speakerd apply`.

### Boot time

`deploy/boot-tune.sh` masks systemd generators that do nothing on this board, keeps the
camera and codec drivers from loading, starts sshd only on connection, keeps the journal in
RAM (capped at 8 MB), runs the CPU at full speed (`performance` governor) and keeps the
Wi-Fi address through a brief loss of the link. Measured on a Zero W (kernel clock):

| | Before | After |
|---|---|---|
| systemd userspace | 28.9 s | ~20.3 s |
| Generators done | ~12 s | ~7 s |
| Bluetooth ready | ~50 s | ~39 s |
| Wi-Fi address (AirPlay/UPnP reachable) | ~27.5 s* | ~27.4 s |

\* already with the generator fix; before it, everything happened ~5 s later.

With this version (static MPD, no soxr benchmark, video drivers blacklisted): 4.2 s kernel
+ 19.9 s userspace, MPD started 1.8 s after it was asked (was 8.5 s, and upmpdcli's first
connection timed out), Bluetooth agent ready at 38.1 s.

<details>
<summary>Findings</summary>

- `dev-mmcblk0p2.device` showing ~19 s in `systemd-analyze blame` is not a wait: there is
  no initramfs, the kernel mounts root at ~3.6 s, and the unit only turns "active" when
  udev gets to it.
- `rpi-swap-generator` (a shell script) took ~3.4 s before any unit could start, and its
  zram swap sat on the path to `local-fs.target`. Masked: no swap, which is fine at
  ~110 MB in use.
- udev coldplug costs ~10 s of CPU on the single core; whatever udev loads (wlan0 naming,
  `hci_uart`, camera drivers) arrives late. So Bluetooth is started by
  `speaker-bt-start.service` right after Wi-Fi has an address instead of waiting for
  udev's `bluetooth.target`. Loading `hci_uart` at boot instead made the Wi-Fi address
  ~5 s later (same chip, same core).
- `StartupCPUWeight=` on the receivers got the address ~2 s earlier but delayed everything
  else more: not used.
- sshd via `ssh.socket`: userspace 23.3 → 20.3 s; readiness milestones gained ~0–1 s.
- Measure without SSH polling during boot; on one core it skews the numbers.
- The camera and codec drivers' `install … /bin/true` lines stop loads by name, but udev
  loads them by alias and modprobe loads their dependencies (videodev, videobuf2,
  v4l2_mem2mem) before it gets to `install`; `blacklist` is checked first, so those stay out
  too, along with `drm` (pulled in by systemd-logind; the console is fbdev).
- CPU governor: under the speaker's steady real-time load, `ondemand` switched between 700
  and 1000 MHz up to ~1700 times a minute (each a blocking firmware call); `performance`
  measured 10–25% less CPU on the Bluetooth path at the same temperature (~43 °C, no
  throttling).
- `IgnoreCarrierLoss=10s` (a drop-in next to the `.network` file that matches wlan0): a
  2 s Wi-Fi drop used to lose the DHCP lease and every mDNS record and take 7.6 s to come
  back (4.2 s without replies); now the address and the announcements stay and it takes
  3.0 s (3.4 s without replies).

</details>

### Resource use

Measured with all three receivers enabled (PSS): MPD 5 MB idle, shairport-sync 11 MB,
upmpdcli 6.5 MB, BlueALSA ~5 MB, `speakerd` bt-agent ~4 MB, the web UI 0 MB until it is
opened. In total about 115 MB of 426 MB in use.

### Web UI

`/api/status`, polled every 3 s while the page is open, answers from cached state and
refreshes each part only when it can have changed: Bluetooth devices on BlueZ signals,
the volume on the card's control events, boot times once, the mixer list when
`/proc/asound/cards` changes, what is playing from `/proc/asound` and the three players'
cgroups (every process is scanned only for an unknown player), service states in one
systemd call. Saving settings starts and restarts units through systemd's D-Bus API. The
web volume slider stores the mixer state 5 s after the last change rather than on every
change (`alsa-restore.service` also stores it at a clean shutdown).

## Performance

Before and after this version, measured on the Zero W with `tools/bench/bench.sh` from a
PipeWire laptop (USB card, all receivers on):

| | Before | After |
|---|---|---|
| CPU, idle | 12.8% | **6.6%** |
| CPU, Bluetooth playing (48 kHz sender) | 40.2% | **35.2%** (26.9% when the sender accepts the 44.1 kHz switch) |
| CPU, DLNA 16/44.1 FLAC | 36.9% | **19.2%** |
| CPU, DLNA 24/96 FLAC | 38.6% | **31.0%** |
| Context switches/s, idle | 1185 | **493** |
| Memory in use, idle | 130 MB | **114 MB** |
| MPD memory, idle (RSS) | 29 MB | **11 MB** |
| Bluetooth: Pi stream buffer (median) | 55 ms | 52 ms |
| Bluetooth: end to end from a PipeWire laptop | ~113 ms | ~113 ms |
| Bluetooth, 10 min of streaming: underruns / overruns | – | 1 / 0 |
| Web `/api/status` while Bluetooth plays | 553 ms | **110 ms** |
| Web `/api/status`, idle | 330 ms | **55 ms** |
| Web volume change | 209 ms | **92 ms** |
| Bluetooth volume drag: overruns / underruns | 758 / 21 | **0 / 0** |
| Boot (kernel + userspace) | 26.2 s | **24.0 s** |

`tools/bench/bench.sh LABEL` runs the scenarios (idle, Bluetooth, DLNA, web, latency, a
dropout soak) and `tools/bench/compare.py BEFORE AFTER` prints the table.

## Repository layout

| Path | What |
|---|---|
| `main.go` | `speakerd serve \| apply \| bt-agent` |
| `config.go` | `speaker.conf`: fields, validation, DAC overlay list |
| `apply.go` | Generates every config file and (re)starts services |
| `web.go`, `index.html` | Web UI and its JSON API |
| `system.go` | Sound cards, mixers, volume, what is playing, boot times |
| `bt.go`, `btcache.go` | Bluetooth pairing agent and adapter settings; cached Bluetooth status for the web UI |
| `btlatency.go`, `deploy/btreg.c` | Bluetooth stream latency regulator and its C helper |
| `btvol.go`, `alsactl.go`, `alsatlv.go`, `volctl.go` | Bluetooth volume sync; ALSA control ioctls and alsa-lib's dB mapping; volume event cache |
| `btcodec.go` | Asks 48 kHz SBC senders for 44.1 kHz (on by default, set in speaker-bt-agent.service) |
| `build-mpd.sh` | Cross-compiles the minimal MPD with a static, audio-only FFmpeg |
| `pi-build.sh`, `patches/` | Builds nqptp and shairport-sync (AirPlay 2) on the Pi, pinned and patched |
| `pi-build-aplay.sh` | Builds the patched `bluealsa-aplay` (pre-buffer at stream start) on the Pi |
| `deploy/` | `os-setup.sh` (base OS), `install.sh`, `boot-tune.sh`, systemd units and drop-ins, MPD binary target |
| `tools/` | `latency-meter.py` (end-to-end Bluetooth latency), `bench/` (before/after benchmark) |
| `docs/stack.html` | Illustrated overview of the stack |

## Security

The web UI has **no login**: anyone on the local network can change settings or reboot the
speaker. Cross-site requests are refused. Bluetooth is never discoverable unless the
pairing window is opened in the web UI; already-paired devices can always connect.

## Notes

- upmpdcli (libnpupnp 6.3) does not decode numeric character references in SOAP
  arguments: DIDL-Lite metadata escaped with `&#34;` (Go's `encoding/xml` default) loses
  its title and art; `&quot;` or a raw `"` works. Playback is unaffected.
- `install.sh` only purges dependencies orphaned by its own removals, never pre-existing
  orphans. It removes gmediarender and Debian's MPD left by earlier versions.
- Bluetooth was soft-blocked by rfkill on a fresh install; `speakerd` unblocks it when
  Bluetooth is enabled.
- The AirPlay 2 build of shairport-sync accepts a classic AirPlay (RAOP) connection, e.g.
  from PipeWire's `raop-discover` module, but does not play it; AirPlay 2 senders (Apple
  devices, go2tv) play.

## Ideas

- **Lip sync.** The speaker reports a delay of 0 to Bluetooth senders, so video players
  cannot compensate. BlueALSA 4.3.1 never sends its delay to BlueZ (upstream's development
  branch does); a small patch would let `speakerd` report the measured value.
- **Smaller MPD downloads.** Lowering MPD's whole-file buffer cap (128 MiB, a constant in
  `BufferedInputStream.hxx`) to e.g. 32 MiB would bound memory during hi-res playback, at
  the cost of streaming larger files with less cover for Wi-Fi stalls.
- **Hi-res UPnP.** `dmix` runs at 16-bit/44.1 kHz; 24-bit and 48/96 kHz files are reduced
  with ALSA's linear converter. A 24-bit `dmix` and MPD built with soxr would keep more.
