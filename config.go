package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strconv"
	"strings"
)

const configPath = "/etc/speaker/speaker.conf"

// Config is the single source of truth; everything else is generated from it.
type Config struct {
	Name      string `json:"name"`
	AirPlay   bool   `json:"airplay"`
	UPnP      bool   `json:"upnp"`
	Bluetooth bool   `json:"bluetooth"`
	Output    string `json:"output"`  // ALSA card id, e.g. "Device"; "" = discard audio
	Mixer     string `json:"mixer"`   // hardware volume control; "" = software volume
	Overlay   string `json:"overlay"` // I2S DAC dtoverlay; "" = none (USB audio)
}

// Overlays offered in the UI. Anything else is rejected.
var overlays = []struct{ ID, Label string }{
	{"", "None / USB audio"},
	{"hifiberry-dac", "HiFiBerry DAC, MiniAmp, Pimoroni pHAT DAC (PCM5102A)"},
	{"hifiberry-dacplus", "HiFiBerry DAC+ / DAC2 HD"},
	{"hifiberry-amp", "HiFiBerry Amp / Amp+"},
	{"hifiberry-digi", "HiFiBerry Digi (S/PDIF)"},
	{"iqaudio-dacplus", "IQaudIO / RPi DAC+, DigiAMP+"},
	{"justboom-dac", "JustBoom DAC / Amp"},
	{"allo-boss-dac-pcm512x-audio", "Allo Boss DAC"},
	{"max98357a", "MAX98357A I2S amplifier"},
	{"googlevoicehat-soundcard", "Google AIY Voice HAT"},
}

var (
	nameRe  = regexp.MustCompile(`^[\p{L}\p{N} ._'()+-]{1,40}$`)
	cardRe  = regexp.MustCompile(`^[A-Za-z0-9_]{0,32}$`)
	mixerRe = regexp.MustCompile(`^[A-Za-z0-9 _.-]{0,40}$`)
)

func defaultConfig() Config {
	return Config{Name: "Pi Speaker", AirPlay: true, UPnP: true, Bluetooth: true}
}

func (c *Config) validate() error {
	c.Name = strings.TrimSpace(c.Name)
	if !nameRe.MatchString(c.Name) {
		return errors.New("name: 1-40 letters, digits, spaces or . _ ' ( ) + -")
	}
	if !cardRe.MatchString(c.Output) {
		return errors.New("invalid output card id")
	}
	if !mixerRe.MatchString(c.Mixer) || c.Mixer == softvolName {
		return errors.New("invalid mixer control name")
	}
	for _, o := range overlays {
		if o.ID == c.Overlay {
			return nil
		}
	}
	return fmt.Errorf("unknown overlay %q", c.Overlay)
}

func loadConfig() (Config, error) {
	c := defaultConfig()
	b, err := os.ReadFile(configPath)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || strings.HasPrefix(k, "#") {
			continue
		}
		v = strings.TrimSpace(v)
		if u, err := strconv.Unquote(v); err == nil {
			v = u
		}
		on := v == "1" || v == "yes" || v == "true"
		switch strings.TrimSpace(k) {
		case "NAME":
			c.Name = v
		case "AIRPLAY":
			c.AirPlay = on
		case "UPNP":
			c.UPnP = on
		case "BLUETOOTH":
			c.Bluetooth = on
		case "OUTPUT":
			c.Output = v
		case "MIXER":
			c.Mixer = v
		case "DAC_OVERLAY":
			c.Overlay = v
		}
	}
	return c, c.validate()
}

func (c Config) marshal() string {
	b := func(v bool) string {
		if v {
			return "1"
		}
		return "0"
	}
	return fmt.Sprintf(`# Speaker settings. Edit here or in the web UI, then run: speakerd apply
NAME=%s
AIRPLAY=%s
UPNP=%s
BLUETOOTH=%s
# ALSA card id (see /proc/asound/cards); empty = discard audio
OUTPUT=%s
# Hardware volume control on that card; empty = software volume
MIXER=%s
# I2S DAC device-tree overlay; empty = none (USB audio). Needs a reboot.
DAC_OVERLAY=%s
`, strconv.Quote(c.Name), b(c.AirPlay), b(c.UPnP), b(c.Bluetooth),
		strconv.Quote(c.Output), strconv.Quote(c.Mixer), strconv.Quote(c.Overlay))
}
