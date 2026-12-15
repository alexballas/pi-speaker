package main

import (
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"
)

// btCache keeps the web UI from fetching and decoding BlueZ's whole object tree on every
// status poll. BlueZ signals every change the UI shows (a device paired, connected or
// removed, Discoverable switched, bluetoothd restarted), and each such signal marks the
// cache stale. Without the signal matches (watch failed) every call fetches, as before.
var btc = &btCache{maxAge: 30 * time.Second}

type btCache struct {
	gen    atomic.Uint64 // bumped by every relevant signal and by invalidate
	on     atomic.Bool   // signal matches are installed
	maxAge time.Duration // guards against a missed signal

	mu   sync.Mutex
	have bool
	at   uint64 // gen the cached status was fetched at
	t    time.Time
	s    BTStatus
}

func (c *btCache) invalidate() { c.gen.Add(1) }

// get returns the cached status, fetching it when stale. Only a status with an adapter is
// cached, so a transient error (bluetoothd busy or not up yet) is retried next time.
// VisibleSecs is a countdown, so it is always computed fresh.
func (c *btCache) get(fetch func() BTStatus) BTStatus {
	if !c.on.Load() {
		return fetch()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.have || c.at != c.gen.Load() || time.Since(c.t) > c.maxAge {
		g := c.gen.Load() // before fetching: a signal during the fetch makes it stale again
		c.s = fetch()
		c.at, c.t, c.have = g, time.Now(), c.s.Adapter
	}
	s := c.s
	if s.Adapter {
		s.VisibleSecs = visibleSecs(s.Discoverable)
	}
	return s
}

// watch subscribes to the BlueZ signals that change what btStatus reports. Only Device1
// and Adapter1 property changes count; MediaTransport1 chatter while streaming does not.
func (c *btCache) watch(conn *dbus.Conn) {
	if conn == nil {
		return
	}
	props := func(iface string) []dbus.MatchOption {
		return []dbus.MatchOption{dbus.WithMatchSender("org.bluez"), dbus.WithMatchInterface("org.freedesktop.DBus.Properties"),
			dbus.WithMatchMember("PropertiesChanged"), dbus.WithMatchArg(0, iface)}
	}
	for _, m := range [][]dbus.MatchOption{
		{dbus.WithMatchSender("org.bluez"), dbus.WithMatchInterface("org.freedesktop.DBus.ObjectManager")}, // InterfacesAdded/Removed
		props("org.bluez.Device1"),
		props("org.bluez.Adapter1"),
		{dbus.WithMatchSender("org.freedesktop.DBus"), dbus.WithMatchInterface("org.freedesktop.DBus"),
			dbus.WithMatchMember("NameOwnerChanged"), dbus.WithMatchArg(0, "org.bluez")}, // bluetoothd (re)started or stopped
	} {
		if err := conn.AddMatchSignal(m...); err != nil {
			log.Printf("bluetooth status cache off: %v", err)
			return
		}
	}
	ch := make(chan *dbus.Signal, 16)
	conn.Signal(ch)
	go func() {
		for range ch {
			c.invalidate()
		}
	}()
	c.invalidate()
	c.on.Store(true)
}
