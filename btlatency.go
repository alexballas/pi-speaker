package main

import (
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
//
// Fresh mode: when a stream starts or resumes after a pause, its backlog can be up to
// 186 ms, and at the steady pace (wait 10 s, then 200 frames/s) it took 20-40 s to drain.
// So on attach, and once the pipe has stayed empty for 500 ms (the sender paused), the
// first window lasts only 2 s and, being short, keeps ~40 ms more than usual (~60 ms in
// all); the normal 10 s windows follow. And while more than 2000 frames (45 ms) are
// pending (only after a start or a stall, never in steady state), cuts are 20 frames
// (~0.45 ms). btFresh = false restores the plain loop.
//
// The loop runs in deploy/btreg.c when installed (the same logic, line for line): on the
// Zero W every clock read is a system call, and Go's runtime makes ~20 of them per tick.
const (
	btPipeBytes   = 32768 // capacity: 186 ms at 44.1 kHz S16 stereo
	btFloorFrames = 1920  // floor to keep when the rate is unknown (~40 ms)
	btTick        = 50 * time.Millisecond
	btWindow      = 200  // ticks per floor measurement (10 s)
	btStepFrames  = 10   // most frames discarded per tick (200 frames/s)
	btFresh       = true // fresh mode (also BTREG_FRESH in btreg.c)
	btFreshWindow = 40   // first window after attach or a pause (2 s)
	btFreshMargin = 1800 // ...which keeps this much more (~40 ms)
	btIdleTicks   = 10   // empty for this long (500 ms): the sender paused
	btFastPending = 2000 // above this backlog, cut...
	btFastStep    = 20   // ...this many frames per tick
	btHelper      = "/usr/local/lib/speaker/btreg"
	fSetPipeSz    = 1031
	fGetPipeSz    = 1032
	fionread      = 0x541B
)

// BlueALSA announces PCMs through the standard object manager.
const (
	ifaceObjMgr = "org.freedesktop.DBus.ObjectManager"
	sigPCMAdded = ifaceObjMgr + ".InterfacesAdded"
	sigPCMGone  = ifaceObjMgr + ".InterfacesRemoved"
)

var (
	btActive    sync.Map                 // pipe id ("pipe:[ino]") -> struct{}
	btHelperBad atomic.Bool              // the helper failed right away: use the Go loop
	btRescan    = make(chan struct{}, 1) // look for new streams now (see btKick)
)

// btKick asks watchBTLatency to look for new streams over the next few seconds.
func btKick() {
	select {
	case btRescan <- struct{}{}:
	default:
	}
}

// watchBTLatency looks for new streams whenever BlueALSA adds or removes a PCM, whenever a
// stream ends (bluealsa-aplay may be restarting: it reopens the PCM without a signal of
// its own), and every 30 s as a fallback. BlueALSA's other signals (volume, running) are
// not subscribed to: they only cost wakeups and /proc scans, and a volume drag sends many.
func watchBTLatency(conn *dbus.Conn) {
	if err := conn.AddMatchSignal(dbus.WithMatchSender("org.bluealsa"),
		dbus.WithMatchInterface(ifaceObjMgr)); err != nil {
		log.Printf("bt latency: %v", err)
	}
	sigs := make(chan *dbus.Signal, 16)
	conn.Signal(sigs)
	go func() {
		for s := range sigs {
			if s.Name != sigPCMAdded && s.Name != sigPCMGone {
				continue
			}
			if s.Name == sigPCMAdded && len(s.Body) == 2 {
				p, _ := s.Body[0].(dbus.ObjectPath)
				ifs, _ := s.Body[1].(map[string]map[string]dbus.Variant)
				if props, ok := ifs["org.bluealsa.PCM1"]; ok && btPrefer44k {
					prefer44k(conn, p, props)
				}
			}
			btKick()
		}
	}()
	tick := time.NewTicker(30 * time.Second)
	for {
		findBTPipes(conn)
		select {
		case <-tick.C:
		case <-btRescan:
			// bluealsa-aplay opens the stream's pipe shortly after the signal.
			for _, d := range []time.Duration{300, 700, 1000, 2000} {
				time.Sleep(d * time.Millisecond)
				findBTPipes(conn)
			}
		}
	}
}

func findBTPipes(conn *dbus.Conn) {
	procs, _ := filepath.Glob("/proc/[0-9]*/comm")
	for _, c := range procs {
		if b, _ := os.ReadFile(c); strings.TrimSpace(string(b)) != "bluealsa-aplay" {
			continue
		}
		fds, _ := filepath.Glob(filepath.Join(filepath.Dir(c), "fd", "*"))
		for _, f := range fds {
			if id, _ := os.Readlink(f); strings.HasPrefix(id, "pipe:") {
				if _, busy := btActive.LoadOrStore(id, struct{}{}); !busy {
					startRegulator(f, id, btSinkRate(conn))
				}
			}
		}
	}
}

// startRegulator runs the C helper for one stream if it is installed, else regulate().
// The helper logs to our stderr (the journal) and exits when the stream ends; KillMode=
// control-group stops it with the agent.
func startRegulator(path, id string, rate int) {
	if _, err := os.Stat(btHelper); err == nil && !btHelperBad.Load() {
		cmd := exec.Command(btHelper, path, id, strconv.Itoa(rate))
		cmd.Stderr = os.Stderr
		err := cmd.Start()
		if err == nil {
			go func() {
				start := time.Now()
				if err := cmd.Wait(); err != nil {
					log.Printf("bt latency: %s: %v", btHelper, err)
					if time.Since(start) < time.Second {
						btHelperBad.Store(true) // broken build: the next scan uses Go
					}
				}
				btActive.Delete(id)
				if time.Since(start) >= time.Second { // it ran: bluealsa-aplay may be restarting
					btKick()
				}
			}()
			return
		}
		log.Printf("bt latency: %s: %v", btHelper, err)
		btHelperBad.Store(true)
	}
	go regulate(path, id, rate, btFresh)
}

// btSinkRate is the sample rate of the A2DP streams being received, 0 if unknown or if
// two senders differ (the pipe cannot be matched to its PCM).
func btSinkRate(conn *dbus.Conn) int {
	rate := 0
	for _, p := range btPCMs(conn) {
		r, _ := p["Sampling"].Value().(uint32)
		if rate != 0 && int(r) != rate {
			return 0
		}
		rate = int(r)
	}
	return rate
}

// btPCMs lists BlueALSA's A2DP sink PCMs (path -> org.bluealsa.PCM1 properties).
func btPCMs(conn *dbus.Conn) map[dbus.ObjectPath]map[string]dbus.Variant {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var objs map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	if conn == nil || conn.Object("org.bluealsa", "/org/bluealsa").
		CallWithContext(ctx, ifaceObjMgr+".GetManagedObjects", 0).Store(&objs) != nil {
		return nil
	}
	pcms := map[dbus.ObjectPath]map[string]dbus.Variant{}
	for path, ifs := range objs {
		if p, ok := ifs["org.bluealsa.PCM1"]; ok && isBTSink(p) {
			pcms[path] = p
		}
	}
	return pcms
}

// isBTSink: a PCM carrying audio received over A2DP (what bluealsa-aplay plays).
func isBTSink(p map[string]dbus.Variant) bool {
	t, _ := p["Transport"].Value().(string)
	m, _ := p["Mode"].Value().(string)
	return t == "A2DP-sink" && m == "source"
}

// btFloor is the floor in frames: 40 ms at the stream's rate.
func btFloor(rate int) int {
	if rate < 8000 || rate > 192000 {
		return btFloorFrames
	}
	return rate * 40 / 1000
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
	n, err := syscall.Read(fd, buf[:min(frames, len(buf)/4)*4])
	if err != nil || n < 0 {
		return 0
	}
	return n / 4
}

// regulate holds one stream's pipe through /proc until bluealsa-aplay closes it.
// deploy/btreg.c is the same loop; keep the two in step.
func regulate(path, id string, rate int, freshMode bool) {
	defer btActive.Delete(id)
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	defer btKick() // on the way out: bluealsa-aplay may be restarting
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

	target := btFloor(rate)
	floor, pending, dropped, ticks := 1<<30, 0, 0, 0
	win, idle, fresh := 0, 0, freshMode // ticks into this window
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
		step := btStepFrames
		if freshMode && pending > btFastPending {
			step = btFastStep
		}
		if pending > 0 && q > target/2 {
			n := discard(fd, min(pending, step, q), buf)
			pending -= n
			dropped += n
			q -= n
		}
		floor = min(floor, q)
		win++
		idle++ // consecutive empty ticks
		if q > 0 {
			idle = 0
		}
		if freshMode && idle >= btIdleTicks { // paused: measure afresh on resume
			fresh, win, floor, pending = true, 0, 1<<30, 0
		}
		if fresh && win == btFreshWindow {
			if floor > target+btFreshMargin {
				pending = floor - (target + btFreshMargin)
			}
			fresh, win, floor = false, 0, 1<<30
		} else if win == btWindow {
			if floor > target {
				pending = floor - target
			}
			win, floor = 0, 1<<30
		}
		if ticks%(btWindow*6) == 0 && dropped > 0 { // once a minute
			log.Printf("bt latency: trimmed %d frames of backlog in the last minute", dropped)
			dropped = 0
		}
	}
	log.Printf("bt latency: stream %s ended", id)
}
