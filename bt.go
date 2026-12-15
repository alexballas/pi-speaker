package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"
)

const agentPath = dbus.ObjectPath("/speakerd/agent")

// agent implements org.bluez.Agent1 for a display-less, keyboard-less speaker:
// accept "Just Works" pairing and trust the device so A2DP connects without prompts.
type agent struct{ conn *dbus.Conn }

func (a *agent) trust(dev dbus.ObjectPath) {
	go func() {
		err := a.conn.Object("org.bluez", dev).Call("org.freedesktop.DBus.Properties.Set", 0,
			"org.bluez.Device1", "Trusted", dbus.MakeVariant(true)).Err
		if err != nil {
			log.Printf("trust %s: %v", dev, err)
		}
	}()
}

func (a *agent) Release() *dbus.Error { return nil }
func (a *agent) RequestPinCode(d dbus.ObjectPath) (string, *dbus.Error) {
	a.trust(d)
	return "0000", nil
}
func (a *agent) DisplayPinCode(d dbus.ObjectPath, pin string) *dbus.Error { return nil }
func (a *agent) RequestPasskey(d dbus.ObjectPath) (uint32, *dbus.Error) {
	a.trust(d)
	return 0, nil
}
func (a *agent) DisplayPasskey(d dbus.ObjectPath, k uint32, entered uint16) *dbus.Error { return nil }
func (a *agent) RequestConfirmation(d dbus.ObjectPath, k uint32) *dbus.Error {
	log.Printf("pairing %s", d)
	a.trust(d)
	return nil
}
func (a *agent) RequestAuthorization(d dbus.ObjectPath) *dbus.Error {
	a.trust(d)
	return nil
}
func (a *agent) AuthorizeService(d dbus.ObjectPath, uuid string) *dbus.Error {
	a.trust(d)
	return nil
}
func (a *agent) Cancel() *dbus.Error { return nil }

func runAgent() error {
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return err
	}
	setBTRfkill(true)
	a := &agent{conn: conn}
	if err := conn.Export(a, agentPath, "org.bluez.Agent1"); err != nil {
		return err
	}
	// On the Zero W the controller sits on a UART and appears a few seconds after bluetoothd.
	for findAdapter(conn) == "" {
		time.Sleep(time.Second)
	}
	mgr := conn.Object("org.bluez", "/org/bluez")
	if err := mgr.Call("org.bluez.AgentManager1.RegisterAgent", 0, agentPath, "NoInputNoOutput").Err; err != nil {
		return err
	}
	if err := mgr.Call("org.bluez.AgentManager1.RequestDefaultAgent", 0, agentPath).Err; err != nil {
		return err
	}
	c, err := loadConfig()
	if err != nil {
		log.Printf("config: %v (using defaults)", err)
	}
	if err := configureAdapter(conn, c); err != nil {
		log.Printf("adapter: %v", err)
	}
	// Never come up visible: pairing needs the web UI to open a window.
	if err := setVisible(conn, false); err != nil {
		log.Printf("adapter: %v", err)
	}
	log.Print("agent ready, not visible")
	go watchBTLatency(conn)
	go watchBTVolume()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
	return nil
}

type btManaged = map[dbus.ObjectPath]map[string]map[string]dbus.Variant

// btObjects never triggers D-Bus activation of bluetoothd (that blocks for 25 s when
// the controller is disabled) and gives up quickly if bluetoothd is busy.
func btObjects(conn *dbus.Conn) (btManaged, error) {
	var up bool
	if err := conn.BusObject().Call("org.freedesktop.DBus.NameHasOwner", 0, "org.bluez").Store(&up); err != nil || !up {
		return nil, errors.New("bluetoothd not running")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var objs btManaged
	err := conn.Object("org.bluez", "/").
		CallWithContext(ctx, "org.freedesktop.DBus.ObjectManager.GetManagedObjects", 0).Store(&objs)
	return objs, err
}

func findAdapter(conn *dbus.Conn) dbus.ObjectPath {
	objs, err := btObjects(conn)
	if err != nil {
		return ""
	}
	for p, ifs := range objs {
		if _, ok := ifs["org.bluez.Adapter1"]; ok {
			return p
		}
	}
	return ""
}

// setBTRfkill (un)blocks the radio. systemd-rfkill saves the state at shutdown and
// restores it at boot, so this persists.
func setBTRfkill(on bool) {
	v := []byte("1")
	if on {
		v = []byte("0")
	}
	dirs, _ := filepath.Glob("/sys/class/rfkill/rfkill*")
	for _, d := range dirs {
		if readTrim(d+"/type") == "bluetooth" && readTrim(d+"/soft") != string(v) {
			if err := os.WriteFile(d+"/soft", v, 0644); err != nil {
				log.Printf("rfkill %s: %v", d, err)
			}
		}
	}
}

// Visibility is a temporary window, not a setting: BlueZ itself switches discoverable and
// pairable off when its timeouts expire, so it works even after the web UI has exited.
const (
	pairingWindow   = 3 * time.Minute
	visibleUntilRun = "/run/speaker-bt-visible-until"
)

func adapterSetter(conn *dbus.Conn) (func(string, any), func() error, error) {
	p := findAdapter(conn)
	if p == "" {
		return nil, nil, errors.New("no Bluetooth adapter")
	}
	o := conn.Object("org.bluez", p)
	var errs []error
	set := func(k string, v any) {
		errs = append(errs, o.Call("org.freedesktop.DBus.Properties.Set", 0, "org.bluez.Adapter1", k, dbus.MakeVariant(v)).Err)
	}
	return set, func() error { return errors.Join(errs...) }, nil
}

// configureAdapter applies the name and timeouts; it leaves an open pairing window alone.
func configureAdapter(conn *dbus.Conn, c Config) error {
	set, done, err := adapterSetter(conn)
	if err != nil {
		return err
	}
	set("Powered", true)
	set("Alias", c.Name)
	set("DiscoverableTimeout", uint32(pairingWindow.Seconds()))
	set("PairableTimeout", uint32(pairingWindow.Seconds()))
	return done()
}

// setVisible opens (or closes) the pairing window. Re-opening restarts the timer.
func setVisible(conn *dbus.Conn, on bool) error {
	set, done, err := adapterSetter(conn)
	if err != nil {
		return err
	}
	if on {
		set("DiscoverableTimeout", uint32(pairingWindow.Seconds()))
		set("PairableTimeout", uint32(pairingWindow.Seconds()))
		set("Pairable", true)
		set("Discoverable", true)
		os.WriteFile(visibleUntilRun, []byte(strconv.FormatInt(time.Now().Add(pairingWindow).Unix(), 10)), 0644)
	} else {
		set("Discoverable", false)
		set("Pairable", false)
		os.Remove(visibleUntilRun)
	}
	return done()
}

// visibleSecs is the time left in the pairing window, 0 if closed.
func visibleSecs(discoverable bool) int64 {
	if !discoverable {
		return 0
	}
	until, err := strconv.ParseInt(readTrim(visibleUntilRun), 10, 64)
	if err != nil {
		return 0
	}
	return max(0, until-time.Now().Unix())
}

type BTDevice struct {
	Path      string `json:"path"`
	Address   string `json:"address"`
	Name      string `json:"name"`
	Connected bool   `json:"connected"`
}

type BTStatus struct {
	Adapter      bool       `json:"adapter"`
	Discoverable bool       `json:"discoverable"`
	VisibleSecs  int64      `json:"visibleSecs"`
	Devices      []BTDevice `json:"devices"`
}

func btStatus(conn *dbus.Conn) BTStatus {
	s := BTStatus{Devices: []BTDevice{}}
	if conn == nil {
		return s
	}
	objs, err := btObjects(conn)
	if err != nil {
		return s
	}
	str := func(m map[string]dbus.Variant, k string) string { v, _ := m[k].Value().(string); return v }
	boolean := func(m map[string]dbus.Variant, k string) bool { v, _ := m[k].Value().(bool); return v }
	for p, ifs := range objs {
		if a, ok := ifs["org.bluez.Adapter1"]; ok {
			s.Adapter = true
			s.Discoverable = boolean(a, "Discoverable")
			s.VisibleSecs = visibleSecs(s.Discoverable)
		}
		if d, ok := ifs["org.bluez.Device1"]; ok && boolean(d, "Paired") {
			name := str(d, "Alias")
			if name == "" {
				name = str(d, "Address")
			}
			s.Devices = append(s.Devices, BTDevice{Path: string(p), Address: str(d, "Address"), Name: name, Connected: boolean(d, "Connected")})
		}
	}
	return s
}

func btForget(conn *dbus.Conn, path string) error {
	for _, d := range btStatus(conn).Devices {
		if d.Path == path {
			return conn.Object("org.bluez", findAdapter(conn)).
				Call("org.bluez.Adapter1.RemoveDevice", 0, dbus.ObjectPath(path)).Err
		}
	}
	return errors.New("unknown device")
}
