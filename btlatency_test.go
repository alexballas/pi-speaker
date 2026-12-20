package main

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSBC44k(t *testing.T) {
	for _, c := range []struct{ in, want []byte }{
		{[]byte{0x11, 0x15, 2, 58}, []byte{0x21, 0x15, 2, 58}}, // 48k joint stereo, bitpool 2-58
		{[]byte{0x12, 0x15, 2, 53}, []byte{0x22, 0x15, 2, 53}}, // 48k stereo
		{[]byte{0x28, 0xff, 2, 32}, []byte{0x28, 0xff, 2, 32}}, // already 44.1k, mono
		{[]byte{0xf1, 0x15, 2, 58}, []byte{0x21, 0x15, 2, 58}}, // stray rate bits cleared
	} {
		in := append([]byte(nil), c.in...)
		got, err := sbc44k(in)
		if err != nil || !bytes.Equal(got, c.want) || !bytes.Equal(in, c.in) {
			t.Errorf("sbc44k(% x) = % x, %v; want % x (input untouched)", c.in, got, err, c.want)
		}
	}
	for _, bad := range [][]byte{nil, {0x11, 0x15, 2}, {1, 2, 3, 4, 5}} {
		if _, err := sbc44k(bad); err == nil {
			t.Errorf("sbc44k(% x): want an error", bad)
		}
	}
}

func TestBTFloor(t *testing.T) {
	for rate, want := range map[int]int{48000: 1920, 44100: 1764, 0: 1920, -1: 1920, 1 << 30: 1920} {
		if got := btFloor(rate); got != want {
			t.Errorf("btFloor(%d) = %d, want %d", rate, got, want)
		}
	}
}

// The regulator tests below run in real time (~70 s, in parallel; skipped with -short).
// Each runs four regulators side by side, each on its own real pipe fed the same audio:
// the C helper (built here with the local cc) and regulate(), with and without fresh mode.
const (
	simRate  = 44100
	simDrift = 300e-6 // the sender's clock runs this much fast
)

type simStream struct {
	name     string
	c, fresh bool
	r, w     int
	log      bytes.Buffer
	cmd      *exec.Cmd
	lows     []int // lowest fill seen by the reader (after a read) per second
	under    int   // reads that found less than they needed queued
	over     int   // frames the sender could not write
}

var silence = make([]byte, 64*1024)

func (s *simStream) write(frames int) {
	n, _ := syscall.Write(s.w, silence[:frames*4])
	s.over += frames - max(n, 0)/4
}

// read takes frames off the pipe like bluealsa-aplay and records the fill left behind.
func (s *simStream) read(frames int, el time.Duration) {
	q := queuedFrames(s.r)
	if q < frames {
		s.under++
	}
	syscall.Read(s.r, silence[:frames*4])
	sec := int(el / time.Second)
	for len(s.lows) <= sec {
		s.lows = append(s.lows, 1<<30)
	}
	s.lows[sec] = min(s.lows[sec], q-frames)
}

// drain empties the pipe (bluealsa-aplay while the sender is paused).
func (s *simStream) drain() {
	for queuedFrames(s.r) > 0 {
		syscall.Read(s.r, silence)
	}
}

// startRegulators primes four pipes with backlog frames and attaches the regulators.
func startRegulators(t *testing.T, backlog int) []*simStream {
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no cc")
	}
	dir := t.TempDir()
	build := func(name string, args ...string) string {
		out := filepath.Join(dir, name)
		args = append([]string{"-O2", "-Wall", "-Wextra", "-Werror", "-o", out, "deploy/btreg.c"}, args...)
		if b, err := exec.Command(cc, args...).CombinedOutput(); err != nil {
			t.Fatalf("cc: %v\n%s", err, b)
		}
		return out
	}
	helpers := map[bool]string{true: build("btreg"), false: build("btreg-plain", "-DBTREG_FRESH=0")}
	var ss []*simStream
	for _, c := range []bool{true, false} {
		for _, fresh := range []bool{true, false} {
			s := &simStream{name: fmt.Sprintf("c=%v/fresh=%v", c, fresh), c: c, fresh: fresh}
			var p [2]int
			if err := syscall.Pipe2(p[:], syscall.O_CLOEXEC|syscall.O_NONBLOCK); err != nil {
				t.Fatal(err)
			}
			s.r, s.w = p[0], p[1]
			ss = append(ss, s)
		}
	}
	for _, s := range ss {
		s.write(backlog)
		path := fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), s.r)
		id, _ := os.Readlink(path)
		if s.c {
			s.cmd = exec.Command(helpers[s.fresh], path, id, fmt.Sprint(simRate))
			s.cmd.Stderr = &s.log
			if err := s.cmd.Start(); err != nil {
				t.Fatal(err)
			}
		} else {
			go regulate(path, id, simRate, s.fresh)
		}
	}
	return ss
}

// stopRegulators closes the pipes; the helpers must notice (they check every second) and
// exit cleanly with the usual log lines.
func stopRegulators(t *testing.T, ss []*simStream) {
	for _, s := range ss {
		syscall.Close(s.r)
		syscall.Close(s.w)
	}
	for _, s := range ss {
		if s.cmd == nil {
			continue
		}
		done := make(chan error, 1)
		go func() { done <- s.cmd.Wait() }()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("%s: %v", s.name, err)
			}
		case <-time.After(3 * time.Second):
			s.cmd.Process.Kill()
			t.Errorf("%s: helper did not exit", s.name)
		}
		l := s.log.String()
		if !strings.Contains(l, "bt latency: regulating stream pipe:[") || !strings.Contains(l, " ended\n") ||
			!strings.Contains(l, "bt latency: trimmed ") {
			t.Errorf("%s: log %q", s.name, l)
		}
	}
}

func byName(ss []*simStream) map[string]*simStream {
	m := map[string]*simStream{}
	for _, s := range ss {
		m[s.name] = s
	}
	return m
}

// TestRegulatorsAgree checks that the C helper and regulate() compute the same thing.
// The sender here is bursty but its lowest fill holds for 100 ms of every 200 (20 ms of
// audio arrives every 10 ms for 100 ms, then nothing), so both regulators measure the floor
// exactly and must land on the same frame counts, not merely close ones. Halfway through
// the sender pauses for 1 s and resumes with a fresh 113 ms backlog.
func TestRegulatorsAgree(t *testing.T) {
	if testing.Short() {
		t.Skip("real-time test")
	}
	t.Parallel()
	const (
		chunk   = simRate / 50 // 20 ms
		backlog = 5000
		pauseAt = 45 * time.Second
		resume  = pauseAt + time.Second
		end     = resume + 16*time.Second
	)
	ss := startRegulators(t, backlog)
	start, base := time.Now(), time.Duration(0)
	sent, step := 0, 0 // frames written since base; 10 ms steps since base
	for el := time.Duration(0); el < end; el = time.Since(start) {
		switch {
		case el >= pauseAt && el < resume:
			for _, s := range ss {
				s.drain()
			}
		case el >= resume && base < resume: // the sender resumes with a new backlog
			base, sent, step = resume, 0, 0
			for _, s := range ss {
				s.write(backlog)
			}
		case el >= base+time.Duration(step)*10*time.Millisecond:
			if step%20 < 10 { // 0-100 ms of each 200: a burst, read as it comes
				audio := float64(step/20*20+step%20*2+2) * 0.01 // seconds of audio due
				due := int(audio*simRate*(1+simDrift)) - sent
				for _, s := range ss {
					s.write(due)
					s.read(chunk, el)
				}
				sent += due
			}
			step++
		}
		time.Sleep(time.Millisecond)
	}
	stopRegulators(t, ss)

	m := byName(ss)
	target := btFloor(simRate)
	for _, s := range ss {
		t.Logf("%s: lows %v", s.name, s.lows)
		if s.under > 0 || s.over > 0 {
			t.Errorf("%s: %d underruns, %d frames overflowed", s.name, s.under, s.over)
		}
		// Steady state before the pause: at the target, plus at most 10 s of drift (130).
		if f := minOf(s.lows[35:45]); f < target || f > target+150 {
			t.Errorf("%s: floor %d before the pause, want %d..%d", s.name, f, target, target+150)
		}
		if f := minOf(s.lows); f < target {
			t.Errorf("%s: fill dropped to %d, below the floor %d", s.name, f, target)
		}
	}
	for _, fresh := range []bool{true, false} {
		c, g := m[fmt.Sprintf("c=true/fresh=%v", fresh)], m[fmt.Sprintf("c=false/fresh=%v", fresh)]
		if d := minOf(c.lows[35:45]) - minOf(g.lows[35:45]); d < -10 || d > 10 {
			t.Errorf("fresh=%v: C and Go steady floors differ by %d frames", fresh, d)
		}
		for i := range min(len(c.lows), len(g.lows)) {
			// A discard lands on one side of a second boundary or the other: one step.
			if d := c.lows[i] - g.lows[i]; d < -2*btFastStep || d > 2*btFastStep {
				t.Errorf("fresh=%v, second %d: C fill %d, Go fill %d", fresh, i, c.lows[i], g.lows[i])
			}
		}
	}
	for _, c := range []bool{true, false} {
		f, p := m[fmt.Sprintf("c=%v/fresh=true", c)], m[fmt.Sprintf("c=%v/fresh=false", c)]
		// From the start: fresh mode is at the target ~23 s in, plain ~31 s.
		if f.lows[25] > target+300 || p.lows[25] < f.lows[25]+700 {
			t.Errorf("c=%v: at 25 s, fresh mode %d frames, plain %d", c, f.lows[25], p.lows[25])
		}
		// After the resume: fresh mode trims within 2 s, plain waits for its next window.
		at := int(end/time.Second) - 1
		if f.lows[at] > backlog-1500 || p.lows[at] < f.lows[at]+1000 {
			t.Errorf("c=%v: 15 s after resuming, fresh mode %d frames, plain %d", c, f.lows[at], p.lows[at])
		}
	}
}

// TestRegulatorsBursty: a PipeWire-like sender (clumps every 45-60 ms, at random) and a
// reader taking 294-frame periods like bluealsa-aplay behind dmix, starting ~50 ms above
// the steady state (as much as the 32 KiB pipe allows with a clump on top). Here the
// regulators sample a sawtooth at different moments and miss its lowest points by different
// amounts, so C and Go agree only to within that sampling error; the exact comparison is
// the test above.
func TestRegulatorsBursty(t *testing.T) {
	if testing.Short() {
		t.Skip("real-time test")
	}
	t.Parallel()
	const (
		period   = 294
		backlog  = 5800
		duration = 70 * time.Second
	)
	ss := startRegulators(t, backlog)
	rnd := rand.New(rand.NewPCG(1, 2))
	start := time.Now()
	sent, read, nextClump := 0, 0, time.Duration(0)
	for el := time.Duration(0); el < duration; el = time.Since(start) {
		if el >= nextClump {
			due := int(el.Seconds()*simRate*(1+simDrift)) - sent
			for _, s := range ss {
				s.write(due)
			}
			sent += due
			nextClump += 45*time.Millisecond + time.Duration(rnd.Int64N(int64(15*time.Millisecond)))
		}
		for ; read+period <= int(el.Seconds()*simRate); read += period {
			for _, s := range ss {
				s.read(period, el)
			}
		}
		time.Sleep(time.Millisecond)
	}
	stopRegulators(t, ss)

	// Steady floor: the lowest fill over the last 25 s; reached: the first second whose
	// lowest fill is within 300 frames (7 ms) of the target.
	steady := func(s *simStream) int { return minOf(s.lows[len(s.lows)-25:]) }
	target := btFloor(simRate)
	reached := func(s *simStream) int {
		for i, l := range s.lows {
			if l <= target+300 {
				return i
			}
		}
		return len(s.lows)
	}
	m := byName(ss)
	for _, s := range ss {
		t.Logf("%s: steady floor %d frames, reached after %d s, lowest %d, underruns %d, overflow %d frames\n  lows: %v",
			s.name, steady(s), reached(s), minOf(s.lows), s.under, s.over, s.lows)
		if s.under > 0 || s.over > 0 {
			t.Errorf("%s: %d underruns, %d frames overflowed", s.name, s.under, s.over)
		}
		// The regulator holds its sampled 10 s minimum at 882; the reader sees lower points
		// (just after a period, just before a clump) that the 50 ms samples can miss.
		if f := steady(s); f < 0 || f > target+300 {
			t.Errorf("%s: steady floor %d frames, want 0..%d", s.name, f, target+300)
		}
	}
	for _, fresh := range []bool{true, false} {
		c, g := m[fmt.Sprintf("c=true/fresh=%v", fresh)], m[fmt.Sprintf("c=false/fresh=%v", fresh)]
		if d := steady(c) - steady(g); d < -250 || d > 250 {
			t.Errorf("fresh=%v: C and Go floors differ by %d frames", fresh, d)
		}
	}
	for _, c := range []bool{true, false} {
		f, p := m[fmt.Sprintf("c=%v/fresh=true", c)], m[fmt.Sprintf("c=%v/fresh=false", c)]
		if reached(f) > reached(p) {
			t.Errorf("c=%v: fresh mode reached the target after %d s, plain after %d s", c, reached(f), reached(p))
		}
		// Both overshoot by what their samples miss (it varies with their phase, up to
		// ~250 frames); fresh mode must not add to that.
		if minOf(f.lows) < minOf(p.lows)-250 {
			t.Errorf("c=%v: fresh mode dipped to %d frames, plain to %d", c, minOf(f.lows), minOf(p.lows))
		}
	}
}

func minOf(v []int) int {
	m := 1 << 30
	for _, x := range v {
		m = min(m, x)
	}
	return m
}
