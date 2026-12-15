package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
	"unsafe"
)

// Native ALSA control access (/dev/snd/controlC<N>), so the Bluetooth volume sync needs
// no amixer run per step. Only what the simple mixer API does for a playback volume:
// ELEM_INFO, ELEM_READ, ELEM_WRITE and TLV_READ (layouts from <sound/asound.h>).

// struct snd_ctl_elem_id
type ctlElemID struct {
	Numid     uint32
	Iface     int32
	Device    uint32
	Subdevice uint32
	Name      [44]byte
	Index     uint32
}

// struct snd_ctl_elem_info. C long is Go int on Linux (32 bits on the Pi, 64 on a PC).
type ctlElemInfo struct {
	ID     ctlElemID
	Type   int32
	Access uint32
	Count  uint32
	Owner  int32
	Min    int // value.integer.min
	Max    int
	Step   int
	_      [128 - 3*unsafe.Sizeof(int(0))]byte // rest of the value union
	_      [64]byte
}

// struct snd_ctl_elem_value. The value union is 8-byte aligned (it holds long long),
// hence the padding after the indirect bit field.
type ctlElemValue struct {
	ID       ctlElemID
	Indirect uint32
	_        uint32
	Value    [128]int // value.integer.value (booleans too); the union's largest member
	_        [128]byte
}

const (
	ctlIfaceMixer  = 2 // SNDRV_CTL_ELEM_IFACE_MIXER
	ctlTypeBoolean = 1 // SNDRV_CTL_ELEM_TYPE_BOOLEAN
	ctlTypeInteger = 2 // SNDRV_CTL_ELEM_TYPE_INTEGER
	ctlAccessRead  = 1 << 0
	ctlAccessWrite = 1 << 1
	ctlAccessTLVRd = 1 << 4

	ctlEventElem      = 0 // SNDRV_CTL_EVENT_ELEM
	ctlEventMaskValue = 1 << 0
	ctlEventMaskInfo  = 1 << 1
	ctlEventMaskAdd   = 1 << 2
	ctlEventMaskTLV   = 1 << 3
	ctlEventMaskRm    = ^uint32(0)

	tlvBufWords = 1024 // alsa-lib reads TLVs into 4 KiB too
)

func iowr(nr, size uintptr) uintptr { return 3<<30 | size<<16 | 'U'<<8 | nr }

var (
	ioctlElemInfo  = iowr(0x11, unsafe.Sizeof(ctlElemInfo{}))
	ioctlElemRead  = iowr(0x12, unsafe.Sizeof(ctlElemValue{}))
	ioctlElemWrite = iowr(0x13, unsafe.Sizeof(ctlElemValue{}))
	ioctlTLVRead   = iowr(0x1a, 8) // struct snd_ctl_tlv: numid, length, then the data
)

func ioctlPtr(fd int, req uintptr, p unsafe.Pointer) error {
	for {
		_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(p))
		switch e {
		case 0:
			return nil
		case syscall.EINTR:
			continue
		}
		return e
	}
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

func ctlInfoByName(fd int, name string) (ctlElemInfo, error) {
	var info ctlElemInfo
	if len(name) >= len(info.ID.Name) {
		return info, syscall.ENOENT // no control can have this name
	}
	info.ID.Iface = ctlIfaceMixer
	copy(info.ID.Name[:], name)
	err := ioctlPtr(fd, ioctlElemInfo, unsafe.Pointer(&info))
	return info, err
}

func ctlRead(fd int, numid uint32, count int) ([]int64, error) {
	var v ctlElemValue
	v.ID.Numid = numid
	if err := ioctlPtr(fd, ioctlElemRead, unsafe.Pointer(&v)); err != nil {
		return nil, err
	}
	out := make([]int64, count)
	for i := range out {
		out[i] = int64(v.Value[i])
	}
	return out, nil
}

func ctlWrite(fd int, numid uint32, vals []int64) error {
	var v ctlElemValue
	v.ID.Numid = numid
	for i, x := range vals {
		v.Value[i] = int(x)
	}
	return ioctlPtr(fd, ioctlElemWrite, unsafe.Pointer(&v))
}

// ctlReadTLV returns the control's TLV data (type, length, payload...).
func ctlReadTLV(fd int, numid uint32) ([]uint32, error) {
	buf := make([]uint32, 2+tlvBufWords)
	buf[0], buf[1] = numid, tlvBufWords*4
	if err := ioctlPtr(fd, ioctlTLVRead, unsafe.Pointer(&buf[0])); err != nil {
		return nil, err
	}
	tlv := buf[2:]
	// alsa-lib: if (tlv[SNDRV_CTL_TLVO_LEN] + 2 * sizeof(unsigned int) > tlv_size) -EFAULT
	if int(tlv[1])+8 > tlvBufWords*4 {
		return nil, syscall.EFAULT
	}
	return tlv, nil
}

// mixerElem is a playback volume as alsa-lib's simple mixer ("none" abstraction) sees
// it: the volume control "NAME Playback Volume", else "NAME Volume", else "NAME" alone
// (integer), and the optional switch "NAME Playback Switch", else "NAME Switch", else
// "NAME" alone (boolean). Channels are the larger of the two value counts; a control with
// fewer values serves the extra channels from its value 0 (elem_read_volume: idx1 = 0).
type mixerElem struct {
	name     string
	volID    uint32
	volCount int
	min, max int64
	tlv      []uint32 // dB information (snd_tlv_parse_dB_info)
	maxDB    int64    // snd_mixer_selem_get_playback_dB_range's max
	swID     uint32   // 0: no switch
	swCount  int
	channels int
}

// mixerValue is what both controls hold.
type mixerValue struct {
	vol []int64
	sw  []bool // nil without a switch
}

func (v mixerValue) equal(o mixerValue) bool {
	return slices.Equal(v.vol, o.vol) && slices.Equal(v.sw, o.sw)
}

var errNoElem = errors.New("mixer control not found")

// lookupMixerElem resolves the simple element NAME on the card's control device.
func lookupMixerElem(fd int, name string) (*mixerElem, error) {
	e := &mixerElem{name: name}
	var vol ctlElemInfo
	found := false
	for _, n := range []string{name + " Playback Volume", name + " Volume", name} {
		info, err := ctlInfoByName(fd, n)
		if err == nil && info.Type == ctlTypeInteger {
			vol, found = info, true
			break
		}
		if err != nil && err != syscall.ENOENT {
			return nil, err
		}
	}
	if !found {
		return nil, errNoElem
	}
	if vol.Access&ctlAccessTLVRd == 0 || vol.Count == 0 || vol.Count > 32 {
		return nil, fmt.Errorf("%s: no dB information", name)
	}
	e.volID, e.volCount = vol.ID.Numid, int(vol.Count)
	e.min, e.max = int64(vol.Min), int64(vol.Max)
	tlv, err := ctlReadTLV(fd, e.volID)
	if err != nil {
		return nil, fmt.Errorf("%s: TLV: %w", name, err)
	}
	if e.tlv, err = tlvParseDBInfo(tlv, len(tlv)*4); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if _, e.maxDB, err = tlvGetDBRange(e.tlv, e.min, e.max); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	for _, n := range []string{name + " Playback Switch", name + " Switch", name} {
		info, err := ctlInfoByName(fd, n)
		if err == nil && info.Type == ctlTypeBoolean && info.Count > 0 && info.Count <= 32 {
			e.swID, e.swCount = info.ID.Numid, int(info.Count)
			break
		}
	}
	e.channels = max(e.volCount, e.swCount)
	return e, nil
}

func (e *mixerElem) read(fd int) (mixerValue, error) {
	var v mixerValue
	var err error
	if v.vol, err = ctlRead(fd, e.volID, e.volCount); err != nil {
		return v, err
	}
	if e.swID != 0 {
		raw, err := ctlRead(fd, e.swID, e.swCount)
		if err != nil {
			return v, err
		}
		v.sw = make([]bool, len(raw))
		for i, x := range raw {
			v.sw[i] = x != 0
		}
	}
	return v, nil
}

// write sets whichever of the two controls differ from cur.
func (e *mixerElem) write(fd int, cur, want mixerValue) error {
	if !slices.Equal(cur.vol, want.vol) {
		if err := ctlWrite(fd, e.volID, want.vol); err != nil {
			return err
		}
	}
	if e.swID != 0 && !slices.Equal(cur.sw, want.sw) {
		raw := make([]int64, len(want.sw))
		for i, on := range want.sw {
			if on {
				raw[i] = 1
			}
		}
		return ctlWrite(fd, e.swID, raw)
	}
	return nil
}

// chanDB is snd_mixer_selem_get_playback_dB for each channel.
func (e *mixerElem) chanDB(v mixerValue) ([]int64, error) {
	out := make([]int64, e.channels)
	for ch := range out {
		i := ch
		if i >= len(v.vol) {
			i = 0
		}
		db, err := tlvConvertToDB(e.tlv, e.min, e.max, v.vol[i])
		if err != nil {
			return nil, err
		}
		out[ch] = db
	}
	return out, nil
}

// switchOn is snd_mixer_selem_get_playback_switch for a channel (true without a switch).
func (e *mixerElem) switchOn(v mixerValue, ch int) bool {
	if e.swID == 0 || len(v.sw) == 0 {
		return true
	}
	if ch >= len(v.sw) {
		ch = 0
	}
	return v.sw[ch]
}

// ctlEventSize is sizeof(struct snd_ctl_event): int type, then a union of 60 bytes and
// struct { unsigned int mask; struct snd_ctl_elem_id id; } (68 bytes).
const ctlEventSize = 72

// ctlEvent is one element event: what changed (mask) on which control (numid).
type ctlEvent struct {
	mask  uint32
	numid uint32
}

func parseCtlEvents(b []byte) []ctlEvent {
	var out []ctlEvent
	for ; len(b) >= ctlEventSize; b = b[ctlEventSize:] {
		if int32(binary.NativeEndian.Uint32(b)) != ctlEventElem {
			continue
		}
		out = append(out, ctlEvent{
			mask:  binary.NativeEndian.Uint32(b[4:]),
			numid: binary.NativeEndian.Uint32(b[8:]), // id.numid
		})
	}
	return out
}
