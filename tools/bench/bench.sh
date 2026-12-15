#!/bin/bash
# Before/after benchmark of the speaker, driven from a Linux PC with PipeWire that is paired
# with it over Bluetooth.
#
#   tools/bench/bench.sh LABEL [scenario...]      results in tools/bench/results/LABEL-*
#   tools/bench/compare.py BEFORE AFTER           markdown table
#
# Scenarios (default: all but soak):
#   idle    Bluetooth disconnected; 120 s of what the daemons cost doing nothing
#   bt      48 kHz pink noise over Bluetooth; 120 s of CPU plus the stream pipe's fill
#   lat     end-to-end Bluetooth latency, 3 runs of tools/latency-meter.py
#   web     web UI cold start (service stopped) and warm requests, with no stream
#   webbt   the same while Bluetooth streams
#   dlna    16/44.1 and 24/96 FLAC served from this PC and played over UPnP
#   soak    SOAK_MIN minutes (default 10) of streaming: underruns, overruns, trims
# Settings: PI=user@host (alex@raspberrypi.local), WIN=seconds (120). The Bluetooth device and
# this PC's address are found automatically. Disrupts playback: it disconnects/reconnects
# Bluetooth, restarts the web UI and plays test signals.
set -u
B=$(cd "$(dirname "$0")" && pwd); OUT=$B/results; CACHE=${XDG_CACHE_HOME:-$HOME/.cache}/pi-speaker-bench
mkdir -p "$OUT" "$CACHE"
PI=${PI:-alex@raspberrypi.local}; WIN=${WIN:-120}; SOAK_MIN=${SOAK_MIN:-10}
L=${1:?usage: bench.sh LABEL [scenario...]}; shift; SC=${*:-lat bt webbt web idle dlna}
log() { echo "[$(date +%T)] $*" >&2; }
ssh_() { ssh -o ControlMaster=auto -o ControlPath="$CACHE/ssh-%r@%h" -o ControlPersist=900 "$PI" "$@"; }

PIHOST=${PI#*@}; PIIP=$(getent ahostsv4 "$PIHOST" | awk '{print $1; exit}')
MYIP=$(ip -4 route get "$PIIP" | sed -n 's/.* src \([0-9.]*\).*/\1/p')
BTADDR=$(ssh_ "hciconfig hci0 2>/dev/null | sed -n 's/.*BD Address: \([0-9A-F:]*\).*/\1/p'")
[ -n "$BTADDR" ] || BTADDR=$(ssh_ "bluetoothctl show | sed -n 's/^Controller \([0-9A-F:]*\).*/\1/p'")
SINK=bluez_output.$(echo "$BTADDR" | tr : _).1
log "Pi $PIIP, Bluetooth $BTADDR, this PC $MYIP"

ssh_ 'mkdir -p ~/.cache/pi-speaker-bench' && scp -q -o ControlPath="$CACHE/ssh-%r@%h" "$B/pisample.py" "$PI:.cache/pi-speaker-bench/"
sample() { ssh_ "sudo python3 ~/.cache/pi-speaker-bench/pisample.py ${2:-$WIN} ${1:-}"; }
[ -f "$CACHE/noise48.wav" ] || ffmpeg -loglevel error -f lavfi -i "anoisesrc=c=pink:r=48000:a=0.05" -ac 2 -t 600 -c:a pcm_s16le "$CACHE/noise48.wav"
[ -f "$CACHE/test44.flac" ] || ffmpeg -loglevel error -f lavfi -i "anoisesrc=c=pink:r=44100:a=0.05" -ac 2 -sample_fmt s16 -t 400 "$CACHE/test44.flac"
[ -f "$CACHE/test96.flac" ] || ffmpeg -loglevel error -f lavfi -i "anoisesrc=c=pink:r=96000:a=0.05" -ac 2 -sample_fmt s32 -bits_per_raw_sample 24 -t 400 "$CACHE/test96.flac"

# connect: until the Pi's Bluetooth sink exists here (fails after 30 s; never play elsewhere).
connect() {
	for _ in $(seq 30); do
		pw-cli ls Node 2>/dev/null | grep -q "$SINK" && return 0
		bluetoothctl connect "$BTADDR" >/dev/null 2>&1; sleep 1
	done
	log "Bluetooth sink $SINK did not appear"; return 1
}
play() { pw-play --target "$SINK" -P '{ node.dont-fallback = true node.dont-reconnect = true }' --volume 0.3 "$@"; }
noise_on() { connect || return 1; (while :; do play "$CACHE/noise48.wav" || sleep 1; done) & NOISE=$!; sleep "${1:-15}"; }
noise_off() { kill "$NOISE" 2>/dev/null; pkill -f "[p]w-play --target $SINK"; }
journal() { ssh_ "journalctl -u bluealsa-aplay -u bluealsa -u speaker-bt-agent --since @$1 --no-pager -o cat"; }

web_bench() {
	log "$1: web UI cold/warm"
	{
	for _ in 1 2 3 4 5; do
		ssh_ 'sudo systemctl stop speakerd.service 2>/dev/null'; sleep 3
		curl -s -o /dev/null -w "cold_index %{time_total}\n" "http://$PIIP/"
		curl -s -o /dev/null -w "cold_status %{time_total}\n" "http://$PIIP/api/status"
	done
	for _ in $(seq 20); do curl -s -o /dev/null -w "warm_status %{time_total}\n" "http://$PIIP/api/status"; done
	for _ in $(seq 10); do curl -s -o /dev/null -w "warm_index %{time_total}\n" "http://$PIIP/"; done
	V=$(curl -s "http://$PIIP/api/status" | python3 -c 'import json,sys;print(json.load(sys.stdin)["volume"])')
	for _ in $(seq 10); do curl -s -o /dev/null -X POST -H "Origin: http://$PIIP" -H 'Content-Type: application/json' \
		-d "{\"volume\":$V}" -w "warm_volume %{time_total}\n" "http://$PIIP/api/volume"; done
	} > "$OUT/$L-$1.txt"
	python3 - "$OUT/$L-$1.txt" > "$OUT/$L-$1.json" <<-'EOF'
		import json, sys, statistics
		d = {}
		for l in open(sys.argv[1]):
		    k, v = l.split()[:2]; d.setdefault(k, []).append(float(v) * 1000)
		print(json.dumps({k: {"median_ms": round(statistics.median(v)), "min_ms": round(min(v)), "n": len(v)} for k, v in d.items()}))
	EOF
	cat "$OUT/$L-$1.json" >&2
}

for s in $SC; do case $s in
idle)
	log "idle: Bluetooth disconnected, settle 30 s"
	bluetoothctl disconnect "$BTADDR" >/dev/null 2>&1; sleep 30
	sample > "$OUT/$L-idle.json"; head -c 200 "$OUT/$L-idle.json" >&2; echo >&2
	;;
bt)
	log "bt: 48 kHz stream"
	noise_on 25 || continue; t0=$(ssh_ date +%s)
	sample btfill > "$OUT/$L-bt.json"; journal "$t0" > "$OUT/$L-bt.log"; noise_off
	head -c 200 "$OUT/$L-bt.json" >&2; echo >&2
	;;
lat)
	log "lat: end-to-end Bluetooth latency, 3 runs"
	connect || continue; : > "$OUT/$L-lat.jsonl"
	for _ in 1 2 3; do python3 "$B/../latency-meter.py" --pi "$PI" --json 2>/dev/null | tail -1 >> "$OUT/$L-lat.jsonl"; done
	cut -c1-160 "$OUT/$L-lat.jsonl" >&2
	;;
web) web_bench web ;;
webbt) noise_on 15 && web_bench webbt; noise_off ;;
dlna)
	log "dlna: FLAC over UPnP"
	(cd "$CACHE" && exec python3 -m http.server 3511 --bind "$MYIP" >/dev/null 2>&1) & HS=$!; sleep 1
	bluetoothctl disconnect "$BTADDR" >/dev/null 2>&1
	for f in test44 test96; do
		ssh_ 'sudo systemctl restart mpd'; sleep 3
		c=$(python3 "$B/dlna.py" "$PIIP" play "http://$MYIP:3511/$f.flac"); sleep 20
		ssh_ 'ps -L -o cls,rtprio,comm -p $(pidof mpd)' > "$OUT/$L-dlna-$f.threads"
		sample > "$OUT/$L-dlna-$f.json"
		echo "$c $(python3 "$B/dlna.py" "$PIIP" state) $(python3 "$B/dlna.py" "$PIIP" stop)" > "$OUT/$L-dlna-$f.ctl"
		log "$f: $(cat "$OUT/$L-dlna-$f.ctl")"
	done
	kill $HS
	;;
soak)
	log "soak: $SOAK_MIN min of streaming"
	noise_on 40 || continue; t0=$(ssh_ date +%s)
	sample btfill $((SOAK_MIN * 60)) > "$OUT/$L-soak.json"; journal "$t0" > "$OUT/$L-soak.log"; noise_off
	log "underruns=$(grep -c underrun "$OUT/$L-soak.log") overruns=$(grep -c overrun "$OUT/$L-soak.log") $(head -c 150 "$OUT/$L-soak.json")"
	;;
*) log "unknown scenario $s" ;;
esac; done
connect   # leave the speaker connected
log done
