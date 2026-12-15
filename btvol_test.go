package main

import (
	"context"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func TestBTVolPacking(t *testing.T) {
	for _, c := range []struct {
		b      btVol
		packed uint16
	}{
		{btVol{0, false}, 0x0000},
		{btVol{127, false}, 0x7f7f},
		{btVol{64, true}, 0xc0c0},
		{btVol{0, true}, 0x8080},
		{btVol{200, false}, 0x7f7f}, // clamped
	} {
		if got := packBTVol(c.b); got != c.packed {
			t.Errorf("pack(%v) = %#04x, want %#04x", c.b, got, c.packed)
		}
	}
	for _, c := range []struct {
		packed   uint16
		channels int
		want     btVol
	}{
		{0x4040, 2, btVol{64, false}},
		{0x4020, 2, btVol{48, false}},  // average, as bluealsa-aplay
		{0xc040, 2, btVol{64, true}},   // either channel muted
		{0x40c0, 2, btVol{64, true}},   // either channel muted
		{0x4000, 1, btVol{64, false}},  // mono: BlueALSA sends ch2 = 0
		{0xc000, 1, btVol{64, true}},   // mono, muted
		{0x7fff, 1, btVol{127, false}}, // mono ignores ch2
	} {
		if got := unpackBTVol(c.packed, c.channels); got != c.want {
			t.Errorf("unpack(%#04x, %d ch) = %v, want %v", c.packed, c.channels, got, c.want)
		}
	}
}

func TestBTEnvAndConfig(t *testing.T) {
	c := Config{Output: "Device", Mixer: "Speaker"}
	on, off := btEnvFor(c, true), btEnvFor(c, false)
	if !strings.Contains(on, "BT_VOLUME=none\n") || !strings.Contains(off, "BT_VOLUME=mixer\n") {
		t.Errorf("env:\n%s\n%s", on, off)
	}
	for _, env := range []string{on, off} {
		if !strings.Contains(env, "BT_MIXER_DEVICE=hw:Device\nBT_MIXER_NAME=\"Speaker\"\n") {
			t.Errorf("env lacks the control:\n%s", env)
		}
	}
	if card, name, sync := btVolConfig(on); card != "Device" || name != "Speaker" || !sync {
		t.Errorf("btVolConfig(on) = %q %q %v", card, name, sync)
	}
	if _, _, sync := btVolConfig(off); sync {
		t.Error("btVolConfig(mixer): agent must stay out")
	}
	soft := btEnvFor(Config{Output: "Device"}, true)
	if card, name, sync := btVolConfig(soft); card != "Device" || name != softvolName || !sync {
		t.Errorf("softvol: %q %q %v\n%s", card, name, sync, soft)
	}
	none := Config{}
	if btEnvFor(none, true) != btEnvFor(none, false) || !strings.Contains(btEnvFor(none, true), "BT_VOLUME=software\n") {
		t.Errorf("no output: want today's software volume\n%s", btEnvFor(none, true))
	}
	if _, _, sync := btVolConfig(btEnvFor(none, true)); sync {
		t.Error("no output: agent must stay out")
	}
}

// speakerElem is the Pi's 'Speaker' control: volume numid 8 with 2 values, 0..45,
// dBminmax -45..0; switch numid 7 with 1 value.
func speakerElem() *mixerElem {
	return &mixerElem{name: "Speaker", volID: 8, volCount: 2, min: 0, max: 45, tlv: speakerTLV,
		maxDB: 0, swID: 7, swCount: 1, channels: 2}
}

// fakeCard holds the controls in memory and reports each change like the kernel does.
type fakeCard struct {
	mu      sync.Mutex
	e       *mixerElem
	v       mixerValue
	writes  int
	hist    []int64       // volume after each of our writes
	gate    chan struct{} // the first write waits for it
	onEvent func()        // a value event
	onRead  func()        // runs once, at the start of the next read
}

func newFakeCard(raw int64) *fakeCard {
	return &fakeCard{e: speakerElem(), v: mixerValue{vol: []int64{raw, raw}, sw: []bool{true}}}
}

func (f *fakeCard) read() (*mixerElem, mixerValue, error) {
	if f.onRead != nil {
		h := f.onRead
		f.onRead = nil
		h()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.e, mixerValue{vol: slices.Clone(f.v.vol), sw: slices.Clone(f.v.sw)}, nil
}

func (f *fakeCard) write(e *mixerElem, cur, want mixerValue) error {
	if f.gate != nil {
		<-f.gate
		f.gate = nil
	}
	f.mu.Lock()
	f.v = mixerValue{vol: slices.Clone(want.vol), sw: slices.Clone(want.sw)}
	f.writes++
	f.hist = append(f.hist, want.vol[0])
	f.mu.Unlock()
	if f.onEvent != nil {
		f.onEvent()
	}
	return nil
}

// external is a change by someone else (web UI, AirPlay, DLNA).
func (f *fakeCard) external(raw int64, on bool) {
	f.mu.Lock()
	f.v = mixerValue{vol: []int64{raw, raw}, sw: []bool{on}}
	f.mu.Unlock()
	if f.onEvent != nil {
		f.onEvent()
	}
}

func (f *fakeCard) raw() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.v.vol[0]
}

// fakeBus is BlueALSA: a Set comes back as a Volume signal before the call returns
// (bluealsa emits it before replying, and the D-Bus reader delivers it first); twice if
// BlueZ also reports the new value back.
type fakeBus struct {
	mu       sync.Mutex
	s        *btVolSyncer
	sets     []uint16
	channels int
	twice    bool
}

func (b *fakeBus) setVolume(ctx context.Context, pcm dbus.ObjectPath, packed uint16) error {
	b.mu.Lock()
	b.sets = append(b.sets, packed)
	b.mu.Unlock()
	echo := packed
	if b.channels == 1 {
		echo &= 0xff00
	}
	b.s.pcmProps(pcm, map[string]dbus.Variant{"Volume": dbus.MakeVariant(echo)}, false)
	if b.twice {
		b.s.pcmProps(pcm, map[string]dbus.Variant{"Volume": dbus.MakeVariant(echo)}, false)
	}
	return nil
}

func (b *fakeBus) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.sets)
}

const testPCM = dbus.ObjectPath("/org/bluealsa/hci0/dev_00_11_22_33_44_55/a2dpsnk/source")

func pcmAdded(running bool, vol uint16, channels byte) map[string]dbus.Variant {
	return map[string]dbus.Variant{
		"Transport": dbus.MakeVariant("A2DP-sink"), "Mode": dbus.MakeVariant("source"),
		"Running": dbus.MakeVariant(running), "Volume": dbus.MakeVariant(vol),
		"Channels": dbus.MakeVariant(channels),
	}
}

func volSignal(v int, muted bool) map[string]dbus.Variant {
	return map[string]dbus.Variant{"Volume": dbus.MakeVariant(packBTVol(btVol{v, muted}))}
}

// newTestSync wires a syncer to a fake card and bus, stepped by hand with settle.
func newTestSync(raw int64) (*btVolSyncer, *fakeCard, *fakeBus) {
	card := newFakeCard(raw)
	bus := &fakeBus{channels: 2}
	s := newBTVolSyncer(card, bus)
	bus.s = s
	card.onEvent = s.cardChanged
	return s, card, bus
}

// settle runs the writer and pusher until neither has anything left to do.
func settle(t *testing.T, s *btVolSyncer) {
	t.Helper()
	for i := 0; ; i++ {
		w, p := s.writeOnce(), s.pushOnce()
		if !w && !p {
			return
		}
		if i > 100 {
			t.Fatal("volume sync does not settle (loop)")
		}
	}
}

// rawFor is the card step a Bluetooth volume lands on.
func rawFor(v int) int64 {
	raw, _ := tlvConvertFromDB(speakerTLV, 0, 45, btLevelDB(v, 0), 0)
	return raw
}

func TestBTVolStreamStartPushesCard(t *testing.T) {
	s, card, bus := newTestSync(10)
	s.pcmProps(testPCM, pcmAdded(true, packBTVol(btVol{100, false}), 2), true)
	settle(t, s)
	// raw 10 = -35 dB -> lround(2^-3.5 * 127) = 11
	if bus.count() != 1 || bus.sets[0] != packBTVol(btVol{11, false}) {
		t.Errorf("start: sets %#04x, want one of %#04x", bus.sets, packBTVol(btVol{11, false}))
	}
	if card.writes != 0 || card.raw() != 10 {
		t.Errorf("start must not touch the card: %d writes, raw %d", card.writes, card.raw())
	}
	// Not playing: the sender's volume does not move the card (as bluealsa-aplay).
	s.pcmProps(testPCM, map[string]dbus.Variant{"Running": dbus.MakeVariant(false)}, false)
	s.pcmProps(testPCM, volSignal(90, false), false)
	settle(t, s)
	if card.writes != 0 {
		t.Errorf("paused stream moved the card")
	}
	// Playing again: the card's volume is pushed again.
	s.pcmProps(testPCM, map[string]dbus.Variant{"Running": dbus.MakeVariant(true)}, false)
	settle(t, s)
	if bus.count() != 2 || card.writes != 0 {
		t.Errorf("resume: %d sets, %d writes; want 2, 0", bus.count(), card.writes)
	}
}

// A sender's drag: every step reaches the card, nothing goes back to BlueALSA.
func TestBTVolDragNoEcho(t *testing.T) {
	s, card, bus := newTestSync(10)
	s.pcmProps(testPCM, pcmAdded(true, packBTVol(btVol{11, false}), 2), true)
	settle(t, s)
	sets := bus.count()
	for _, v := range []int{11, 20, 40, 60, 80, 100, 127, 90, 60, 30, 10, 0, 6, 3} {
		s.pcmProps(testPCM, volSignal(v, false), false)
		settle(t, s)
		if card.raw() != rawFor(v) {
			t.Errorf("BT %d: card raw %d, want %d", v, card.raw(), rawFor(v))
		}
	}
	if bus.count() != sets {
		t.Errorf("drag echoed %d volume(s) back to BlueALSA: %#04x", bus.count()-sets, bus.sets[sets:])
	}
	// Mute travels as the switch.
	s.pcmProps(testPCM, volSignal(50, true), false)
	settle(t, s)
	if card.v.sw[0] || card.raw() != rawFor(50) {
		t.Errorf("muted 50: switch %v raw %d", card.v.sw, card.raw())
	}
	s.pcmProps(testPCM, volSignal(50, false), false)
	settle(t, s)
	if !card.v.sw[0] {
		t.Error("unmute: switch still off")
	}
	if bus.count() != sets {
		t.Errorf("mute echoed back to BlueALSA")
	}
}

// The bottom of the card's range: v 0..5 all land on its lowest step (-45 dB), which
// reads back as 6. Neither direction may start a loop there.
func TestBTVolEchoBottomRange(t *testing.T) {
	for _, twice := range []bool{false, true} {
		s, card, bus := newTestSync(20)
		bus.twice = twice
		s.pcmProps(testPCM, pcmAdded(true, packBTVol(btVol{30, false}), 2), true)
		settle(t, s)
		sets := bus.count()
		// Sender sweeps through the clamped range, up and down.
		for _, v := range []int{6, 5, 4, 3, 2, 1, 0, 1, 2, 3, 4, 5, 6, 7, 6, 0, 9} {
			s.pcmProps(testPCM, volSignal(v, false), false)
			settle(t, s)
			if card.raw() != rawFor(v) {
				t.Errorf("BT %d: raw %d, want %d", v, card.raw(), rawFor(v))
			}
		}
		if bus.count() != sets {
			t.Errorf("twice=%v: bottom range echoed %#04x back", twice, bus.sets[sets:])
		}
		// Someone else turns the card all the way down: the sender gets 6 once, and
		// that Set's echo does not move the card.
		w := card.writes
		card.external(0, true)
		settle(t, s)
		card.external(0, true) // repeated event, same value
		settle(t, s)
		if bus.count() != sets+1 || bus.sets[sets] != packBTVol(btVol{6, false}) || card.writes != w {
			t.Errorf("twice=%v: external 0: sets %#04x (want one 0x0606), writes %d (want %d)",
				twice, bus.sets[sets:], card.writes, w)
		}
		// The sender now steps 5 -> 4 -> 3: the same card step (6 itself is raw 1), so no
		// write and no Set.
		for _, v := range []int{5, 4, 3} {
			s.pcmProps(testPCM, volSignal(v, false), false)
			settle(t, s)
		}
		if card.writes != w || bus.count() != sets+1 || card.raw() != 0 {
			t.Errorf("twice=%v: bottom steps: writes %d sets %d raw %d", twice, card.writes-w, bus.count()-sets-1, card.raw())
		}
	}
}

// Changes made elsewhere reach the sender once each; their echoes never move the card.
func TestBTVolExternalChanges(t *testing.T) {
	for _, channels := range []byte{1, 2} {
		s, card, bus := newTestSync(10)
		bus.channels = int(channels)
		s.pcmProps(testPCM, pcmAdded(true, 0x4040, channels), true)
		settle(t, s)
		sets, writes := bus.count(), card.writes
		for _, raw := range []int64{20, 30, 45, 0, 44, 10} {
			card.external(raw, true)
			settle(t, s)
		}
		if card.writes != writes {
			t.Errorf("%d ch: echoes of our Sets wrote the card %d times", channels, card.writes-writes)
		}
		if got := bus.count() - sets; got != 6 {
			t.Errorf("%d ch: %d Sets for 6 changes", channels, got)
		}
		// Mute from the web UI (switch off) reaches the sender as the mute bit.
		card.external(10, false)
		settle(t, s)
		if last := bus.sets[len(bus.sets)-1]; last != packBTVol(btVol{11, true}) {
			t.Errorf("%d ch: switch off sent %#04x", channels, last)
		}
		// A change that maps to the volume the sender already has is not sent.
		n := bus.count()
		card.external(10, false) // same again
		settle(t, s)
		if bus.count() != n {
			t.Errorf("%d ch: unchanged card sent a Set", channels)
		}
	}
}

// A Set that comes back late (after a newer one) must not be applied either.
func TestBTVolLateEchoes(t *testing.T) {
	s, card, _ := newTestSync(10)
	late := &lateBus{}
	s.bus = late
	s.pcmProps(testPCM, pcmAdded(true, 0x0b0b, 2), true)
	settle(t, s)
	w := card.writes
	card.external(20, true)
	settle(t, s)
	card.external(30, true)
	settle(t, s)
	if len(late.sets) != 3 {
		t.Fatalf("sets %#04x", late.sets)
	}
	// Both echoes arrive now, oldest first: neither is a change by the sender.
	for _, p := range late.sets[1:] {
		s.pcmProps(testPCM, map[string]dbus.Variant{"Volume": dbus.MakeVariant(p)}, false)
		settle(t, s)
	}
	if card.writes != w || card.raw() != 30 {
		t.Errorf("late echoes moved the card: writes %d raw %d", card.writes-w, card.raw())
	}
	// BlueALSA ended on 30's volume, which it already has: at most one more Set.
	if len(late.sets) > 4 {
		t.Errorf("late echoes: %d Sets", len(late.sets))
	}
	// A genuine step afterwards still works.
	s.pcmProps(testPCM, volSignal(100, false), false)
	settle(t, s)
	if card.raw() != rawFor(100) {
		t.Errorf("after echoes: raw %d want %d", card.raw(), rawFor(100))
	}
}

// lateBus is BlueALSA whose signals arrive after the reply (a slow BlueZ, a timeout).
type lateBus struct{ sets []uint16 }

func (b *lateBus) setVolume(ctx context.Context, pcm dbus.ObjectPath, packed uint16) error {
	b.sets = append(b.sets, packed)
	return context.DeadlineExceeded
}

// Latest wins: a burst of 100 steps while the card is busy costs a couple of writes, the
// last value always ends up on the card, and the card never goes back to an older one.
func TestBTVolCoalescing(t *testing.T) {
	for _, order := range []string{"up", "down", "random"} {
		s, card, bus := newTestSync(0)
		s.pcmProps(testPCM, pcmAdded(true, 0x0606, 2), true)
		settle(t, s)
		card.gate = make(chan struct{})
		writerDone := make(chan struct{})
		go func() { s.writer(); close(writerDone) }()
		go s.pusher()

		vals := make([]int, 100)
		for i := range vals {
			switch order {
			case "up":
				vals[i] = 20 + i
			case "down":
				vals[i] = 120 - i
			default:
				vals[i] = rand.IntN(128)
			}
		}
		for i, v := range vals {
			s.pcmProps(testPCM, volSignal(v, false), false)
			if i == 0 {
				time.Sleep(10 * time.Millisecond) // the writer is now blocked in the first write
			}
		}
		close(card.gate)
		last := vals[len(vals)-1]
		deadline := time.Now().Add(5 * time.Second)
		for card.raw() != rawFor(last) && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		card.mu.Lock()
		hist, writes := slices.Clone(card.hist), card.writes
		card.mu.Unlock()
		if hist[len(hist)-1] != rawFor(last) {
			t.Errorf("%s: final raw %d, want %d (history %v)", order, hist[len(hist)-1], rawFor(last), hist)
		}
		if writes > 3 {
			t.Errorf("%s: %d writes for a burst of 100: %v", order, writes, hist)
		}
		switch order {
		case "up":
			if !slices.IsSorted(hist) {
				t.Errorf("up: card went back to a stale value: %v", hist)
			}
		case "down":
			if !slices.IsSortedFunc(hist, func(a, b int64) int { return int(b - a) }) {
				t.Errorf("down: card went back to a stale value: %v", hist)
			}
		}
		if bus.count() != 1 { // only the stream start
			t.Errorf("%s: %d Sets back to BlueALSA during the burst", order, bus.count()-1)
		}
		close(s.writeKick)
		<-writerDone // the writer kicks the pusher
		close(s.pushKick)
	}
}

// BlueALSA restarting forgets its PCMs; they are listed again.
func TestBTVolRelist(t *testing.T) {
	s, _, bus := newTestSync(10)
	s.lister = func() map[dbus.ObjectPath]map[string]dbus.Variant {
		return map[dbus.ObjectPath]map[string]dbus.Variant{testPCM: pcmAdded(true, 0x4040, 2)}
	}
	s.bluealsaOwner(true)
	settle(t, s)
	if bus.count() != 1 {
		t.Errorf("listed running PCM: %d Sets, want 1", bus.count())
	}
	s.bluealsaOwner(false)
	if len(s.pcms) != 0 {
		t.Error("PCMs kept after BlueALSA stopped")
	}
	// Signals for PCMs that are not A2DP sinks are ignored.
	s.pcmProps("/org/bluealsa/x", map[string]dbus.Variant{"Transport": dbus.MakeVariant("HFP-AG"),
		"Mode": dbus.MakeVariant("sink"), "Running": dbus.MakeVariant(true)}, true)
	settle(t, s)
	if len(s.pcms) != 0 || bus.count() != 1 {
		t.Error("non-sink PCM tracked")
	}
}

// The sender moves while our Set is on its way: BlueALSA ends on our value, the card on
// the sender's. The card's value is sent again, so both agree.
func TestBTVolCrossing(t *testing.T) {
	s, card, _ := newTestSync(10)
	cross := &crossBus{s: s, step: btVol{100, false}}
	s.bus = cross
	s.pcmProps(testPCM, pcmAdded(true, 0x0b0b, 2), true)
	settle(t, s)
	card.external(30, true) // web UI; the sender steps to 100 before our Set's echo
	settle(t, s)
	if card.raw() != rawFor(100) {
		t.Fatalf("card raw %d, want the sender's %d", card.raw(), rawFor(100))
	}
	last := cross.sets[len(cross.sets)-1]
	if got, want := unpackBTVol(last, 2), (btVol{100, false}); got != want {
		t.Errorf("BlueALSA left at %v, card at %v: sets %#04x", got, want, cross.sets)
	}
}

// crossBus delivers one sender step between the first card Set and its echo; then the
// writer runs, unless noWrite.
type crossBus struct {
	s       *btVolSyncer
	step    btVol
	sets    []uint16
	noWrite bool
}

func (b *crossBus) setVolume(ctx context.Context, pcm dbus.ObjectPath, packed uint16) error {
	b.sets = append(b.sets, packed)
	if len(b.sets) == 2 {
		b.s.pcmProps(pcm, volSignal(b.step.v, b.step.muted), false)
		if !b.noWrite {
			b.s.writeOnce()
		}
	}
	b.s.pcmProps(pcm, map[string]dbus.Variant{"Volume": dbus.MakeVariant(packed)}, false)
	return nil
}

// The pusher may run before the writer (on the Pi's single core the goroutine readied last
// often runs first). A push or resync must then wait for the pending Bluetooth volume,
// and the card and the sender must end up agreeing, on the newer of the two changes.
func TestBTVolPusherFirst(t *testing.T) {
	// (a) As TestBTVolCrossing, but the writer has not run when the echo comes back.
	t.Run("crossing", func(t *testing.T) {
		s, card, _ := newTestSync(10)
		cross := &crossBus{s: s, step: btVol{100, false}, noWrite: true}
		s.bus = cross
		s.pcmProps(testPCM, pcmAdded(true, 0x0b0b, 2), true)
		settle(t, s)
		card.external(30, true) // web UI; the sender steps to 100 before our Set's echo
		s.pushOnce()
		settleUnordered(t, s)
		if card.raw() != rawFor(100) {
			t.Fatalf("card raw %d, want the sender's %d", card.raw(), rawFor(100))
		}
		if got := unpackBTVol(cross.sets[len(cross.sets)-1], 2); got != (btVol{100, false}) {
			t.Errorf("BlueALSA left at %v, card at 100: sets %#04x", got, cross.sets)
		}
	})
	// (b) The sender steps, then the web UI changes the card before the writer runs:
	// the web UI's newer value stays on the card and goes to the sender.
	t.Run("external after step", func(t *testing.T) {
		s, card, bus := newTestSync(10)
		s.pcmProps(testPCM, pcmAdded(true, 0x0b0b, 2), true)
		settle(t, s)
		s.pcmProps(testPCM, volSignal(100, false), false)
		card.external(30, true)
		s.pushOnce()
		settleUnordered(t, s)
		if card.raw() != 30 {
			t.Errorf("an older sender step overwrote the web UI: raw %d", card.raw())
		}
		if last := bus.sets[len(bus.sets)-1]; last != packBTVol(btVol{45, false}) {
			t.Errorf("sender not given the card's 45: sets %#04x", bus.sets)
		}
	})
	// (c) The sender steps while the pusher is reading the card for a change made just
	// before: the pusher backs off, the sender's newer value is written, nothing is sent.
	t.Run("step during push", func(t *testing.T) {
		s, card, bus := newTestSync(10)
		s.pcmProps(testPCM, pcmAdded(true, 0x0b0b, 2), true)
		settle(t, s)
		sets := bus.count()
		card.external(30, true)
		card.onRead = func() { s.pcmProps(testPCM, volSignal(100, false), false) }
		s.pushOnce()
		settleUnordered(t, s)
		if card.raw() != rawFor(100) {
			t.Errorf("card raw %d, want the sender's newer %d", card.raw(), rawFor(100))
		}
		if bus.count() != sets {
			t.Errorf("a card value older than the sender's step was sent: %#04x", bus.sets[sets:])
		}
	})
}

// settleUnordered is settle with the pusher first in each round.
func settleUnordered(t *testing.T, s *btVolSyncer) {
	t.Helper()
	for i := 0; ; i++ {
		p, w := s.pushOnce(), s.writeOnce()
		if !w && !p {
			if s.pushOnce() { // what the writer's kick would run
				continue
			}
			return
		}
		if i > 100 {
			t.Fatal("volume sync does not settle (loop)")
		}
	}
}
