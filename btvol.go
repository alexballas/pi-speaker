package main

import (
	"context"
	"errors"
	"log"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"
)

// Bluetooth volume <-> card volume, owned by speakerd bt-agent.
//
// bluealsa-aplay --volume=mixer did this itself, and badly for a sender that streams
// volume steps (a PC slider): it applied every step to the card from its D-Bus handler,
// and on every card value event, handled inside its audio loop, wrote the card's value
// back to BlueALSA as the PCM volume. During a drag those echoes carried stale values,
// fought the incoming steps (the volume went up and down for ~25 s after the drag), and
// each one made BlueALSA call BlueZ synchronously; the stalls cost hundreds of overruns
// and underruns a minute. Now bluealsa-aplay runs with --volume=none (it opens no mixer
// and turns the PCM's SoftVolume off) and the agent does the sync:
//
//   - Bluetooth -> card: BlueALSA's PCM Volume signals for A2DP sink PCMs that are
//     playing set the card control, latest value wins: one writer goroutine always takes
//     the newest value, so a burst of N steps costs a couple of writes, never a stale one.
//     Writes are ALSA control ioctls (alsactl.go) with alsa-lib's dB rounding
//     (alsatlv.go), so every step lands on the same card step as before.
//   - card -> Bluetooth: a change made elsewhere (web UI, AirPlay, DLNA) is set as the
//     PCM Volume of each playing PCM, which BlueALSA forwards to the sender. Our own card
//     writes are recognised (the card holds what we wrote) and not echoed back; the PCM
//     Volume signal our own Set causes is recognised too, so it does not move the card.
//   - When a stream starts, the card's volume is pushed to it (as bluealsa-aplay did when
//     it opened its mixer). As before, the card follows the sender only while it plays.
//
// Mapping, exactly bluealsa-aplay 4.3.1's (utils/aplay/aplay.c), volume v in 0..127:
//
//	card dB = (long)(10 * log2(v / 127) * 100) + max_dB, set with dir 0 (nearest step)
//	v = lround(2^((avg dB over channels - max_dB) / 100 / 10) * 127)
//
// and the mute bit (0x80 of each channel byte) is the card's playback switch.
//
// The agent follows /etc/speaker/bluealsa-aplay.env: it syncs only while that file says
// BT_VOLUME=none, using BT_MIXER_DEVICE and BT_MIXER_NAME. Kill switch: btVolSync below,
// or at run time `touch /etc/speaker/bt-volume-aplay && speakerd apply`, which goes back
// to bluealsa-aplay --volume=mixer (the agent then stays out of it).

const (
	btVolSync      = true                           // false: bluealsa-aplay syncs, as before
	btVolSyncOff   = "/etc/speaker/bt-volume-aplay" // exists: same as btVolSync = false
	btVolMax       = 127                            // A2DP absolute volume
	btVolSetWait   = 2 * time.Second                // D-Bus Set timeout
	btVolEchoTTL   = 30 * time.Second               // an echo later than this is not ours (> GDBus's 25 s BlueZ call)
	ifacePCM       = "org.bluealsa.PCM1"
	ifaceProps     = "org.freedesktop.DBus.Properties"
	sigPropsChange = ifaceProps + ".PropertiesChanged"
)

// btVolSyncEnabled is read by apply (btEnv), wherever it runs.
func btVolSyncEnabled() bool {
	if !btVolSync {
		return false
	}
	_, err := os.Stat(btVolSyncOff)
	return err != nil
}

// btLevelDB: bluealsa-aplay's io_worker_mixer_volume_sync_snd_mixer_elem,
//
//	long db = 10 * log2(1.0 * volume / vmax) * 100; db += max_dB;
//
// For v = 0, log2 is -inf, which the Pi's float-to-long conversion saturates to LONG_MIN;
// with max_dB >= 0 (both controls here) that is the lowest step (or mute). For a control
// whose max_dB is below 0, C's LONG_MIN + max_dB overflows (undefined; it would likely wrap
// to full volume): here v = 0 deliberately stays the lowest step instead.
func btLevelDB(v int, maxDB int64) int64 {
	if v <= 0 {
		return math.MinInt32
	}
	return int64(10*math.Log2(float64(v)/btVolMax)*100) + maxDB
}

// btVolFromDB: bluealsa-aplay's io_worker_mixer_volume_sync_ba_pcm, from each channel's dB.
//
//	volume_db_sum += ch_db - max_dB (per channel);
//	volume = lround(pow(2, (0.01 * volume_db_sum / ch) / 10) * vmax);
func btVolFromDB(dbs []int64, maxDB int64) int {
	if len(dbs) == 0 {
		return 0
	}
	var sum int64
	for _, db := range dbs {
		sum += db - maxDB
	}
	v := math.Round(math.Pow(2, (0.01*float64(sum)/float64(len(dbs)))/10) * btVolMax)
	return int(max(0, min(btVolMax, v)))
}

// btVol is one PCM volume as bluealsa-aplay reads it: the average of both channels (both
// carry the same value here), muted if either is.
type btVol struct {
	v     int
	muted bool
}

// packBTVol: BlueALSA's PCM1 Volume, ch1 << 8 | ch2, each 0..127 with 0x80 = muted.
func packBTVol(b btVol) uint16 {
	c := uint16(max(0, min(btVolMax, b.v)))
	if b.muted {
		c |= 0x80
	}
	return c<<8 | c
}

// unpackBTVol reads it like bluealsa-aplay: for stereo, the average and either mute.
// (BlueALSA reports ch2 = 0 for a mono PCM.)
func unpackBTVol(p uint16, channels int) btVol {
	ch1, ch2 := int(p>>8), int(p&0xff)
	if channels > 1 {
		return btVol{v: (ch1&0x7f + ch2&0x7f) / 2, muted: ch1&0x80 != 0 || ch2&0x80 != 0}
	}
	return btVol{v: ch1 & 0x7f, muted: ch1&0x80 != 0}
}

// cardTarget is what snd_mixer_selem_set_playback_dB_all(elem, db, 0) and
// snd_mixer_selem_set_playback_switch_all(elem, !muted) leave in the controls.
func cardTarget(e *mixerElem, cur mixerValue, b btVol) mixerValue {
	want := mixerValue{vol: append([]int64(nil), cur.vol...), sw: append([]bool(nil), cur.sw...)}
	raw, err := tlvConvertFromDB(e.tlv, e.min, e.max, btLevelDB(b.v, e.maxDB), 0)
	// _snd_mixer_selem_set_volume ignores a value outside the range.
	if err == nil && raw >= e.min && raw <= e.max {
		for i := range want.vol {
			want.vol[i] = raw
		}
	}
	for i := range want.sw {
		want.sw[i] = !b.muted
	}
	return want
}

// cardVol is the Bluetooth volume for what the controls hold. Without a switch, the mute
// state is the last one received (bluealsa-aplay's pcm_muted).
func cardVol(e *mixerElem, cur mixerValue, lastMuted bool) (btVol, error) {
	dbs, err := e.chanDB(cur)
	if err != nil {
		return btVol{}, err
	}
	b := btVol{v: btVolFromDB(dbs, e.maxDB), muted: lastMuted}
	if e.swID != 0 {
		b.muted = true
		for ch := 0; ch < e.channels; ch++ {
			if e.switchOn(cur, ch) {
				b.muted = false
			}
		}
	}
	return b, nil
}

// cardIO is the card's volume control (alsaCard; a fake in tests). Calls are serialised.
type cardIO interface {
	read() (*mixerElem, mixerValue, error)
	write(e *mixerElem, cur, want mixerValue) error
}

// volBus sets a BlueALSA PCM's Volume (D-Bus; a fake in tests).
type volBus interface {
	setVolume(ctx context.Context, pcm dbus.ObjectPath, packed uint16) error
}

type btPCM struct {
	running  bool
	channels int
	vol      btVol // last value on the bus, received or set by us
	haveVol  bool
	start    bool     // stream started: push the card's volume
	echoes   []btEcho // our Sets whose signal has not come back yet
}

type btEcho struct {
	vol btVol
	at  time.Time
	id  uint64
}

type btVolSyncer struct {
	card cardIO
	bus  volBus

	mu        sync.Mutex
	pcms      map[dbus.ObjectPath]*btPCM
	want      *btVol // newest Bluetooth volume not yet on the card
	cardDirty bool   // the card reported a change
	resync    bool   // BlueALSA may hold another value than the card
	refresh   bool   // BlueALSA (re)started: list its PCMs
	lastMuted bool
	echoID    uint64
	// Which came last, a Bluetooth volume or a card change: seq counts both, wantSeq and
	// cardSeq are the values at the newest of each.
	seq, wantSeq, cardSeq uint64

	cardMu    sync.Mutex // serialises card access; guards known*
	known     mixerValue // what the card holds as far as we know (written or read)
	haveKnown bool
	knownBT   *btVol // the Bluetooth volume known was written for, nil if read

	writeKick, pushKick chan struct{}
	lister              func() map[dbus.ObjectPath]map[string]dbus.Variant
	errs                errLog
}

func newBTVolSyncer(card cardIO, bus volBus) *btVolSyncer {
	return &btVolSyncer{card: card, bus: bus, pcms: map[dbus.ObjectPath]*btPCM{},
		writeKick: make(chan struct{}, 1), pushKick: make(chan struct{}, 1)}
}

func kick(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// pcmProps handles a PCM's properties: all of them when it appears (added), else the
// changed ones. It runs in the D-Bus reader and never blocks.
func (s *btVolSyncer) pcmProps(path dbus.ObjectPath, props map[string]dbus.Variant, added bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.pcms[path]
	if added {
		if !isBTSink(props) {
			return
		}
		if st == nil {
			st = &btPCM{channels: 2}
			s.pcms[path] = st
		}
	}
	if st == nil {
		return
	}
	wasRunning := st.running && !added
	if v, ok := props["Channels"].Value().(byte); ok {
		st.channels = int(v)
	}
	if v, ok := props["Running"].Value().(bool); ok {
		st.running = v
	}
	if st.running && !wasRunning {
		st.start = true
		kick(s.pushKick)
	}
	u, ok := props["Volume"].Value().(uint16)
	if !ok {
		return
	}
	b := unpackBTVol(u, st.channels)
	if st.takeEcho(b) {
		if st.haveVol && st.vol != b {
			// The sender changed the volume between our Set and its echo, and BlueALSA
			// now holds what we set while the card holds the sender's value: send the
			// card's value again.
			s.resync = true
			kick(s.pushKick)
		}
		st.vol, st.haveVol = b, true
		return
	}
	if st.haveVol && b == st.vol {
		return
	}
	st.vol, st.haveVol = b, true
	if !wasRunning || !st.running {
		return // as bluealsa-aplay: the card follows a sender only while it plays
	}
	s.want = &b
	s.seq++
	s.wantSeq = s.seq
	kick(s.writeKick)
}

// takeEcho reports whether b is the signal for one of our own Sets, and forgets it and
// any older one.
func (st *btPCM) takeEcho(b btVol) bool {
	now := time.Now()
	for i, e := range st.echoes {
		if e.vol == b && now.Sub(e.at) < btVolEchoTTL {
			st.echoes = st.echoes[i+1:]
			return true
		}
	}
	return false
}

func (s *btVolSyncer) pcmRemoved(path dbus.ObjectPath) {
	s.mu.Lock()
	delete(s.pcms, path)
	s.mu.Unlock()
}

// bluealsaOwner: BlueALSA started (relist its PCMs) or stopped (forget them).
func (s *btVolSyncer) bluealsaOwner(up bool) {
	s.mu.Lock()
	clear(s.pcms)
	s.refresh = up
	s.mu.Unlock()
	if up {
		kick(s.pushKick)
	}
}

// cardChanged is called by the card's event reader.
func (s *btVolSyncer) cardChanged() {
	s.mu.Lock()
	s.cardDirty = true
	s.seq++
	s.cardSeq = s.seq
	s.mu.Unlock()
	kick(s.pushKick)
}

// writer applies the newest Bluetooth volume to the card. The pusher holds back while a
// Bluetooth volume is pending (it would read and send a card value about to be replaced),
// so once the card is written, the pusher is kicked for whatever it held back.
func (s *btVolSyncer) writer() {
	for range s.writeKick {
		for s.writeOnce() {
		}
		kick(s.pushKick)
	}
}

func (s *btVolSyncer) writeOnce() bool {
	s.mu.Lock()
	w, seq := s.want, s.wantSeq
	s.want = nil
	s.mu.Unlock()
	if w == nil {
		return false
	}
	s.cardMu.Lock()
	defer s.cardMu.Unlock()
	e, cur, err := s.card.read()
	if err == nil {
		s.mu.Lock()
		// Someone else (web UI, AirPlay, DLNA) changed the card after this Bluetooth
		// volume arrived: the newer change wins. The pusher (kicked when we are done)
		// sends it to the sender, whose PCM now holds w.
		drop := s.haveKnown && !cur.equal(s.known) && s.cardSeq > seq
		if !drop {
			s.lastMuted = w.muted
		}
		s.mu.Unlock()
		if drop {
			return true
		}
		want := cardTarget(e, cur, *w)
		if !want.equal(cur) {
			err = s.card.write(e, cur, want)
		}
		if err == nil {
			s.known, s.haveKnown, s.knownBT = want, true, w
		}
	}
	if err != nil {
		s.haveKnown, s.knownBT = false, nil
	}
	if !errors.Is(err, errBTVolOff) {
		s.errs.log("bt volume: card", err)
	}
	return true
}

// pusher sends card changes and the volume at stream start to BlueALSA.
func (s *btVolSyncer) pusher() {
	for range s.pushKick {
		for s.pushOnce() {
		}
	}
}

type btPush struct {
	path dbus.ObjectPath
	vol  btVol
	id   uint64
}

func (s *btVolSyncer) pushOnce() bool {
	s.mu.Lock()
	refresh := s.refresh
	s.refresh = false
	s.mu.Unlock()
	if refresh && s.lister != nil {
		for p, props := range s.lister() {
			s.mu.Lock()
			known := s.pcms[p] != nil
			s.mu.Unlock()
			if !known {
				s.pcmProps(p, props, true)
			}
		}
	}

	s.mu.Lock()
	if s.want != nil {
		// A Bluetooth volume is on its way to the card: reading the card now would send
		// (or, for a resync, settle on) a value the writer is about to replace. The
		// writer kicks us once it is written.
		s.mu.Unlock()
		return false
	}
	dirty, resync := s.cardDirty, s.resync
	s.cardDirty, s.resync = false, false
	starting := false
	for _, st := range s.pcms {
		starting = starting || st.start && st.running
	}
	s.mu.Unlock()
	if !dirty && !starting && !resync {
		return refresh
	}

	// Lock order: cardMu, then mu.
	s.cardMu.Lock()
	e, cur, err := s.card.read()
	s.mu.Lock()
	if s.want != nil {
		// A Bluetooth volume arrived while we read the card: it goes first, as above.
		s.cardDirty = s.cardDirty || dirty
		s.resync = s.resync || resync
		s.mu.Unlock()
		s.cardMu.Unlock()
		return false
	}
	var b btVol
	if err == nil {
		b, err = cardVol(e, cur, s.lastMuted)
	}
	if err != nil {
		for _, st := range s.pcms {
			st.start = false // retried at the next change
		}
		s.mu.Unlock()
		s.cardMu.Unlock()
		if !errors.Is(err, errBTVolOff) {
			s.errs.log("bt volume: card", err)
		}
		return true
	}
	changed := !s.haveKnown || !cur.equal(s.known)
	if changed {
		s.knownBT = nil
	}
	s.known, s.haveKnown = cur, true
	if s.knownBT != nil {
		// The card still holds what a sender set: give back that value rather than the
		// card step's (5 and 6 are both -45 dB here; 100 reads back as 103).
		b = *s.knownBT
	}

	var todo []btPush
	now := time.Now()
	for p, st := range s.pcms {
		if !st.running {
			continue
		}
		if st.start || (changed || resync) && (!st.haveVol || st.vol != b) {
			s.echoID++
			for len(st.echoes) > 0 && now.Sub(st.echoes[0].at) >= btVolEchoTTL {
				st.echoes = st.echoes[1:] // a Set that timed out and never came back
			}
			st.echoes = append(st.echoes, btEcho{vol: b, at: now, id: s.echoID})
			st.vol, st.haveVol = b, true
			todo = append(todo, btPush{p, b, s.echoID})
		}
		st.start = false
	}
	s.mu.Unlock()
	s.cardMu.Unlock()

	for _, t := range todo {
		ctx, cancel := context.WithTimeout(context.Background(), btVolSetWait)
		err := s.bus.setVolume(ctx, t.path, packBTVol(t.vol))
		cancel()
		s.errs.log("bt volume: set "+string(t.path), err)
		if err == nil {
			// The signal precedes the reply on the bus and the D-Bus reader handled it
			// before this call returned: if it was not taken, BlueALSA had nothing to say.
			s.mu.Lock()
			if st := s.pcms[t.path]; st != nil {
				for i, e := range st.echoes {
					if e.id == t.id {
						st.echoes = append(st.echoes[:i:i], st.echoes[i+1:]...)
						break
					}
				}
			}
			s.mu.Unlock()
		}
	}
	return true
}

// errLog logs an error once until it changes or clears.
type errLog struct {
	mu   sync.Mutex
	last map[string]string
}

func (l *errLog) log(what string, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last == nil {
		l.last = map[string]string{}
	}
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if l.last[what] != msg && msg != "" {
		log.Printf("%s: %s", what, msg)
	}
	l.last[what] = msg
}

// DeliverSignal makes the syncer the signal handler of its own D-Bus connection: the
// connection's reader calls it for each signal in bus order (the shared connection's
// channels may reorder when full), and it only updates state.
func (s *btVolSyncer) DeliverSignal(iface, name string, sig *dbus.Signal) {
	switch iface + "." + name {
	case sigPropsChange:
		if len(sig.Body) >= 2 {
			if i, _ := sig.Body[0].(string); i == ifacePCM {
				props, _ := sig.Body[1].(map[string]dbus.Variant)
				s.pcmProps(sig.Path, props, false)
			}
		}
	case sigPCMAdded:
		if len(sig.Body) == 2 {
			p, _ := sig.Body[0].(dbus.ObjectPath)
			ifs, _ := sig.Body[1].(map[string]map[string]dbus.Variant)
			if props, ok := ifs[ifacePCM]; ok {
				s.pcmProps(p, props, true)
			}
		}
	case sigPCMGone:
		if len(sig.Body) == 2 {
			p, _ := sig.Body[0].(dbus.ObjectPath)
			ifs, _ := sig.Body[1].([]string)
			for _, i := range ifs {
				if i == ifacePCM {
					s.pcmRemoved(p)
				}
			}
		}
	case "org.freedesktop.DBus.NameOwnerChanged":
		if len(sig.Body) == 3 {
			if n, _ := sig.Body[0].(string); n == "org.bluealsa" {
				owner, _ := sig.Body[2].(string)
				s.bluealsaOwner(owner != "")
			}
		}
	}
}

type dbusVolBus struct{ conn *dbus.Conn }

func (b dbusVolBus) setVolume(ctx context.Context, pcm dbus.ObjectPath, packed uint16) error {
	return b.conn.Object("org.bluealsa", pcm).CallWithContext(ctx, ifaceProps+".Set", 0,
		ifacePCM, "Volume", dbus.MakeVariant(packed)).Err
}

// watchBTVolume runs the sync for the agent's lifetime, on its own D-Bus connection.
func watchBTVolume() {
	card := &alsaCard{envPath: btEnvPath, fd: -1}
	s := newBTVolSyncer(card, nil)
	card.changed = s.cardChanged
	conn, err := dbus.ConnectSystemBus(dbus.WithSignalHandler(s))
	if err != nil {
		log.Printf("bt volume: %v", err)
		return
	}
	s.bus = dbusVolBus{conn}
	s.lister = func() map[dbus.ObjectPath]map[string]dbus.Variant { return btPCMs(conn) }
	for _, m := range [][]dbus.MatchOption{
		{dbus.WithMatchSender("org.bluealsa"), dbus.WithMatchInterface(ifaceProps),
			dbus.WithMatchMember("PropertiesChanged"), dbus.WithMatchArg(0, ifacePCM)},
		{dbus.WithMatchSender("org.bluealsa"), dbus.WithMatchInterface(ifaceObjMgr)},
		{dbus.WithMatchSender("org.freedesktop.DBus"), dbus.WithMatchInterface("org.freedesktop.DBus"),
			dbus.WithMatchMember("NameOwnerChanged"), dbus.WithMatchArg(0, "org.bluealsa")},
	} {
		if err := conn.AddMatchSignal(m...); err != nil {
			log.Printf("bt volume: %v", err)
			return
		}
	}
	go s.writer()
	go s.pusher()
	s.bluealsaOwner(true) // list the PCMs there already are
}

// errBTVolOff: bluealsa-aplay syncs the volume itself (see btVolSyncOff), or there is no
// card volume control to sync with.
var errBTVolOff = errors.New("volume sync off")

// alsaCard is the card control named in bluealsa-aplay.env, opened on first use and
// reopened when the file changes or the card goes away.
type alsaCard struct {
	envPath string
	changed func() // a relevant control event arrived

	mu      sync.Mutex
	stamp   string // envPath's identity when last parsed
	on      bool
	card    string
	name    string
	fd      int // for ioctls, -1 = closed
	ev      *os.File
	elem    *mixerElem
	stale   atomic.Bool   // controls were added/removed/changed shape: look up again
	volID   atomic.Uint32 // for the event reader
	swID    atomic.Uint32
	lastErr string
	// reopening: the event reader failed (card unplugged?) and reopen is retrying.
	reopening atomic.Bool
}

// btVolConfig parses bluealsa-aplay.env: the agent syncs when it says BT_VOLUME=none and
// names a card (hw:ID) and control.
func btVolConfig(env string) (card, name string, on bool) {
	vars := map[string]string{}
	for _, l := range strings.Split(env, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(l), "=")
		if !ok || strings.HasPrefix(k, "#") {
			continue
		}
		if u, err := strconv.Unquote(v); err == nil {
			v = u
		}
		vars[k] = v
	}
	card, ok := strings.CutPrefix(vars["BT_MIXER_DEVICE"], "hw:")
	name = vars["BT_MIXER_NAME"]
	return card, name, ok && card != "" && name != "" && vars["BT_VOLUME"] == "none"
}

func (c *alsaCard) refreshLocked() {
	fi, err := os.Stat(c.envPath)
	stamp := ""
	if err == nil {
		st, _ := fi.Sys().(*syscall.Stat_t)
		stamp = fi.ModTime().String() + "/" + strconv.FormatInt(fi.Size(), 10)
		if st != nil {
			stamp += "/" + strconv.FormatUint(st.Ino, 10)
		}
	}
	if stamp == c.stamp && c.stamp != "" {
		return
	}
	c.stamp = stamp
	b, _ := os.ReadFile(c.envPath)
	card, name, on := btVolConfig(string(b))
	if card != c.card || name != c.name || on != c.on {
		c.closeLocked()
		c.card, c.name, c.on = card, name, on
		if on {
			log.Printf("bt volume: syncing with %s control %q", card, name)
		}
	}
}

func (c *alsaCard) closeLocked() {
	if c.ev != nil {
		c.ev.Close() // ends the event reader
		c.ev = nil
	}
	if c.fd >= 0 {
		syscall.Close(c.fd)
		c.fd = -1
	}
	c.elem = nil
	c.volID.Store(0)
	c.swID.Store(0)
}

func (c *alsaCard) openLocked() (*mixerElem, error) {
	c.refreshLocked()
	if !c.on {
		return nil, errBTVolOff
	}
	if c.fd < 0 {
		fd, err := openCtlDev(c.card, syscall.O_RDWR)
		if err != nil {
			return nil, err
		}
		evfd, err := openCtl(c.card) // non-blocking, subscribed
		if err != nil {
			syscall.Close(fd)
			return nil, err
		}
		c.fd, c.ev = fd, os.NewFile(uintptr(evfd), "alsa-ctl-events")
		c.stale.Store(false)
		go c.events(c.ev)
	}
	if c.elem == nil || c.stale.Swap(false) {
		e, err := lookupMixerElem(c.fd, c.name)
		if err != nil {
			// The softvol control exists only once its PCM was opened: next change.
			c.elem = nil
			return nil, err
		}
		c.elem = e
		c.volID.Store(e.volID)
		c.swID.Store(e.swID)
	}
	return c.elem, nil
}

func (c *alsaCard) read() (*mixerElem, mixerValue, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, err := c.openLocked()
	if err != nil {
		return nil, mixerValue{}, err
	}
	v, err := e.read(c.fd)
	if err != nil {
		c.closeLocked() // card gone (ENODEV) or similar: reopen next time
	}
	return e, v, err
}

func (c *alsaCard) write(e *mixerElem, cur, want mixerValue) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.elem != e || c.fd < 0 {
		return errors.New("control changed")
	}
	err := e.write(c.fd, cur, want)
	if err != nil {
		c.closeLocked()
	}
	return err
}

// events blocks (in the runtime's poller, no thread) on the control device's events and
// reports value changes of our two controls, and any added or removed control.
func (c *alsaCard) events(f *os.File) {
	buf := make([]byte, ctlEventSize*16)
	for {
		n, err := f.Read(buf)
		if err != nil {
			c.mu.Lock()
			ours := c.ev == f
			if ours {
				c.closeLocked()
			}
			c.mu.Unlock()
			if !errors.Is(err, os.ErrClosed) {
				log.Printf("bt volume: card events: %v", err)
				if ours && c.reopening.CompareAndSwap(false, true) {
					go c.reopen()
				}
			}
			return
		}
		hit := false
		vol, sw := c.volID.Load(), c.swID.Load()
		for _, ev := range parseCtlEvents(buf[:n]) {
			if ev.mask == ctlEventMaskRm || ev.mask&(ctlEventMaskInfo|ctlEventMaskAdd|ctlEventMaskTLV) != 0 {
				c.stale.Store(true)
				hit = true
			}
			if ev.mask&ctlEventMaskValue != 0 && ev.numid != 0 && (ev.numid == vol || ev.numid == sw) {
				hit = true
			}
		}
		if hit && c.changed != nil {
			c.changed()
		}
	}
}

// reopen brings the card's events back after the reader failed (a USB card unplugged and
// back): otherwise changes made elsewhere would reach the sender only after its next
// volume step. bluealsa-aplay reopened its mixer with its PCM. It retries with backoff
// until the card opens or syncing is off, then reports a change so the pusher compares.
func (c *alsaCard) reopen() {
	defer c.reopening.Store(false)
	for wait := 2 * time.Second; ; wait = min(2*wait, 30*time.Second) {
		time.Sleep(wait)
		c.mu.Lock()
		if c.fd >= 0 {
			c.mu.Unlock()
			return // reopened by a read meanwhile
		}
		_, err := c.openLocked()
		open := c.fd >= 0
		c.mu.Unlock()
		if open {
			if c.changed != nil {
				c.changed()
			}
			return
		}
		if errors.Is(err, errBTVolOff) {
			return
		}
	}
}
