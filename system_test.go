package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeProc builds a /proc and cgroup tree. procs maps pid -> comm and the fd targets it
// holds; units maps unit -> pids; subs are the playback substreams' status contents.
func fakeProc(t *testing.T, subs []string, procs map[string][]string, units map[string]string) {
	t.Helper()
	root := t.TempDir()
	oldProc, oldCg := procRoot, cgroupRoot
	procRoot, cgroupRoot = root+"/proc", root+"/cgroup"
	t.Cleanup(func() { procRoot, cgroupRoot = oldProc, oldCg })
	write := func(p, s string) {
		os.MkdirAll(filepath.Dir(p), 0755)
		if err := os.WriteFile(p, []byte(s), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for i, s := range subs {
		write(procRoot+"/asound/card0/pcm"+string(rune('0'+i))+"p/sub0/status", s)
	}
	write(procRoot+"/asound/card0/pcm0c/sub0/status", "state: RUNNING\n") // capture: ignored
	for pid, v := range procs {
		write(procRoot+"/"+pid+"/comm", v[0]+"\n")
		os.MkdirAll(procRoot+"/"+pid+"/fd", 0755)
		for i, target := range v[1:] {
			if err := os.Symlink(target, procRoot+"/"+pid+"/fd/"+string(rune('0'+i))); err != nil {
				t.Fatal(err)
			}
		}
	}
	for u, pids := range units {
		write(cgroupRoot+"/"+u+"/cgroup.procs", pids)
	}
	os.MkdirAll(procRoot+"/self", 0755) // non-numeric entries are skipped
}

const running = "state: RUNNING\nowner_pid   : 2572\n"

func TestPlayingSources(t *testing.T) {
	pcm, ctl := "/dev/snd/pcmC0D0p", "/dev/snd/controlC0"
	all := map[string][]string{
		"2572": {"bluealsa-aplay", "/dev/null", pcm},
		"1911": {"mpd", ctl},
		"1300": {"shairport-sync", "socket:[1]", pcm},
		"900":  {"aplay", pcm},
		"950":  {"myplayer", pcm},
	}
	units := map[string]string{
		"shairport-sync.service": "1300\n",
		"mpd.service":            "1911\n",
		"bluealsa-aplay.service": "2572\n",
	}
	for _, tc := range []struct {
		name  string
		subs  []string
		procs map[string][]string
		units map[string]string
		want  []string
	}{
		{"idle", []string{"closed\n", "closed\n"}, all, units, []string{}},
		{"known players, /proc order", []string{running, "closed\n"}, all, units, []string{"AirPlay", "Bluetooth"}},
		{"aplay alone", []string{running}, map[string][]string{"900": all["900"]}, map[string]string{}, []string{}},
		{"unknown player only", []string{running}, map[string][]string{"950": all["950"], "900": all["900"], "1911": all["1911"]},
			map[string]string{"mpd.service": "1911\n"}, []string{"myplayer"}},
		{"more open substreams than players", []string{running, running}, all, map[string]string{"bluealsa-aplay.service": "2572\n"},
			[]string{"AirPlay", "Bluetooth", "myplayer"}},
		{"no substream files: full scan", nil, all, units, []string{"AirPlay", "Bluetooth", "myplayer"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeProc(t, tc.subs, tc.procs, tc.units)
			got := playingSources()
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %#v, want %#v", got, tc.want)
			}
		})
	}
}

// The fast path must give the same answer as the full scan whenever the players explain it.
func TestPlayingSourcesMatchesScan(t *testing.T) {
	pcm := "/dev/snd/pcmC0D0p"
	fakeProc(t, []string{running}, map[string][]string{
		"31000": {"bluealsa-aplay", pcm}, "4000": {"mpd", pcm}, "500": {"shairport-sync", pcm},
	}, map[string]string{"shairport-sync.service": "500", "mpd.service": "4000", "bluealsa-aplay.service": "31000 32000"})
	if got, want := playingSources(), scanPlaying(); !reflect.DeepEqual(got, want) {
		t.Errorf("fast %v, scan %v", got, want)
	}
}

func TestParsePct(t *testing.T) {
	out := `Simple mixer control 'Speaker',0
  Capabilities: pvolume pswitch pswitch-joined
  Playback channels: Front Left - Front Right
  Limits: Playback 0 - 45
  Mono:
  Front Left: Playback 28 [42%] [-17.00dB] [on]
  Front Right: Playback 28 [43%] [-17.00dB] [on]
`
	if v := parsePct([]byte(out)); v != 42 {
		t.Errorf("got %d", v)
	}
	if v := parsePct([]byte("amixer: Unable to find simple control 'X',0\n")); v != -1 {
		t.Errorf("got %d", v)
	}
}

func TestParseMixers(t *testing.T) {
	out := `Simple mixer control 'Speaker',0
  Capabilities: pvolume pswitch pswitch-joined
Simple mixer control 'Mic',0
  Capabilities: cvolume cswitch
Simple mixer control 'SoftMaster',0
  Capabilities: volume volume-joined
Simple mixer control 'PCM',0
  Capabilities: volume
Simple mixer control 'Auto Gain Control',0
  Capabilities: pswitch pswitch-joined
`
	if got := parseMixers(out); !reflect.DeepEqual(got, []string{"Speaker", "PCM"}) {
		t.Errorf("got %v", got)
	}
}

func TestVolCache(t *testing.T) {
	var w *os.File
	opens := 0
	c := ctlCache{fd: -1, maxAge: time.Minute, on: true, open: func(card string) (int, error) {
		opens++
		r, wr, err := os.Pipe()
		if err != nil {
			return -1, err
		}
		w = wr
		fd, err := syscall.Dup(int(r.Fd()))
		r.Close()
		syscall.SetNonblock(fd, true)
		return fd, err
	}}
	event := func() { w.Write(make([]byte, ctlEventSize)) }
	k := "Device\x00Speaker"
	if _, ok := c.get(k); ok {
		t.Fatal("empty cache hit")
	}
	c.put(k, 40)
	if v, ok := c.get(k); !ok || v != 40 {
		t.Fatalf("got %d %v, want cached 40", v, ok)
	}
	event()
	if _, ok := c.get(k); ok {
		t.Fatal("hit after a control event")
	}
	c.put(k, 41)
	event()
	event()
	if _, ok := c.get(k); ok {
		t.Fatal("hit after two events")
	}
	if _, ok := c.get(k); ok {
		t.Fatal("hit before a new value was stored")
	}
	c.put(k, 42)
	if v, ok := c.get(k); !ok || v != 42 {
		t.Fatalf("got %d %v", v, ok)
	}
	// Another control (or card): reopen, no stale value.
	k2 := "Device\x00SoftMaster"
	if _, ok := c.get(k2); ok || opens != 2 {
		t.Fatalf("control change: hit=%v opens=%d", ok, opens)
	}
	c.put(k, 43) // a value for the old key is not stored
	if _, ok := c.get(k2); ok {
		t.Fatal("stored a value for the wrong key")
	}
	c.put(k2, 50)
	c.at = time.Now().Add(-2 * time.Minute)
	if _, ok := c.get(k2); ok {
		t.Fatal("hit after max age")
	}
	// Device gone: closed, next get reopens.
	c.put(k2, 50)
	w.Close()
	if _, ok := c.get(k2); ok || c.fd != -1 {
		t.Fatalf("hit or still open after the device went away (fd %d)", c.fd)
	}
	if _, ok := c.get(k2); ok || opens != 3 {
		t.Fatalf("no reopen: opens=%d", opens)
	}
	// Disabled (CLI): never caches, never opens.
	d := ctlCache{fd: -1, open: c.open}
	d.put(k, 1)
	if _, ok := d.get(k); ok || opens != 3 {
		t.Fatal("disabled cache was used")
	}
	syscall.Close(c.fd)
}

func TestVolCacheOpenFails(t *testing.T) {
	c := ctlCache{fd: -1, maxAge: time.Minute, on: true, open: func(string) (int, error) { return -1, syscall.ENOENT }}
	c.put("a\x00b", 10)
	if _, ok := c.get("a\x00b"); ok {
		t.Fatal("cached without a control device")
	}
}

func TestBTCache(t *testing.T) {
	fetches := 0
	adapter := true
	fetch := func() BTStatus {
		fetches++
		return BTStatus{Adapter: adapter, Devices: []BTDevice{{Path: strings.Repeat("x", fetches)}}}
	}
	c := &btCache{maxAge: time.Minute}
	c.get(fetch)
	c.get(fetch)
	if fetches != 2 {
		t.Fatalf("without signal matches every call fetches: %d", fetches)
	}
	c.on.Store(true)
	fetches = 0
	c.get(fetch)
	c.get(fetch)
	if fetches != 1 {
		t.Fatalf("cache miss on second call: %d fetches", fetches)
	}
	c.invalidate() // a signal, or setVisible/forget/apply
	if s := c.get(fetch); fetches != 2 || s.Devices[0].Path != "xx" {
		t.Fatalf("not refetched after invalidate: %d", fetches)
	}
	// A signal that arrives during the fetch leaves the result stale.
	c.invalidate()
	c.get(func() BTStatus { c.invalidate(); return fetch() })
	c.get(fetch)
	if fetches != 4 {
		t.Fatalf("signal during fetch was lost: %d fetches", fetches)
	}
	c.t = time.Now().Add(-2 * time.Minute)
	c.get(fetch)
	if fetches != 5 {
		t.Fatalf("not refetched after max age: %d", fetches)
	}
	adapter = false // bluetoothd down or busy: not cached
	c.invalidate()
	c.get(fetch)
	c.get(fetch)
	if fetches != 7 {
		t.Fatalf("error result was cached: %d fetches", fetches)
	}
}

func TestBTCacheVisibleSecs(t *testing.T) {
	// The countdown comes from /run on every call, not from the cache.
	c := &btCache{maxAge: time.Minute}
	c.on.Store(true)
	s := c.get(func() BTStatus {
		return BTStatus{Adapter: true, Discoverable: false, VisibleSecs: 99, Devices: []BTDevice{}}
	})
	if s.VisibleSecs != 0 {
		t.Fatalf("VisibleSecs %d for a hidden adapter", s.VisibleSecs)
	}
}
