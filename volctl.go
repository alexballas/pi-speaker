package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// volCache lets the web UI's status poll skip the amixer run: serve keeps the card's
// control device open and subscribed to events, and the kernel queues an event for every
// control change, whoever makes it (the web UI, AirPlay, a DLNA app, the phone over
// Bluetooth). The cached value is reused only while no event has arrived. Any error
// closes the device; that poll runs amixer and the next one tries to reopen it.
var volCache = ctlCache{fd: -1, open: openCtl, maxAge: 30 * time.Second}

type ctlCache struct {
	mu     sync.Mutex
	on     bool                           // set by serve; the CLI never caches
	open   func(card string) (int, error) // opens and subscribes; a pipe in tests
	maxAge time.Duration

	fd    int    // control device, -1 = closed
	key   string // card + "\x00" + control the fd and value belong to
	val   int
	valid bool
	at    time.Time
}

// get returns the cached volume for key if no control on the card changed since it was read.
// It (re)opens the control device as needed, so a later put can be trusted.
func (c *ctlCache) get(key string) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.on {
		return 0, false
	}
	if c.fd >= 0 && c.key != key {
		c.closeLocked()
	}
	if c.fd < 0 {
		card, _, _ := strings.Cut(key, "\x00")
		fd, err := c.open(card)
		if err != nil {
			return 0, false
		}
		c.fd, c.key = fd, key
	}
	n, err := drainEvents(c.fd)
	if err != nil {
		c.closeLocked() // card gone (ENODEV) or similar
		return 0, false
	}
	if n > 0 || time.Since(c.at) > c.maxAge {
		c.valid = false
	}
	return c.val, c.valid
}

// put stores a value read after get; events that arrive meanwhile invalidate it on the next get.
func (c *ctlCache) put(key string, v int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fd < 0 || c.key != key || v < 0 {
		return
	}
	c.val, c.valid, c.at = v, true, time.Now()
}

func (c *ctlCache) closeLocked() {
	syscall.Close(c.fd)
	c.fd, c.valid = -1, false
}

// drainEvents reads all pending events without blocking and returns how many there were.
func drainEvents(fd int) (int, error) {
	var buf [ctlEventSize * 16]byte
	n := 0
	for {
		r, err := syscall.Read(fd, buf[:])
		switch {
		case err == syscall.EAGAIN || err == syscall.EINTR:
			return n, nil
		case err != nil:
			return n, err
		case r <= 0:
			return n, errors.New("control device closed")
		}
		n += r / ctlEventSize
		if r < len(buf) {
			return n, nil
		}
	}
}

// SNDRV_CTL_IOCTL_SUBSCRIBE_EVENTS = _IOWR('U', 0x16, int)
const sndrvCtlIoctlSubscribeEvents = 3<<30 | 4<<16 | 'U'<<8 | 0x16

// openCtl opens /dev/snd/controlC<N> for the card id (via the /proc/asound/<id> link),
// non-blocking, and subscribes to its events.
func openCtl(card string) (int, error) {
	fd, err := openCtlDev(card, syscall.O_RDONLY|syscall.O_NONBLOCK)
	if err != nil {
		return -1, err
	}
	one := int32(1)
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), sndrvCtlIoctlSubscribeEvents, uintptr(unsafe.Pointer(&one))); e != 0 {
		syscall.Close(fd)
		return -1, e
	}
	return fd, nil
}

// ctlCardNumber resolves a card id ("Device") to its number via /proc/asound/<id>.
func ctlCardNumber(card string) (string, error) {
	link, err := os.Readlink(procRoot + "/asound/" + card)
	if err != nil || !strings.HasPrefix(link, "card") {
		return "", fmt.Errorf("unknown card %q", card)
	}
	return strings.TrimPrefix(link, "card"), nil
}

// openCtlDev opens the card's control device with the given flags.
func openCtlDev(card string, flags int) (int, error) {
	n, err := ctlCardNumber(card)
	if err != nil {
		return -1, err
	}
	return syscall.Open("/dev/snd/controlC"+n, flags|syscall.O_CLOEXEC, 0)
}

// ctlEventSize is sizeof(struct snd_ctl_event): int type, then a union of 60 bytes and
// struct { unsigned int mask; struct snd_ctl_elem_id id; } (68 bytes).
const ctlEventSize = 72
