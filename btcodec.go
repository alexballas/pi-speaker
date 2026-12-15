package main

import (
	"context"
	"errors"
	"log"
	"os"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

// 44.1 kHz for Bluetooth senders that chose 48 kHz.
//
// --a2dp-force-audio-cd only applies when the Pi starts the connection; a sender that
// starts it (a PipeWire laptop) picks 48 kHz, and bluealsa-aplay then resamples it with
// ALSA's linear converter (dull above 10 kHz, aliasing) for the 44.1 kHz dmix, and every
// stage handles 9% more samples. So when such a stream appears, ask the sender once to
// switch: the same SBC settings (bitpool too) with only the rate changed. The switch
// recreates the stream: one gap of ~1 s, before or at the start of playback.
//
// A device that refuses, that comes back at 48 kHz, or that drops the connection right
// after the switch is not asked again while the agent runs. Off unless
// SPEAKER_BT_PREFER_44K=1 (speaker-bt-agent.service): from a PipeWire laptop it measured
// ~20 ms more end-to-end latency, since the laptop then resamples and buffers instead.
var (
	btPrefer44k = os.Getenv("SPEAKER_BT_PREFER_44K") == "1"
	bt44k       = struct {
		sync.Mutex
		asked map[dbus.ObjectPath]time.Time // device -> when it switched; zero: never again
	}{asked: map[dbus.ObjectPath]time.Time{}}
)

// prefer44k is called for each new BlueALSA PCM; it never blocks the caller.
func prefer44k(conn *dbus.Conn, pcm dbus.ObjectPath, props map[string]dbus.Variant) {
	dev, _ := props["Device"].Value().(dbus.ObjectPath)
	codec, _ := props["Codec"].Value().(string)
	rate, _ := props["Sampling"].Value().(uint32)
	if !isBTSink(props) || codec != "SBC" || rate == 44100 || dev == "" {
		return
	}
	bt44k.Lock()
	when, seen := bt44k.asked[dev]
	bt44k.asked[dev] = time.Time{} // in flight; stays unless the switch sticks
	bt44k.Unlock()
	switch {
	case seen && when.IsZero(): // refused before, or being asked right now
		return
	case seen && time.Since(when) < time.Minute: // a new connection is fine, this is not
		log.Printf("bt: %s went back to %d Hz; not asking again", dev, rate)
		return
	}
	go func() {
		// Right after a connection the request often fails for passing reasons (BlueZ has
		// not listed the sender's codecs yet: "SEP codec not available"; the link is busy:
		// "Input/output error"), so retry a few times while the stream is still there at
		// the other rate. A real answer (the sender comes back at 48 kHz, or drops the
		// connection) is final.
		err := selectSBC44k(conn, pcm)
		for _, wait := range []time.Duration{2 * time.Second, 4 * time.Second} {
			if err == nil || !btPCMAt(conn, pcm, rate) {
				break
			}
			log.Printf("bt: %s: switch to 44.1 kHz failed (%v), retrying", dev, err)
			time.Sleep(wait)
			if !btPCMAt(conn, pcm, rate) {
				break
			}
			err = selectSBC44k(conn, pcm)
		}
		if err == nil {
			// The sender recreates the stream; check it is there, at 44.1 kHz.
			time.Sleep(10 * time.Second)
			err = errors.New("disconnected")
			for _, p := range btPCMs(conn) {
				if d, _ := p["Device"].Value().(dbus.ObjectPath); d == dev {
					if r, _ := p["Sampling"].Value().(uint32); r == 44100 {
						err = nil
					} else {
						err = errors.New("came back at 48 kHz")
					}
				}
			}
		}
		if err != nil {
			log.Printf("bt: %s stays at %d Hz: %v", dev, rate, err)
			return
		}
		bt44k.Lock()
		bt44k.asked[dev] = time.Now()
		bt44k.Unlock()
		log.Printf("bt: %s switched from %d Hz to 44100 Hz", dev, rate)
	}()
}

// btPCMAt reports whether the PCM still exists and still runs at rate.
func btPCMAt(conn *dbus.Conn, pcm dbus.ObjectPath, rate uint32) bool {
	p, ok := btPCMs(conn)[pcm]
	if !ok {
		return false
	}
	r, _ := p["Sampling"].Value().(uint32)
	return r == rate
}

// selectSBC44k asks BlueALSA to reconfigure the stream with the current SBC configuration
// at 44.1 kHz.
func selectSBC44k(conn *dbus.Conn, pcm dbus.ObjectPath) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	o := conn.Object("org.bluealsa", pcm)
	var v dbus.Variant
	err := o.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0,
		"org.bluealsa.PCM1", "CodecConfiguration").Store(&v)
	if err != nil {
		return err
	}
	cfg, _ := v.Value().([]byte)
	if cfg, err = sbc44k(cfg); err != nil {
		return err
	}
	return o.CallWithContext(ctx, "org.bluealsa.PCM1.SelectCodec", 0, "SBC",
		map[string]dbus.Variant{"Configuration": dbus.MakeVariant(cfg)}).Err
}

// sbc44k rewrites an SBC configuration (A2DP spec: byte 0 = sampling frequency in the high
// nibble, channel mode in the low; then block length/subbands/allocation, min and max
// bitpool) to 44.1 kHz, keeping everything else.
func sbc44k(cfg []byte) ([]byte, error) {
	if len(cfg) != 4 {
		return nil, errors.New("unexpected SBC configuration")
	}
	out := append([]byte(nil), cfg...)
	out[0] = out[0]&0x0F | 0x20
	return out, nil
}
