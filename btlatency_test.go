package main

import (
	"bytes"
	"fmt"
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
	for rate, want := range map[int]int{48000: 960, 44100: 882, 0: 960, -1: 960, 1 << 30: 960} {
		if got := btFloor(rate); got != want {
			t.Errorf("btFloor(%d) = %d, want %d", rate, got, want)
		}
	}
}

// TestRegulators runs the C helper and regulate() side by side, each on its own real pipe,
// with and without fresh mode, against the same synthetic sender: 44.1 kHz S16 stereo in
// clumps of 45-60 ms from a clock 300 ppm fast, starting with a 110 ms backlog, read in
// 294-frame periods like bluealsa-aplay behind dmix. Real time: ~80 s (skipped with -short).
func TestRegulators(t *testing.T) {
	if testing.Short() {
		t.Skip("real-time test")
	}
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no cc")
	}
	dir := t.TempDir()
	build := func(name string, args ...string) string {
		out := filepath.Join(dir, name)
		cmd := exec.Command(cc, append([]string{"-O2", "-Wall", "-Wextra", "-Werror", "-o", out, "deploy/btreg.c"}, args...)...)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("cc: %v\n%s", err, b)
		}
		return out
	}
	helpers := map[bool]string{true: build("btreg"), false: build("btreg-plain", "-DBTREG_FRESH=0")}

	const (
		rate     = 44100
		period   = 294
		backlog  = rate * 110 / 1000
		drift    = 300e-6
		duration = 80 * time.Second
	)
	type stream struct {
		name     string
		c, fresh bool
		r, w     int
		log      bytes.Buffer
		cmd      *exec.Cmd
		lows     []int // lowest fill (after a period was read) per second
		under    int   // periods that found less than a period queued
		over     int   // frames the sender could not write
	}
	var ss []*stream
	for _, c := range []bool{true, false} {
		for _, fresh := range []bool{true, false} {
			s := &stream{name: fmt.Sprintf("c=%v/fresh=%v", c, fresh), c: c, fresh: fresh}
			var p [2]int
			if err := syscall.Pipe2(p[:], syscall.O_CLOEXEC|syscall.O_NONBLOCK); err != nil {
				t.Fatal(err)
			}
			s.r, s.w = p[0], p[1]
			ss = append(ss, s)
		}
	}
	silence := make([]byte, 64*1024)
	write := func(s *stream, frames int) {
		n, _ := syscall.Write(s.w, silence[:frames*4])
		s.over += frames - max(n, 0)/4
	}
	for _, s := range ss {
		write(s, backlog)
		path := fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), s.r)
		id, _ := os.Readlink(path)
		if s.c {
			s.cmd = exec.Command(helpers[s.fresh], path, id, fmt.Sprint(rate))
			s.cmd.Stderr = &s.log
			if err := s.cmd.Start(); err != nil {
				t.Fatal(err)
			}
		} else {
			go regulate(path, id, rate, s.fresh)
		}
	}

	// The sender and bluealsa-aplay, the same for every stream.
	start := time.Now()
	sent, read, nextClump, gap := 0, 0, time.Duration(0), 0
	buf := make([]byte, period*4)
	for el := time.Duration(0); el < duration; el = time.Since(start) {
		if el >= nextClump {
			due := int(el.Seconds()*rate*(1+drift)) - sent
			for _, s := range ss {
				write(s, due)
			}
			sent += due
			gap = (gap*5 + 3) % 16 // 45..60 ms, a fixed pseudo-random sequence
			nextClump += time.Duration(45+gap) * time.Millisecond
		}
		for ; read+period <= int(el.Seconds()*rate); read += period {
			sec := int(el / time.Second)
			for _, s := range ss {
				q := queuedFrames(s.r)
				if q < period {
					s.under++
				}
				syscall.Read(s.r, buf)
				for len(s.lows) <= sec {
					s.lows = append(s.lows, 1<<30)
				}
				s.lows[sec] = min(s.lows[sec], q-period)
			}
		}
		time.Sleep(time.Millisecond)
	}
	for _, s := range ss {
		syscall.Close(s.r)
		syscall.Close(s.w)
	}

	// Steady floor: the lowest fill over the last 25 s; converged: from the first second
	// after which the lowest fill stays within 300 frames (7 ms) of that.
	steady := func(s *stream) int { return minOf(s.lows[len(s.lows)-25:]) }
	converged := func(s *stream) int {
		f := steady(s)
		for i := len(s.lows) - 1; i >= 0; i-- {
			if s.lows[i] > f+300 {
				return i + 1
			}
		}
		return 0
	}
	res := map[string]*stream{}
	for _, s := range ss {
		res[s.name] = s
		t.Logf("%s: steady floor %d frames, converged after %d s, lowest %d, underruns %d, overflow %d frames\n  lows: %v",
			s.name, steady(s), converged(s), minOf(s.lows), s.under, s.over, s.lows)
		if s.under > 0 || s.over > 0 {
			t.Errorf("%s: %d underruns, %d frames overflowed", s.name, s.under, s.over)
		}
		// The regulator holds its 10 s minimum at 882; the reader sees a lower point
		// (just after a period, just before a clump), up to a period and a clump's spread.
		if f := steady(s); f < 0 || f > btFloor(rate)+300 {
			t.Errorf("%s: steady floor %d frames, want 0..%d", s.name, f, btFloor(rate)+300)
		}
	}
	for _, fresh := range []bool{true, false} {
		c, g := res[fmt.Sprintf("c=true/fresh=%v", fresh)], res[fmt.Sprintf("c=false/fresh=%v", fresh)]
		if d := steady(c) - steady(g); d < -100 || d > 100 {
			t.Errorf("fresh=%v: C and Go floors differ by %d frames", fresh, d)
		}
	}
	for _, c := range []bool{true, false} {
		f, p := res[fmt.Sprintf("c=%v/fresh=true", c)], res[fmt.Sprintf("c=%v/fresh=false", c)]
		if converged(f) >= converged(p) {
			t.Errorf("c=%v: fresh mode converged after %d s, plain after %d s", c, converged(f), converged(p))
		}
		if minOf(f.lows) < steady(p)-150 {
			t.Errorf("c=%v: fresh mode dipped to %d frames, below the steady floor %d", c, minOf(f.lows), steady(p))
		}
	}

	// The helpers notice the pipe is gone (checked every second) and exit.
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
		if l := s.log.String(); !strings.Contains(l, "bt latency: regulating stream pipe:[") ||
			!strings.Contains(l, " ended\n") {
			t.Errorf("%s: log %q", s.name, l)
		}
		t.Logf("%s log:\n%s", s.name, s.log.String())
	}
}

func minOf(v []int) int {
	m := 1 << 30
	for _, x := range v {
		m = min(m, x)
	}
	return m
}
