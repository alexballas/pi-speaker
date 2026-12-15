package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed index.html
var indexHTML []byte

// The UI polls every few seconds while open; once nobody has asked for anything for
// this long we exit and let systemd hold the socket, so idle cost is zero.
const idleExit = 3 * time.Minute

type Status struct {
	Config         Config    `json:"config"`
	Services       []Service `json:"services"`
	Playing        []string  `json:"playing"`
	Volume         int       `json:"volume"`
	Cards          []Card    `json:"cards"`
	Overlays       any       `json:"overlays"`
	Bluetooth      BTStatus  `json:"bluetooth"`
	RebootRequired bool      `json:"rebootRequired"`
	Boot           BootTimes `json:"boot"`
	UptimeSec      int64     `json:"uptimeSec"`
	TempC          float64   `json:"tempC"`
	Hostname       string    `json:"hostname"`
	Error          string    `json:"error,omitempty"`
}

type Service struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Unit   string `json:"unit"`
	Active string `json:"active"`
}

// The receivers' services shown in the UI.
var uiServices = []Service{
	{ID: "airplay", Label: "AirPlay", Unit: "shairport-sync.service"},
	{ID: "upnp", Label: "UPnP / DLNA", Unit: "upmpdcli.service"},
	{ID: "bluetooth", Label: "Bluetooth", Unit: "bluetooth.service"},
}

func status() Status {
	c, err := loadConfig()
	conn, _ := systemBus()
	s := Status{Config: c, Overlays: overlays, Bluetooth: BTStatus{Devices: []BTDevice{}}}
	if err != nil {
		s.Error = err.Error()
	}
	// The slow parts wait on other processes (amixer, systemd, bluetoothd), so they
	// overlap even on one core. Each writes only its own field.
	var wg sync.WaitGroup
	run := func(f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f()
		}()
	}
	run(func() { s.Playing = playingSources() })
	run(func() { s.Cards = soundCards() })
	run(func() { s.Volume = getVolume(c) })
	run(func() { s.Boot = bootTimes(conn) })
	run(func() {
		units := make([]string, len(uiServices))
		for i, sv := range uiServices {
			units[i] = sv.Unit
		}
		for i, a := range unitActiveStates(conn, units) {
			sv := uiServices[i]
			sv.Active = a
			s.Services = append(s.Services, sv)
		}
	})
	if c.Bluetooth {
		run(func() { s.Bluetooth = btc.get(func() BTStatus { return btStatus(conn) }) })
	}
	_, ferr := os.Stat(rebootFlag)
	s.RebootRequired = ferr == nil
	if up := strings.Fields(readTrim("/proc/uptime")); len(up) > 0 {
		f, _ := strconv.ParseFloat(up[0], 64)
		s.UptimeSec = int64(f)
	}
	if t, err := strconv.Atoi(readTrim("/sys/class/thermal/thermal_zone0/temp")); err == nil {
		s.TempC = float64(t) / 1000
	}
	s.Hostname, _ = os.Hostname()
	wg.Wait()
	return s
}

func listener() (net.Listener, error) {
	if os.Getenv("LISTEN_PID") == strconv.Itoa(os.Getpid()) && os.Getenv("LISTEN_FDS") != "" {
		return net.FileListener(os.NewFile(3, "systemd-socket"))
	}
	addr := os.Getenv("SPEAKERD_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	return net.Listen("tcp", addr)
}

func serve() error {
	ln, err := listener()
	if err != nil {
		return err
	}
	var last atomic.Int64
	last.Store(time.Now().Unix())

	// Caches that only the long-running server uses.
	conn, _ := systemBus()
	btc.watch(conn)
	volCache.mu.Lock()
	volCache.on = true
	volCache.mu.Unlock()
	// Warm them up while the browser parses the page, but only once the page is sent: on one
	// core, warming up at start delays the page itself.
	var warm sync.Once

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(indexHTML)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		warm.Do(func() { go status() })
	})
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, status())
	})
	mux.HandleFunc("POST /api/settings", func(w http.ResponseWriter, r *http.Request) {
		var c Config
		if !readJSON(w, r, &c) {
			return
		}
		if err := c.validate(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_, err := apply(c)
		btc.invalidate() // apply may have restarted bluetoothd or renamed the adapter
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, status())
	})
	mux.HandleFunc("POST /api/volume", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Volume int }
		if !readJSON(w, r, &req) {
			return
		}
		c, _ := loadConfig()
		v, err := setVolume(c, req.Volume)
		if err != nil {
			http.Error(w, "volume control unavailable", http.StatusConflict)
			return
		}
		writeJSON(w, map[string]int{"volume": v})
	})
	mux.HandleFunc("POST /api/bt/visible", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ On bool }
		if !readJSON(w, r, &req) {
			return
		}
		conn, err := systemBus()
		if err == nil {
			err = setVisible(conn, req.On)
			btc.invalidate()
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		writeJSON(w, status())
	})
	mux.HandleFunc("POST /api/bt/forget", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Path string }
		if !readJSON(w, r, &req) {
			return
		}
		conn, err := systemBus()
		if err == nil {
			err = btForget(conn, req.Path)
			btc.invalidate()
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, status())
	})
	mux.HandleFunc("POST /api/reboot", func(w http.ResponseWriter, r *http.Request) {
		if !readJSON(w, r, &struct{}{}) {
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
		go func() {
			time.Sleep(500 * time.Millisecond)
			exec.Command("systemctl", "reboot").Run()
		}()
	})

	srv := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			last.Store(time.Now().Unix())
			if r.Method == http.MethodPost && !sameOrigin(r) {
				http.Error(w, "cross-origin request refused", http.StatusForbidden)
				return
			}
			mux.ServeHTTP(w, r)
		}),
	}
	go func() {
		for range time.Tick(15 * time.Second) {
			if time.Since(time.Unix(last.Load(), 0)) > idleExit {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				srv.Shutdown(ctx)
				cancel()
				return
			}
		}
	}()
	if err := srv.Serve(ln); err != http.ErrServerClosed {
		return err
	}
	log.Print("idle, exiting")
	return nil
}

// sameOrigin blocks drive-by requests from other sites: they cannot send a JSON
// content type without a CORS preflight, and browsers always send Origin on POST.
func sameOrigin(r *http.Request) bool {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		return false
	}
	o := r.Header.Get("Origin")
	if o == "" {
		return true // non-browser client (curl)
	}
	u, err := url.Parse(o)
	return err == nil && u.Host == r.Host
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(v); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}
