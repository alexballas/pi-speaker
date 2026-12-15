package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

func systemBus() (*dbus.Conn, error) { return dbus.SystemBus() }

// systemdManager is the object all unit calls go through.
func systemdManager(conn *dbus.Conn) dbus.BusObject {
	return conn.Object("org.freedesktop.systemd1", "/org/freedesktop/systemd1")
}

// unitActiveStates returns systemd's ActiveState for each unit in one D-Bus round trip
// ("unknown" when the bus or the unit is unavailable). ListUnitsByNames loads units that
// are not loaded, like LoadUnit, so a stopped unit reads "inactive".
func unitActiveStates(conn *dbus.Conn, names []string) []string {
	states := make([]string, len(names))
	for i := range states {
		states[i] = "unknown"
	}
	if conn == nil {
		return states
	}
	var units []struct {
		Name, Description, LoadState, ActiveState, SubState, Following string
		Path                                                           dbus.ObjectPath
		JobID                                                          uint32
		JobType                                                        string
		JobPath                                                        dbus.ObjectPath
	}
	if err := systemdManager(conn).Call("org.freedesktop.systemd1.Manager.ListUnitsByNames", 0, names).Store(&units); err != nil {
		return states
	}
	for i, n := range names {
		for _, u := range units {
			if u.Name == n {
				states[i] = u.ActiveState
			}
		}
	}
	return states
}

// unitFileState is "enabled", "static", "disabled", ...; "" if the unit is unknown.
func unitFileState(conn *dbus.Conn, name string) string {
	var s string
	if conn == nil || systemdManager(conn).Call("org.freedesktop.systemd1.Manager.GetUnitFileState", 0, name).Store(&s) != nil {
		return ""
	}
	return s
}

type BootTimes struct {
	KernelMs    int64 `json:"kernelMs"`
	UserspaceMs int64 `json:"userspaceMs"`
}

// Boot timestamps never change once boot has finished, so they are read only once.
var bootCache struct {
	sync.Mutex
	b  BootTimes
	ok bool
}

func bootTimes(conn *dbus.Conn) (b BootTimes) {
	if conn == nil {
		return
	}
	bootCache.Lock()
	defer bootCache.Unlock()
	if bootCache.ok {
		return bootCache.b
	}
	o := systemdManager(conn)
	get := func(p string) int64 {
		v, err := o.GetProperty("org.freedesktop.systemd1.Manager." + p)
		if err != nil {
			return 0
		}
		u, _ := v.Value().(uint64)
		return int64(u)
	}
	us, fin := get("UserspaceTimestampMonotonic"), get("FinishTimestampMonotonic")
	b.KernelMs = us / 1000
	if fin > us {
		b.UserspaceMs = (fin - us) / 1000
	}
	bootCache.b, bootCache.ok = b, fin > 0 // 0 = still booting
	return
}

type Card struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Mixers []string `json:"mixers"`
}

var cardLineRe = regexp.MustCompile(`^\s*\d+\s+\[(\S+)\s*\]:\s*(.*)$`)

// Mixer lists only change when a card comes or goes, so they are cached for as long as
// /proc/asound/cards reads the same.
var mixerCache struct {
	sync.Mutex
	m   map[string][]string
	key string
}

func soundCards() []Card {
	b, err := os.ReadFile("/proc/asound/cards")
	if err != nil {
		return nil
	}
	mixerCache.Lock()
	defer mixerCache.Unlock()
	if string(b) != mixerCache.key {
		mixerCache.m, mixerCache.key = map[string][]string{}, string(b)
	}
	var cards []Card
	for _, l := range strings.Split(string(b), "\n") {
		m := cardLineRe.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		name := m[2]
		if _, after, ok := strings.Cut(name, " - "); ok {
			name = after
		}
		mixers, ok := mixerCache.m[m[1]]
		if !ok {
			if mixers, ok = hwMixers(m[1]); ok {
				mixerCache.m[m[1]] = mixers
			}
		}
		cards = append(cards, Card{ID: m[1], Name: name, Mixers: mixers})
	}
	return cards
}

var mixerNameRe = regexp.MustCompile(`^Simple mixer control '([^']+)',0`)

// hwMixers lists the card's playback volume controls (our own softvol excluded).
// ok is false if amixer failed, so the empty answer is not cached.
func hwMixers(card string) (mixers []string, ok bool) {
	out, err := exec.Command("amixer", "-c", card, "scontents").Output()
	if err != nil {
		return []string{}, false
	}
	return parseMixers(string(out)), true
}

func parseMixers(out string) []string {
	mixers := []string{}
	cur := ""
	for _, l := range strings.Split(out, "\n") {
		if m := mixerNameRe.FindStringSubmatch(l); m != nil {
			cur = m[1]
			continue
		}
		t := strings.TrimSpace(l)
		if cur != "" && strings.HasPrefix(t, "Capabilities:") {
			caps := " " + t + " "
			if (strings.Contains(caps, " pvolume ") || strings.Contains(caps, " volume ")) && cur != softvolName {
				mixers = append(mixers, cur)
			}
			cur = ""
		}
	}
	return mixers
}

func volumeControl(c Config) string {
	if c.Mixer != "" {
		return c.Mixer
	}
	return softvolName
}

var pctRe = regexp.MustCompile(`\[(\d+)%\]`)

// parsePct reads the first channel's -M mapped percentage from amixer's control listing.
func parsePct(out []byte) int {
	m := pctRe.FindSubmatch(out)
	if m == nil {
		return -1
	}
	v, _ := strconv.Atoi(string(m[1]))
	return v
}

// getVolume returns -1 when there is no usable control (no card, or softvol not created yet).
// In serve, the value is reused until the card reports a control change (see volctl.go).
func getVolume(c Config) int {
	if c.Output == "" {
		return -1
	}
	key := c.Output + "\x00" + volumeControl(c)
	if v, ok := volCache.get(key); ok {
		return v
	}
	out, err := exec.Command("amixer", "-M", "-c", c.Output, "sget", volumeControl(c)).Output()
	if err != nil {
		return -1
	}
	v := parsePct(out)
	volCache.put(key, v)
	return v
}

// setVolume returns the new value as amixer reports it (the -M mapped percentage), so no
// second amixer run is needed to read it back.
func setVolume(c Config, v int) (int, error) {
	v = max(0, min(100, v))
	out, err := exec.Command("amixer", "-M", "-c", c.Output, "sset", volumeControl(c), strconv.Itoa(v)+"%").Output()
	if err != nil {
		return -1, err
	}
	storeSoon()
	if got := parsePct(out); got >= 0 {
		return got, nil
	}
	return getVolume(c), nil
}

// storeSoon persists the mixer state once the user stops moving the slider, instead of
// rewriting /var/lib/alsa/asound.state on the SD card for every change. alsa-restore.service
// also stores it at shutdown.
var alsaStore struct {
	sync.Mutex
	t *time.Timer
}

const alsaStoreDelay = 5 * time.Second

func storeSoon() {
	alsaStore.Lock()
	defer alsaStore.Unlock()
	if alsaStore.t == nil {
		alsaStore.t = time.AfterFunc(alsaStoreDelay, func() { exec.Command("alsactl", "store").Run() })
	} else {
		alsaStore.t.Reset(alsaStoreDelay)
	}
}

// Paths, as variables so tests can use a fake tree.
var (
	procRoot   = "/proc"
	cgroupRoot = "/sys/fs/cgroup/system.slice"
)

// The receivers' players, each in its own systemd cgroup.
var playerUnits = []struct{ unit, label string }{
	{"shairport-sync.service", "AirPlay"},
	{"mpd.service", "UPnP"},
	{"bluealsa-aplay.service", "Bluetooth"},
}

// playingSources finds which processes hold a playback PCM open; with dmix every client
// opens the hw device, so this tells us exactly which receivers are producing sound.
// Cheap paths first: nothing can be playing when every playback substream is closed
// (dmix closes the hw substream with its last client), and otherwise only the players'
// own fds are looked at. Every fd of every process is read only if neither explains the
// open substreams (an unknown player).
func playingSources() []string {
	subs, _ := filepath.Glob(procRoot + "/asound/card*/pcm*p/sub*/status")
	open := 0
	for _, f := range subs {
		if readTrim(f) != "closed" {
			open++
		}
	}
	if len(subs) == 0 {
		return scanPlaying() // no substream status files to go by (no card)
	}
	if open == 0 {
		return []string{}
	}
	type hit struct{ pid, label string }
	var hits []hit
	for _, u := range playerUnits {
		b, err := os.ReadFile(cgroupRoot + "/" + u.unit + "/cgroup.procs")
		if err != nil {
			continue // unit not running
		}
		pids := strings.Fields(string(b))
		sort.Strings(pids) // same order as a /proc scan
		for _, pid := range pids {
			if holdsPlayback(pid) {
				hits = append(hits, hit{pid, u.label})
				break
			}
		}
	}
	if len(hits) == 0 || open > len(hits) {
		return scanPlaying()
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].pid < hits[j].pid })
	found := []string{}
	for _, h := range hits {
		found = append(found, h.label)
	}
	return found
}

// holdsPlayback reports whether the process has a playback PCM device open.
func holdsPlayback(pid string) bool {
	fds, err := os.ReadDir(procRoot + "/" + pid + "/fd")
	if err != nil {
		return false
	}
	for _, fd := range fds {
		t, err := os.Readlink(procRoot + "/" + pid + "/fd/" + fd.Name())
		if err == nil && strings.HasPrefix(t, "/dev/snd/pcmC") && strings.HasSuffix(t, "p") {
			return true
		}
	}
	return false
}

// scanPlaying checks every process, labelled by command name ("aplay" is speakerd's own
// softvol initialisation and is left out).
func scanPlaying() []string {
	labels := map[string]string{}
	for _, u := range playerUnits {
		labels[strings.TrimSuffix(u.unit, ".service")] = u.label
	}
	found := []string{}
	seen := map[string]bool{}
	ents, _ := os.ReadDir(procRoot)
	for _, e := range ents {
		pid := e.Name()
		if pid[0] < '0' || pid[0] > '9' || !holdsPlayback(pid) {
			continue
		}
		name := readTrim(procRoot + "/" + pid + "/comm")
		if l, ok := labels[name]; ok {
			name = l
		}
		if !seen[name] && name != "aplay" {
			seen[name] = true
			found = append(found, name)
		}
	}
	return found
}

func readTrim(path string) string {
	b, _ := os.ReadFile(path)
	return strings.TrimSpace(string(b))
}
