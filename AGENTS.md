# AGENTS.md

## Reference setup

This project is tested on, and tuned for, one reference setup:

| | |
|---|---|
| Board | Raspberry Pi Zero W (the original, not the Zero 2 W; ARMv6, one core, 512 MB RAM) |
| Audio | StarTech ICUSBAUDIO2D USB sound card |
| OS | Raspberry Pi OS Lite, Debian 13 "trixie", base system from `deploy/os-setup.sh` |

Treat this as the baseline when changing code, defaults or tuning:

- Changes must keep working on the Zero W (ARMv6 build, one slow core, little RAM,
  Wi-Fi and Bluetooth sharing one chip). Benchmarks and measurements in the README were
  taken on this board.
- Audio defaults (mixer control, sample rate, ALSA config) are verified against the
  ICUSBAUDIO2D. Other USB cards and the I2S DACs listed in the README are supported but
  not part of the reference test setup; say so when a change is only verified on them.
