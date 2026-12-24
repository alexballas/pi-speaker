# pi-speaker

Turn a **Raspberry Pi Zero W** and a USB sound card (or an I2S DAC) into a wireless speaker
that plays from **AirPlay 2**, **UPnP/DLNA** and **Bluetooth**, all at once, through one
mixer, with one volume control, and a small web page to set it up.

It is built for the Zero W's limits (one ARMv6 core, 512 MB of RAM, Wi-Fi and Bluetooth
on one chip): under **100 MB of RAM in use**, **~7% CPU when idle** and **~25% while
Bluetooth plays**, the web UI costs nothing until it is opened, AirPlay answers **7 s** after
the kernel starts and Bluetooth is ready after **10 s**, and Bluetooth plays about **128 ms** after a PipeWire
laptop sends it (see [Boot time](#boot-time), [Bluetooth latency](#bluetooth-latency) and
[Performance](#performance)).

```mermaid
flowchart LR
  A["iPhone / Mac"] -- "AirPlay 2" --> S["shairport-sync<br/>+ nqptp<br/>(slim FFmpeg libs)"]
  D["DLNA app / TV"] -- "UPnP :49494" --> U["upmpdcli → MPD<br/>(minimal build,<br/>soxr to 44.1 kHz)"]
  P["Phone / laptop"] -- "A2DP" --> B["speaker-bt<br/>(Rust: pairing, SBC,<br/>volume)"]
  W["Browser"] -- "HTTP :80" --> K["speakerd serve<br/>(Go web UI)"]
  S --> X["ALSA dmix<br/>44.1 kHz"]
  U --> X
  B --> X
  X --> C["USB card / I2S DAC<br/>one volume control"]
  K -. "writes configs,<br/>restarts services" .-> S & U & B
  K -. "volume" .-> C
  B -. "volume" .-> C
```

## Features

- **Three receivers, one output.** AirPlay 2 (shairport-sync), UPnP/DLNA MediaRenderer
  (upmpdcli + MPD) and Bluetooth (speaker-bt, our own A2DP receiver) all play into one ALSA `dmix`, so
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
- **Low-latency Bluetooth** for any sender and sample rate, with only rare short gaps, and the
  real delay is reported to the sender (see [Bluetooth latency](#bluetooth-latency)).
- **Light.** The web UI is socket-activated and exits after 3 idle minutes; the AirPlay
  daemons are patched not to poll when idle; our own MPD build (static, audio-only FFmpeg)
  starts in about 1 s instead of 19 s and needs 11 MB.
- **Gentle on the SD card.** The system journal can be kept in RAM (`boot-tune.sh`).

## Requirements

| | |
|---|---|
| Board | Raspberry Pi Zero W (tuned for it; `speakerd` is built for ARMv6) |
| OS | Raspberry Pi OS Lite, Debian 13 "trixie" |
| Network | Wi-Fi managed by `systemd-networkd` + `wpa_supplicant@wlan0`, set up by `deploy/os-setup.sh` (boot never waits for Wi-Fi; only upmpdcli waits for the `wlan0` address, inside its own unit) |
| Audio | A USB sound card, or a supported I2S DAC (HiFiBerry, IQaudIO, JustBoom, Allo Boss, MAX98357A, Google Voice HAT) |
| To build | A Linux PC with Go ≥ 1.24, Rust with the `arm-unknown-linux-gnueabihf` target, clang and rsync; for MPD also lld (fetched by the script), llvm-ar/nm/ranlib, meson, ninja, make, gpg. The Pi needs the header packages listed at the top of `build-mpd.sh` and `build-bt.sh` |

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

2. **Build** (on the PC):

   ```sh
   CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=6 \
     go build -trimpath -ldflags="-s -w" -o deploy/speakerd .
   ./build-bt.sh user@raspberrypi.local      # Bluetooth receiver (Rust) -> deploy/speaker-bt
   ./build-mpd.sh user@raspberrypi.local     # FFmpeg and MPD -> deploy/mpd, deploy/av (~1 min)
   ```

3. **Deploy:**

   ```sh
   scp -r deploy user@raspberrypi.local:speaker-deploy
   ssh user@raspberrypi.local sudo speaker-deploy/install.sh
   ```

   `install.sh` can be run again at any time. On its first run it backs up every file it
   will start generating to `/root/speakerd-backup/` and takes the speaker name and output
   from the existing `shairport-sync.conf`. It also turns off
   the BlueALSA services that earlier versions used (the package stays installed).

4. **Optional boot tuning** (see [Boot time](#boot-time)); reversible with `--undo`:

   ```sh
   ssh user@raspberrypi.local sudo speaker-deploy/boot-tune.sh
   ```

   With `--try` it changes nothing a normal boot uses and only prepares one test boot of the
   [fast boot](#boot-time): `sudo reboot '0 tryboot'`. Any boot after that is a normal one.

Then open `http://raspberrypi.local/`.

## Replicate from scratch

Everything this speaker runs is reproduced by the scripts in this repository, in this order:

1. **Flash** Raspberry Pi OS Lite (32-bit), Debian 13 "trixie", with Raspberry Pi Imager.
   In its settings set the hostname, your user and an SSH key, the Wi-Fi network and its
   country, and the time zone and keyboard. Boot it once and log in over SSH.
2. **Base OS** (on the Pi): Wi-Fi through systemd-networkd + wpa_supplicant instead of
   NetworkManager (it takes over the network NetworkManager is connected to; WPA2-Personal,
   hidden networks too), DNS as a static `/etc/resolv.conf`, config.txt and cmdline.txt for a
   headless speaker, the Wi-Fi driver loaded early, Wi-Fi power saving off, unused units masked, cloud-init removed.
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
3. **AirPlay 2**: `pi-build.sh` with `patches/` (see [Install](#install), step 1).
4. **Build** `deploy/speakerd`, `deploy/speaker-bt` and `deploy/mpd` on the PC, then **deploy** with
   `install.sh` (Install, steps 2-3).
5. **Boot tuning**: `boot-tune.sh` (Install, step 4), then reboot.
6. Open `http://raspberrypi.local/` and choose the output card.

What a fresh install does not bring back, because it belongs to one device: Bluetooth
pairings (`/var/lib/bluetooth`), SSH host keys, the Wi-Fi password, `/etc/speaker/speaker.conf`
(the web UI writes it) and the saved mixer volume (`/var/lib/alsa/asound.state`). Copy those
across if you want the same identity. Packages also move on: apt installs the current
versions of upmpdcli, BlueZ and the kernel, while shairport-sync, nqptp, MPD and FFmpeg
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
| — | `speaker-bt` | The whole Bluetooth side: pairing agent ("Just Works"), A2DP sink (SBC), volume sync. Reads `/etc/speaker/speaker.conf` |
| 5353/udp | `avahi-daemon` | Announces the host, AirPlay and the web UI |

### Why our own MPD

Debian's MPD links 326 libraries and needs about 19 s (9 s of CPU) and 46 MB just to start
on the Zero W. `build-mpd.sh` cross-compiles a minimal MPD 0.24.5 (curl input, FFmpeg
decoders for MP3/AAC/FLAC/Ogg/Opus/WAV/ALAC, soxr resampler, ALSA output, systemd) with clang and lld,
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

MPD converts everything to the mixer's 44.1 kHz/16 bit itself, with soxr ("high"). Left to
ALSA's linear converter, 48 kHz files lost 4.7 dB at 19 kHz and a 15 kHz tone came out with
distortion only 13 dB below it; 44.1 kHz/16-bit files are untouched either way (bit-perfect).
Measured at the mixer's input:

| File | Noise + distortion at 1 kHz | at 15 kHz | Level at 19 kHz |
|---|---|---|---|
| 16/44.1 | −92 dB (the file's own) | −91 dB | 0 dB |
| 24/48, ALSA → soxr | −64 → **−95 dB** | −13 → **−94 dB** | −4.7 → **0 dB** |
| 24/96, ALSA → soxr | −76 → **−95 dB** | −29 → **−94 dB** | −1.1 → **0 dB** |

This costs 8–9 points of CPU while such a file plays (whole system: 28 → 36% at 24/48,
32 → 42% at 24/96) and nothing at 44.1 kHz.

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

`speaker-bt` (`btd/`, Rust) is the whole Bluetooth side in one process: it registers SBC
endpoints with BlueZ, and one real-time thread per stream reads the packets, decodes them
(libsbc), buffers, resamples and writes to the shared mixer. It replaced BlueALSA's two
daemons, a patch to one of them, a regulator that trimmed the pipe between them, and an
agent in `speakerd`.

| Stage | How | Why |
|---|---|---|
| Queue | Collects 80 ms before the first sound, then holds the *lowest* fill (queue + mixer buffer) at 45 ms | Senders deliver audio in clumps (gaps up to ~60 ms). The low point between clumps is the reserve against a late packet; anything above it is needless delay. |
| Holding the level | Plays up to 0.2% fast or slow (0.4%, 7 cents, while far off), decided every 3 s | This works off the backlog that forms when a stream starts (in ~20 s) and absorbs the difference between the sender's clock and the card's. No sample is cut or repeated: the earlier regulator discarded 10-20 frames at a time, up to 20 times a second. |
| Resampler | 32-tap windowed sinc, 512 phases, 16-bit integer (`smlad`), ~2% CPU | Needed for the speed control anyway, so it also converts 48 kHz senders to the mixer's 44.1 kHz, better than ALSA's linear converter. Offering only 44.1 kHz therefore saves nothing (12.8% against 13.0% CPU); `SPEAKER_BT_44K_ONLY=1` in the unit does it anyway. |
| Lost packets | Replaced by the same length of silence, with 3 ms fades | Keeps the timeline, so one loss does not eat into the reserve. |
| Running dry | Fades out, collects 80 ms again, fades in; the 45 ms target rises by 10 ms (up to 90) and comes back down after 10 min | One short gap instead of a burst of clicks. |
| Shared mixer (`dmix`) | 1176-frame buffer (27 ms), 294-frame period; refilled when 14 ms are left | 294 = 147 × 2 and 44100/48000 = 147/160, so other 48 kHz clients get exact 320-frame periods through ALSA's rate converter. |
| Delay report | The measured delay is set as the transport's `Delay` | Senders that use it can keep video in sync. |

Each stream logs one line when it ends (packets, losses, gaps, underruns, lowest reserve);
`SPEAKER_BT_DEBUG=1` in the unit logs the level every 3 s. After a restart of
`speaker-bt` or a reboot, it calls back the senders that were connected when it stopped
(`/var/lib/speaker/bt-connected`), a few times and then no more; one that disconnected by
itself before that is left alone.

`tools/latency-meter.py` measures the delay end to end: it plays tone bursts to the speaker
from a PipeWire PC and finds each one in the PC's sink monitor and, through a temporary ALSA
tap, on its way into the Pi's mixer (clocks aligned by UDP pings to about ±1 ms), plus the
mixer's ring buffer. From a PipeWire PC: **~128 ms** to the DAC, against ~110 ms for the BlueALSA
stack on the same day (single connections; it varied by ~20 ms between connections before).
The meter takes the mixer buffer as always full, which overstates `speaker-bt` by a few ms;
the rest is a larger reserve (`TARGET` in `audio.rs`), kept on purpose: in two
10-minute streams it dipped to 17 and 10 ms without a gap.

What is left is set by the radio: packets arrive 2–3 at a time with spreads of 45–69 ms
(measured with `btmon`), and the Zero W's Wi-Fi and Bluetooth share one chip. Expect an
occasional short glitch when the link stalls.

### Bluetooth volume

The sender's Bluetooth volume and the card's volume control move together (`volume.rs`):
the newest Bluetooth volume goes to the card (a burst of slider steps costs one write), and
changes made elsewhere (web UI, AirPlay, DLNA) go to the sender. The program recognises the
echo of its own changes on both sides, so nothing moves back and forth. When a stream
starts, the card's volume is sent to the sender. Muting the card shows as volume 0. The
mapping is BlueALSA's, 10 dB per halving of the Bluetooth volume, set through alsa-lib's
mixer.

### Boot time

The Zero W has one core, so the order decides the speed. `deploy/boot-tune.sh` does two things;
`--undo` reverts both:

- **Tuning.** Leaves out, or starts later, what a speaker does not need while it boots. It also
  keeps the journal in RAM (capped at 8 MB), runs the CPU at full speed (`performance`
  governor) and keeps the Wi-Fi address through a brief loss of the link.
- **Fast boot** (`deploy/fast/`). The speaker starts first and the rest of the system after it. It
  needs Wi-Fi as `os-setup.sh` sets it up, with DHCP; otherwise it is left out.

Seconds since the kernel started, on a Zero W:

| | Stock-like (first version) | Tuned, normal boot | Fast boot |
|---|---|---|---|
| Sound card usable | – | 15.9 | **3.8** |
| Wi-Fi address | ~27.5 | 16.8 | **5.0** |
| AirPlay answers | – | 17.3 | **6.8** |
| AirPlay announced (mDNS) | – | 18.2 | **8.4** |
| DLNA player running | – | 21.9 | **9.8** |
| Bluetooth ready | ~50 | 22.8 | **10.2** |
| Rest of the system up (`multi-user.target`) | ~34 | **16.9** | 20.0 |

Seen from a PC, from the moment a rebooting speaker stops answering until AirPlay answers
again: 26.8 → **12.6–12.9 s**. A PC that was connected over Bluetooth is called back 1–5 s after
"Bluetooth ready" (it depends on when the PC listens; a missed call is repeated after ~10 s).

#### How the fast boot works

```mermaid
flowchart TD
  K["Linux kernel"] --> I["init (our script)"]
  I -- "starts in the background" --> E["early: drivers, sound card,<br/>wpa_supplicant, first address"]
  I -- "becomes" --> S["systemd: speaker.target"]
  S --> A["dbus, avahi, nqptp,<br/>shairport-sync (AirPlay)"]
  A -- "once AirPlay listens" --> D["upmpdcli → mpd (DLNA)"]
  A -- "once AirPlay listens" --> B["speaker-bt-start → bluetoothd<br/>→ speaker-bt"]
  E -. "address" .-> D & B
  D & B --> R["speaker-rest"]
  R --> M["multi-user.target: journal, udev,<br/>networkd, cron, ssh"]
```

[`docs/boot.html`](docs/boot.html) shows it in detail, with times. Everything is in
`/usr/local/lib/speaker-boot`, and one word in `cmdline.txt` switches it on:
`init=/usr/local/lib/speaker-boot/init`. **If it ever fails, delete that word** (the card's
`bootfs` partition opens on any PC): the Pi then boots the normal way, which uses nothing from
that directory.

Tested on the reference setup (Zero W, ICUSBAUDIO2D): also with Wi-Fi missing for the first 45 s
(Bluetooth ready after 16 s, AirPlay as soon as Wi-Fi is there) and with a root file system that
is not marked clean (systemd checks it as usual). Not tested yet: I2S DACs, and a kernel upgrade.

<details>
<summary>Findings</summary>

- `dev-mmcblk0p2.device` showing ~19 s in `systemd-analyze blame` is not a wait: there is
  no initramfs, the kernel mounts root at ~3.6 s, and the unit only turns "active" when
  udev gets to it.
- `rpi-swap-generator` (a shell script) took ~3.4 s before any unit could start, and its
  zram swap sat on the path to `local-fs.target`. Masked: no swap, which is fine at
  under 100 MB in use.
- udev coldplug cost ~10 s of CPU on the single core, and the sound card came last. The
  replay ran before the sound and Wi-Fi drivers had loaded, so those two were queued behind
  575 events, most of them for virtual consoles, RAM disks and kernel bookkeeping. Now the
  drivers load first, 136 devices are replayed, and udev handles two at a time in order
  instead of ten at once (`speaker-udev-trigger.conf`): 5.4 s of CPU. Masking 44 rule files
  for hardware that is not there would save only ~0.3 s more: not done.
- `speaker-bt-start.service` starts Bluetooth instead of udev's `bluetooth.target`. Both radios
  are one chip: `speaker-bt` calling back its senders while Wi-Fi joins can make the access point
  reject it (one normal boot had an address only after 28.7 s, with a missed first scan and slow
  DHCP as well). In the fast boot it waits for the address, but not beyond 14 s.
- Fast boot: a CPU profile of its first version showed the core busy from 5.5 s on, not waiting
  for the card. Getting one DHCP lease through udev and networkd cost ~2 s of CPU, so BusyBox's `udhcpc`
  gets the first one; networkd takes the same lease over later without dropping the address
  (`KeepConfiguration=static`).
- Fast boot: `wpa_supplicant` starts before systemd, because joining is mostly waiting. Its unit
  then moves the running process into its own cgroup and supervises it as usual.
- Fast boot: systemd loads every unit that a loaded unit mentions. `speaker.target` first brought
  in 171, through `Before=sysinit.target` in journald's units, `After=sound.target`, and
  `local-fs.target` → `emergency.target` → `rescue.service`. Without those mentions it is under
  50, and loading them takes 0.6 s instead of 1.8 s.
- Raspberry Pi OS starts the Wi-Fi radio blocked (`rfkill default_state=0`) until systemd-rfkill
  restores the saved state: `rfkill.default_state=1`.
- The kernel's modules are xz-compressed: ~0.8 s of CPU for those the speaker loads. The fast boot
  has uncompressed copies of its own, renewed by a kernel hook (`deploy/fast/modules`).
- An uncompressed kernel image would not help: it saves ~0.7 s of unpacking, but the firmware
  reads it at 14 MB/s and needs about as much longer to load it.
- In the fast boot the journal starts at ~10 s. Earlier messages of the speaker's services are
  kept, but most carry the time at which the journal read them.
- shairport-sync listened ~5 s after the network was up: Debian's libavcodec loads ~100
  libraries (x265, X11, ...) from the SD card. `build-mpd.sh` builds the three FFmpeg
  libraries it needs with only AAC, ALAC and PCM (1.2 MB, bit-identical output), and
  `install.sh` points its unit at them. Its memory went from 11 to 4 MB too.
- The kernel spent 1.75 of its 4.2 s in one tracing initcall (`init_kprobe_trace`, waiting for
  `trace_eval_init`'s work): `initcall_blacklist=` skips both. To try kernel options safely,
  put them in a `tryboot.txt` and `sudo reboot '0 tryboot'`: a power cycle goes back.
- The Wi-Fi scan takes ~3 s over all channels: `initial_freq_list` tries the last known one
  first. With a wrong channel it still connects, ~5 s later.
- bluetoothd's `hostname` plugin waited for systemd-hostnamed (~2 s).
- `StartupCPUWeight=` on the receivers got the address ~2 s earlier but delayed everything
  else more: not used.
- sshd via `ssh.socket`: userspace 23.3 → 20.3 s; readiness milestones gained ~0–1 s.
- Measure with `tools/bench/boot.py`: it reboots the Pi, watches from the PC and logs in only once
  the boot has settled. SSH polling during boot skews the numbers on one core.
- Never restart with `echo u` and `echo b > /proc/sysrq-trigger`. The forced read-only remount
  marked the root file system as faulty while deleted files were still open; the kernel then
  could not mount it and rebooted in a loop until the card was repaired in a PC (`e2fsck -f -p`).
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

Measured with all three receivers enabled (PSS): MPD 5 MB idle, shairport-sync 4 MB,
upmpdcli 6.5 MB, `speaker-bt` 1.6 MB, the web UI 0 MB until it is
opened. In total under 100 MB of 474 MB in use (the firmware
and kernel keep the rest of the 512).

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

Before and after the first round of tuning (still with the BlueALSA stack), measured on the Zero W with `tools/bench/bench.sh` from a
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

Since then boot has become faster again ([Boot time](#boot-time)), DLNA converts with soxr
(better sound for 8–9 points more CPU on files that are not 44.1 kHz, see
[Why our own MPD](#why-our-own-mpd)), and `speaker-bt` has replaced the BlueALSA stack. Same Zero W and card, 48 kHz pink
noise from a PipeWire PC (CPU from the scheduler's nanosecond counters; the kernel's tick
counters, used above, misjudge short bursts of work by several points):

| | BlueALSA stack | `speaker-bt` |
|---|---|---|
| CPU, Bluetooth playing, whole system | 29.5% | **25.4%** |
| CPU, Bluetooth processes | 17.8% | **13.0%** |
| Memory, Bluetooth processes (PSS) | 16 MB | **1.6 MB** |
| 10 stream starts: gaps or underruns | 0 (7 of 10 before its patch) | 0 |
| End to end from a PipeWire PC | **~110 ms** | ~128 ms |

`tools/bench/bench.sh LABEL` runs the scenarios (idle, Bluetooth, DLNA, web, latency, a
dropout soak) and `tools/bench/compare.py BEFORE AFTER` prints the table.

## Repository layout

| Path | What |
|---|---|
| `main.go` | `speakerd serve \| apply` |
| `config.go` | `speaker.conf`: fields, validation, DAC overlay list |
| `apply.go` | Generates every config file and (re)starts services |
| `web.go`, `index.html` | Web UI and its JSON API |
| `system.go` | Sound cards, mixers, volume, what is playing, boot times |
| `bt.go`, `btcache.go` | Bluetooth adapter settings, pairing window and paired devices for the web UI; cached status |
| `volctl.go` | Volume cache, dropped on the card's control events |
| `btd/` | `speaker-bt`, the Bluetooth receiver (Rust): `main.rs` BlueZ and D-Bus, `audio.rs` buffer and playback, `resample.rs`, `sbc.rs`, `volume.rs` |
| `build-bt.sh` | Cross-compiles `speaker-bt`; `build-bt.sh test` runs its unit tests |
| `build-mpd.sh` | Cross-compiles the minimal MPD with a static, audio-only FFmpeg, and the slim FFmpeg libraries for shairport-sync (`deploy/av/`) |
| `pi-build.sh`, `patches/` | Builds nqptp and shairport-sync (AirPlay 2) on the Pi, pinned and patched |
| `deploy/` | `os-setup.sh` (base OS), `install.sh`, `boot-tune.sh`, systemd units and drop-ins, MPD and FFmpeg binary target |
| `deploy/fast/` | The fast boot: `init` and `early` (before systemd), their helpers, and its systemd units |
| `tools/` | `latency-meter.py` (end-to-end Bluetooth latency), `bench/` (before/after benchmark; `boot.py` measures boot times) |
| `docs/stack.html` | Illustrated overview of the stack |
| `docs/boot.html` | Boot sequence: what starts what, with times |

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
- Bluetooth was soft-blocked by rfkill on a fresh install; `speakerd` and `speaker-bt` unblock it when
  Bluetooth is enabled.
- The AirPlay 2 build of shairport-sync accepts a classic AirPlay (RAOP) connection, e.g.
  from PipeWire's `raop-discover` module, but does not play it; AirPlay 2 senders (Apple
  devices, go2tv) play.

## Ideas

- **Smaller MPD downloads.** Lowering MPD's whole-file buffer cap (128 MiB, a constant in
  `BufferedInputStream.hxx`) to e.g. 32 MiB would bound memory during hi-res playback, at
  the cost of streaming larger files with less cover for Wi-Fi stalls.
- **Hi-res UPnP.** `dmix` runs at 16-bit/44.1 kHz, and 24-bit and 48/96 kHz files are
  reduced to that. A 24-bit `dmix` would keep more.
