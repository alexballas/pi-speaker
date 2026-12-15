# pi-speaker

Turn a **Raspberry Pi Zero W** and a USB sound card (or an I2S DAC) into a wireless speaker
that plays from **AirPlay 2**, **UPnP/DLNA** and **Bluetooth**, all at once, through one
mixer, with one volume control, and a small web page to set it up.

It is built for the Zero W's limits (one ARMv6 core, 426 MB of RAM, Wi-Fi and Bluetooth
on one chip): about **110 MB of RAM in use**, the web UI costs nothing until it is opened,
the receivers start after Wi-Fi rather than on the boot path, and Bluetooth plays with
about **70 ms** of latency on the Pi.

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
  G["speakerd bt-agent"] -. "pairing,<br/>latency control" .-> B
```

## Features

- **Three receivers, one output.** AirPlay 2 (shairport-sync), UPnP/DLNA MediaRenderer
  (upmpdcli + MPD) and Bluetooth A2DP sink (BlueALSA) all play into one ALSA `dmix`, so
  they can even play at the same time.
- **One volume.** The web UI slider, the AirPlay slider, a DLNA app's volume and the
  phone's Bluetooth volume all move the same control (the card's hardware mixer, or a
  `softvol` when it has none).
- **Web UI** at `http://<hostname>.local/`: speaker name, turn receivers on or off, pick
  the output card, volume control and DAC overlay, set the volume, open a 3-minute
  Bluetooth pairing window, forget paired devices, reboot. It shows what is playing, boot
  times, temperature and uptime.
- **One settings file.** `/etc/speaker/speaker.conf` is the only thing to edit; every
  service config is generated from it.
- **Low-latency Bluetooth** for any sender and sample rate, without dropouts (see
  [Bluetooth latency](#bluetooth-latency)).
- **Light.** The web UI is socket-activated and exits after 3 idle minutes; MPD starts only
  when a DLNA client connects; our own MPD build starts in 1.3 s instead of 19 s.
- **Gentle on the SD card.** The system journal can be kept in RAM (`boot-tune.sh`).

## Requirements

| | |
|---|---|
| Board | Raspberry Pi Zero W (tuned for it; `speakerd` is built for ARMv6) |
| OS | Raspberry Pi OS Lite, Debian 13 "trixie" |
| Network | Wi-Fi managed by `systemd-networkd` + `wpa_supplicant@wlan0` (the receivers wait for `wlan0` with `systemd-networkd-wait-online`) |
| Audio | A USB sound card, or a supported I2S DAC (HiFiBerry, IQaudIO, JustBoom, Allo Boss, MAX98357A, Google Voice HAT) |
| To build | A Linux PC with Go ≥ 1.24; for MPD also clang, meson, ninja, rsync |

## Install

1. **AirPlay 2 base** (on the Pi, once). Builds nqptp and shairport-sync from source:

   ```sh
   sh pi-build.sh
   ```

2. **Build** (on the PC):

   ```sh
   CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=6 \
     go build -trimpath -ldflags="-s -w" -o deploy/speakerd .
   ./build-mpd.sh user@raspberrypi.local     # cross-compiles deploy/mpd (~30 s)
   ```

3. **Deploy:**

   ```sh
   scp -r deploy user@raspberrypi.local:speaker-deploy
   ssh user@raspberrypi.local sudo speaker-deploy/install.sh
   ```

   `install.sh` can be run again at any time. On its first run it backs up every file it
   will start generating to `/root/speakerd-backup/` and takes the speaker name and output
   from the existing `shairport-sync.conf`.

4. **Optional boot tuning** (see [Boot time](#boot-time)); reversible with `--undo`:

   ```sh
   ssh user@raspberrypi.local sudo speaker-deploy/boot-tune.sh
   ```

Then open `http://raspberrypi.local/`.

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
| `/etc/speaker/bluealsa-aplay.env` | Bluetooth volume control |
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
| 6600 (localhost) | `mpd` | Started by `mpd.socket` when upmpdcli connects |
| — | `bluealsa`, `bluealsa-aplay` | A2DP sink, SBC |
| — | `speakerd bt-agent` | Pairing agent ("Just Works") and Bluetooth latency regulator |
| 5353/udp | `avahi-daemon` | Announces the host, AirPlay and the web UI |

### Why our own MPD

Debian's MPD links 326 libraries and needs about 19 s (9 s of CPU) and 46 MB just to start
on the Zero W. `build-mpd.sh` cross-compiles a minimal MPD 0.24.5 (curl input, FFmpeg
decoders for MP3/AAC/FLAC/Ogg/Opus/WAV/ALAC, ALSA output, systemd) with clang and lld,
against a sysroot copied from the Pi, from a signature-checked tarball. It starts in about
1.3 s.

### Bluetooth latency

Measured on the Pi with a 48 kHz laptop sender: **~480 ms → ~70 ms**, with no regular
dropouts.

| Stage | Setting | Why |
|---|---|---|
| Stream pipe (BlueALSA → bluealsa-aplay) | Regulated by `speakerd bt-agent` (`btlatency.go`) | Senders deliver audio in clumps (gaps up to ~60 ms), and the backlog that forms when a stream starts never drains by itself. The regulator gives the pipe room for 186 ms but holds its lowest fill over each 10 s near 20 ms, discarding the excess 10 frames (~0.2 ms) at a time, which is inaudible. It also absorbs a sender whose clock runs fast. |
| Shared mixer (`dmix`) | 1176-frame buffer (27 ms), 294-frame period | 294 = 147 × 2 and 44100/48000 = 147/160, so a 48 kHz stream gets exact 320-frame periods through ALSA's rate converter instead of a rounded, drifting ratio. |
| Scheduling | Real-time priority for `bluealsa-aplay` and BlueALSA's IO threads | Debian's `bluealsa` unit forbids real-time scheduling; the drop-in re-allows it. |
| Sample rate | `--a2dp-force-audio-cd` | Asks senders for 44.1 kHz so nothing is resampled. Senders that start the connection may still choose 48 kHz, which the settings above handle. |

What is left is set by the radio: packets arrive 2–3 at a time with spreads of 45–69 ms
(measured with `btmon`), and the Zero W's Wi-Fi and Bluetooth share one chip. Expect an
occasional short glitch when the link stalls. Wi-Fi power saving made no difference.

### Boot time

`deploy/boot-tune.sh` masks systemd generators that do nothing on this board, keeps the
camera and codec drivers from loading, starts sshd only on connection, and keeps the
journal in RAM (capped at 8 MB). Measured on a Zero W (kernel clock):

| | Before | After |
|---|---|---|
| systemd userspace | 28.9 s | ~20.3 s |
| Generators done | ~12 s | ~7 s |
| Bluetooth ready | ~50 s | ~39 s |
| Wi-Fi address (AirPlay/UPnP reachable) | ~27.5 s* | ~27.4 s |

\* already with the generator fix; before it, everything happened ~5 s later.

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

</details>

### Resource use

Measured with all three receivers enabled (PSS): MPD 17.5 MB (only while UPnP is in use),
shairport-sync 11 MB, upmpdcli 6.5 MB, BlueALSA ~5 MB, `speakerd` 0 MB idle (8.7 MB with
the web UI open). In total about 110 MB of 426 MB.

## Repository layout

| Path | What |
|---|---|
| `main.go` | `speakerd serve \| apply \| bt-agent` |
| `config.go` | `speaker.conf`: fields, validation, DAC overlay list |
| `apply.go` | Generates every config file and (re)starts services |
| `web.go`, `index.html` | Web UI and its JSON API |
| `system.go` | Sound cards, mixers, volume, what is playing, boot times |
| `bt.go` | Bluetooth pairing agent and adapter settings |
| `btlatency.go` | Bluetooth stream latency regulator |
| `build-mpd.sh` | Cross-compiles the minimal MPD |
| `pi-build.sh` | Builds nqptp and shairport-sync (AirPlay 2) on the Pi |
| `deploy/` | `install.sh`, `boot-tune.sh`, systemd units and drop-ins, MPD binary target |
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

## Ideas

- **Lip sync.** The speaker reports a delay of 0 to Bluetooth senders, so video players
  cannot compensate. BlueALSA 4.3.1 never sends its delay to BlueZ (upstream's development
  branch does); a small patch would let `speakerd` report the measured value.
- **Hi-res UPnP.** `dmix` runs at 16-bit/44.1 kHz; 24-bit and 48/96 kHz files are reduced
  with ALSA's linear converter. A 24-bit `dmix` and MPD built with soxr would keep more.
