package main

import (
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/godbus/dbus/v5"
)

// Bluetooth latency, for any sender.
//
// BlueALSA hands each A2DP stream to bluealsa-aplay through a pipe (64 KiB, ~370 ms).
// Senders deliver audio in bursts (a PipeWire laptop: ~52 ms), and whatever backlog forms
// at the start of a stream never drains, because both ends then run at the same rate.
// Latency is that backlog; with a small pipe the backlog plus a burst overflows it, and
// BlueALSA drops a whole chunk (audible crackle).
//
// So each stream gets a regulator: the pipe's capacity is set to 186 ms (room for any
// burst), and its *floor* (the lowest fill over 10 s) is held near 20 ms by discarding the
// excess at most 10 frames at a time (~0.2 ms each, inaudible). That also absorbs a sender
// whose clock runs slightly fast. Measured drift on the Zero W: ~80 ppm.
// Packets arrive in clumps (gaps up to ~60 ms); a 10 ms floor left too little margin and
// gave ~1 underrun a minute, so 20 ms, judged over 10 s so that the occasional longer
// radio stall still finds the margin there.
const (
	btPipeBytes   = 32768 // capacity: 186 ms at 44.1 kHz S16 stereo
	btFloorFrames = 960   // floor to keep (~20 ms)
	btTick        = 50 * time.Millisecond
	btWindow      = 200 // ticks per floor measurement (10 s)
	btStepFrames  = 10  // most frames discarded per tick (200 frames/s)
	fSetPipeSz    = 1031
	fGetPipeSz    = 1032
	fionread      = 0x541B
)

var btActive sync.Map // pipe id ("pipe:[ino]") -> struct{}

// watchBTLatency looks for new streams whenever BlueALSA signals a change (stream opened,
// started or stopped), and every 30 s as a fallback.
func watchBTLatency(conn *dbus.Conn) {
	if err := conn.AddMatchSignal(dbus.WithMatchSender("org.bluealsa")); err != nil {
		log.Printf("bt latency: %v", err)
	}
	sigs := make(chan *dbus.Signal, 16)
	conn.Signal(sigs)
	kick := make(chan struct{}, 1)
	go func() {
		for range sigs {
			select {
			case kick <- struct{}{}:
			default:
			}
		}
	}()
	tick := time.NewTicker(30 * time.Second)
	for {
		findBTPipes()
		select {
		case <-tick.C:
		case <-kick:
			// bluealsa-aplay opens the stream's pipe shortly after the signal.
			for _, d := range []time.Duration{300, 700, 1000, 2000} {
				time.Sleep(d * time.Millisecond)
				findBTPipes()
			}
		}
	}
}

func findBTPipes() {
	procs, _ := filepath.Glob("/proc/[0-9]*/comm")
	for _, c := range procs {
		if b, _ := os.ReadFile(c); strings.TrimSpace(string(b)) != "bluealsa-aplay" {
			continue
		}
		fds, _ := filepath.Glob(filepath.Join(filepath.Dir(c), "fd", "*"))
		for _, f := range fds {
			if id, _ := os.Readlink(f); strings.HasPrefix(id, "pipe:") {
				if _, busy := btActive.LoadOrStore(id, struct{}{}); !busy {
					go regulate(f, id)
				}
			}
		}
	}
}

func fcntl(fd int, cmd, arg uintptr) (uintptr, syscall.Errno) {
	r, _, e := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), cmd, arg)
	return r, e
}

func queuedFrames(fd int) int {
	var n int32
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), fionread, uintptr(unsafe.Pointer(&n))); e != 0 {
		return -1
	}
	return int(n) / 4
}

// discard reads whole S16 stereo frames off the head of the pipe: audio bluealsa-aplay
// would have played next. Every writer and reader moves whole frames, so this keeps the
// stream frame-aligned.
func discard(fd int, frames int, buf []byte) int {
	n, err := syscall.Read(fd, buf[:frames*4])
	if err != nil || n < 0 {
		return 0
	}
	return n / 4
}

// regulate holds one stream's pipe through /proc until bluealsa-aplay closes it.
func regulate(path, id string) {
	defer btActive.Delete(id)
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	defer syscall.Close(fd)
	buf := make([]byte, 64*1024)
	if size, e := fcntl(fd, fGetPipeSz, 0); e == 0 && size != btPipeBytes {
		// A pipe cannot shrink below what it holds: cut an oversized backlog first.
		if q := queuedFrames(fd); q*4 > btPipeBytes {
			discard(fd, q-btPipeBytes/8, buf)
		}
		if _, e := fcntl(fd, fSetPipeSz, btPipeBytes); e != 0 {
			log.Printf("bt latency: %s: set size: %v", id, e)
		}
	}
	log.Printf("bt latency: regulating stream %s", id)

	floor, pending, dropped, ticks := 1<<30, 0, 0, 0
	t := time.NewTicker(btTick)
	defer t.Stop()
	for range t.C {
		ticks++
		if ticks%20 == 0 { // still bluealsa-aplay's pipe?
			if cur, _ := os.Readlink(path); cur != id {
				break
			}
		}
		q := queuedFrames(fd)
		if q < 0 {
			break
		}
		if pending > 0 && q > btFloorFrames/2 {
			n := discard(fd, min(pending, btStepFrames, q), buf)
			pending -= n
			dropped += n
			q -= n
		}
		floor = min(floor, q)
		if ticks%btWindow == 0 {
			if floor > btFloorFrames {
				pending = floor - btFloorFrames
			}
			floor = 1 << 30
		}
		if ticks%(btWindow*6) == 0 && dropped > 0 { // once a minute
			log.Printf("bt latency: trimmed %d frames of backlog in the last minute", dropped)
			dropped = 0
		}
	}
	log.Printf("bt latency: stream %s ended", id)
}
