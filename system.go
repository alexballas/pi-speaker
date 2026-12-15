package main

import (
	"bufio"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

func systemBus() (*dbus.Conn, error) { return dbus.SystemBus() }

// unitState returns systemd's ActiveState and UnitFileState over D-Bus (no fork per unit).
func unitState(conn *dbus.Conn, name string) (active, file string) {
	if conn == nil {
		return "unknown", ""
	}
	var p dbus.ObjectPath
	err := conn.Object("org.freedesktop.systemd1", "/org/freedesktop/systemd1").
		Call("org.freedesktop.systemd1.Manager.LoadUnit", 0, name).Store(&p)
	if err != nil {
		return "unknown", ""
	}
	o := conn.Object("org.freedesktop.systemd1", p)
	if v, err := o.GetProperty("org.freedesktop.systemd1.Unit.ActiveState"); err == nil {
		active, _ = v.Value().(string)
	}
	if v, err := o.GetProperty("org.freedesktop.systemd1.Unit.UnitFileState"); err == nil {
		file, _ = v.Value().(string)
	}
	return
}

type BootTimes struct {
	KernelMs    int64 `json:"kernelMs"`
	UserspaceMs int64 `json:"userspaceMs"`
}

func bootTimes(conn *dbus.Conn) (b BootTimes) {
	if conn == nil {
		return
	}
	o := conn.Object("org.freedesktop.systemd1", "/org/freedesktop/systemd1")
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
	return
}

type Card struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Mixers []string `json:"mixers"`
}

var cardLineRe = regexp.MustCompile(`^\s*\d+\s+\[(\S+)\s*\]:\s*(.*)$`)

var mixerCache struct {
	sync.Mutex
	m map[string][]string
	t time.Time
}

func soundCards() []Card {
	f, err := os.Open("/proc/asound/cards")
	if err != nil {
		return nil
	}
	defer f.Close()
	mixerCache.Lock()
	defer mixerCache.Unlock()
	if time.Since(mixerCache.t) > 30*time.Second {
		mixerCache.m, mixerCache.t = map[string][]string{}, time.Now()
	}
	var cards []Card
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		m := cardLineRe.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		name := m[2]
		if _, after, ok := strings.Cut(name, " - "); ok {
			name = after
		}
		mixers, ok := mixerCache.m[m[1]]
		if !ok {
			mixers = hwMixers(m[1])
			mixerCache.m[m[1]] = mixers
		}
		cards = append(cards, Card{ID: m[1], Name: name, Mixers: mixers})
	}
	return cards
}

var mixerNameRe = regexp.MustCompile(`^Simple mixer control '([^']+)',0`)

// hwMixers lists the card's playback volume controls (our own softvol excluded).
func hwMixers(card string) []string {
	out, err := exec.Command("amixer", "-c", card, "scontents").Output()
	if err != nil {
		return []string{}
	}
	mixers := []string{}
	cur := ""
	for _, l := range strings.Split(string(out), "\n") {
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

// getVolume returns -1 when there is no usable control (no card, or softvol not created yet).
func getVolume(c Config) int {
	if c.Output == "" {
		return -1
	}
	out, err := exec.Command("amixer", "-M", "-c", c.Output, "sget", volumeControl(c)).Output()
	if err != nil {
		return -1
	}
	m := pctRe.FindSubmatch(out)
	if m == nil {
		return -1
	}
	v, _ := strconv.Atoi(string(m[1]))
	return v
}

func setVolume(c Config, v int) error {
	v = max(0, min(100, v))
	err := exec.Command("amixer", "-q", "-M", "-c", c.Output, "sset", volumeControl(c), strconv.Itoa(v)+"%").Run()
	if err == nil {
		go exec.Command("alsactl", "store").Run()
	}
	return err
}

// playingSources finds which processes hold a playback PCM open; with dmix every client
// opens the hw device, so this tells us exactly which receivers are producing sound.
func playingSources() []string {
	labels := map[string]string{
		"shairport-sync": "AirPlay",
		"mpd":            "UPnP",
		"bluealsa-aplay": "Bluetooth",
	}
	var found []string
	seen := map[string]bool{}
	ents, _ := os.ReadDir("/proc")
	for _, e := range ents {
		pid := e.Name()
		if pid[0] < '0' || pid[0] > '9' {
			continue
		}
		fds, err := os.ReadDir("/proc/" + pid + "/fd")
		if err != nil {
			continue
		}
		for _, fd := range fds {
			t, err := os.Readlink("/proc/" + pid + "/fd/" + fd.Name())
			if err != nil || !strings.HasPrefix(t, "/dev/snd/pcmC") || !strings.HasSuffix(t, "p") {
				continue
			}
			comm, _ := os.ReadFile("/proc/" + pid + "/comm")
			name := strings.TrimSpace(string(comm))
			if l, ok := labels[name]; ok {
				name = l
			}
			if !seen[name] && name != "aplay" {
				seen[name] = true
				found = append(found, name)
			}
			break
		}
	}
	return found
}

func readTrim(path string) string {
	b, _ := os.ReadFile(path)
	return strings.TrimSpace(string(b))
}
