package main

import (
	"bufio"
	"compress/gzip"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

// The kernel's structure sizes, which are also encoded in the ioctl numbers.
func TestCtlLayout(t *testing.T) {
	long := unsafe.Sizeof(int(0))
	wantValue := uintptr(712) // 32-bit: id 64, indirect + pad 8, 128 longs 512, reserved 128
	if long == 8 {
		wantValue = 1224 // 64-bit: the union is 128 longs, 1024 bytes
	}
	if got := unsafe.Sizeof(ctlElemValue{}); got != wantValue {
		t.Errorf("sizeof(snd_ctl_elem_value) = %d, want %d", got, wantValue)
	}
	if got := unsafe.Offsetof(ctlElemValue{}.Value); got != 72 {
		t.Errorf("offsetof(value) = %d, want 72", got)
	}
	if got := unsafe.Sizeof(ctlElemInfo{}); got != 272 {
		t.Errorf("sizeof(snd_ctl_elem_info) = %d, want 272", got)
	}
	if got := unsafe.Offsetof(ctlElemInfo{}.Min); got != 80 {
		t.Errorf("offsetof(info.value) = %d, want 80", got)
	}
	if got := unsafe.Sizeof(ctlElemID{}); got != 64 {
		t.Errorf("sizeof(snd_ctl_elem_id) = %d, want 64", got)
	}
	// From <sound/asound.h> as compiled for each architecture.
	wantRead := uintptr(0xc2c85512)
	if long == 8 {
		wantRead = 0xc4c85512
	}
	for _, c := range []struct {
		name      string
		got, want uintptr
	}{
		{"ELEM_INFO", ioctlElemInfo, 0xc1105511},
		{"ELEM_READ", ioctlElemRead, wantRead},
		{"ELEM_WRITE", ioctlElemWrite, wantRead + 1},
		{"TLV_READ", ioctlTLVRead, 0xc008551a},
		{"SUBSCRIBE_EVENTS", sndrvCtlIoctlSubscribeEvents, 0xc0045516},
	} {
		if c.got != c.want {
			t.Errorf("SNDRV_CTL_IOCTL_%s = %#x, want %#x", c.name, c.got, c.want)
		}
	}
}

func TestParseCtlEvents(t *testing.T) {
	b := make([]byte, 3*ctlEventSize+5)
	put := func(i int, typ int32, mask, numid uint32) {
		o := i * ctlEventSize
		*(*int32)(unsafe.Pointer(&b[o])) = typ
		*(*uint32)(unsafe.Pointer(&b[o+4])) = mask
		*(*uint32)(unsafe.Pointer(&b[o+8])) = numid
	}
	put(0, 0, ctlEventMaskValue, 8)
	put(1, 7, ctlEventMaskValue, 9) // not an element event
	put(2, 0, ctlEventMaskRm, 12)
	got := parseCtlEvents(b)
	want := []ctlEvent{{ctlEventMaskValue, 8}, {ctlEventMaskRm, 12}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("parseCtlEvents = %v, want %v", got, want)
	}
}

var (
	speakerTLV    = []uint32{tlvDBMinMax, 8, u32(-4500), 0}           // the Pi's USB card, 0..45
	softmasterTLV = []uint32{tlvDBScale, 8, u32(-5100), 20}           // asound.conf's softvol, 0..255
	scaleMuteTLV  = []uint32{tlvDBScale, 8, u32(-6000), 0x10000 | 60} // with mute, 0..100
)

func u32(i int32) uint32 { return uint32(i) }

// A few values worked out by hand from alsa-lib's formulas, as documentation; the
// golden file below checks everything against alsa-lib itself.
func TestTLVByHand(t *testing.T) {
	for _, c := range []struct {
		tlv         []uint32
		rmin, rmax  int64
		db          int64
		dir         int
		want        int64
		explanation string
	}{
		// DB_MINMAX: v = ((db - min) * (rmax - rmin) + (max - min + 1) / 2) / (max - min)
		{speakerTLV, 0, 45, -3500, 0, 10, "(1000*45 + 2250) / 4500 = 10.5 -> 10"},
		{speakerTLV, 0, 45, -3450, 0, 11, "(1050*45 + 2250) / 4500 = 11"},
		{speakerTLV, 0, 45, -3501, 0, 10, "(999*45 + 2250) / 4500 = 10.49 -> 10"},
		{speakerTLV, 0, 45, -4600, 0, 0, "below min: rangemin"},
		{speakerTLV, 0, 45, 50, 0, 45, "above max: rangemax"},
		{speakerTLV, 0, 45, -3499, 1, 11, "round up: (1001*45 + 4499) / 4500"},
		{speakerTLV, 0, 45, -3499, -1, 10, "round down: 45045 / 4500"},
		// DB_SCALE with mute: at or below min, +1 only when rounding up and not MUTE itself
		{scaleMuteTLV, 0, 100, -6000, 1, 1, "<= min, xdir > 0, mute: rangemin + 1"},
		{scaleMuteTLV, 0, 100, tlvDBGainMute, 1, 0, "MUTE itself: rangemin"},
		{scaleMuteTLV, 0, 100, -6000, 0, 0, "<= min, nearest: rangemin"},
		{softmasterTLV, 0, 255, -2000, 0, 155, "(3100*255 + 2550) / 5100 = 155.5 -> 155"},
	} {
		got, err := tlvConvertFromDB(c.tlv, c.rmin, c.rmax, c.db, c.dir)
		if err != nil || got != c.want {
			t.Errorf("from_dB(%v, %d, dir %d) = %d, %v; want %d (%s)", c.tlv, c.db, c.dir, got, err, c.want, c.explanation)
		}
	}
	if db, _ := tlvConvertToDB(scaleMuteTLV, 0, 100, 0); db != tlvDBGainMute {
		t.Errorf("to_dB(mute scale, 0) = %d, want MUTE", db)
	}
	if db, _ := tlvConvertToDB(speakerTLV, 0, 45, 10); db != -3500 {
		t.Errorf("to_dB(speaker, 10) = %d, want -3500", db)
	}
}

// TestTLVGolden compares every conversion with alsa-lib's own output and bluealsa-aplay's
// formulas (testdata/tlvref.c, run against libasound).
func TestTLVGolden(t *testing.T) {
	f, err := os.Open("testdata/tlv_golden.txt.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var (
		name       string
		rmin, rmax int64
		buf        []uint32
		db         []uint32
		maxDB      int64
		lines      int
	)
	num := func(s string) int64 {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			t.Fatalf("golden: %q: %v", s, err)
		}
		return n
	}
	sc := bufio.NewScanner(zr)
	for sc.Scan() {
		lines++
		fl := strings.Fields(sc.Text())
		switch fl[0] {
		case "case":
			name, rmin, rmax = fl[1], num(fl[2]), num(fl[3])
			buf = make([]uint32, tlvBufWords)
			for i, s := range fl[4:] {
				buf[i] = uint32(int32(num(s)))
			}
		case "parse":
			size, off := num(fl[1]), num(fl[2])
			var err error
			db, err = tlvParseDBInfo(buf, len(buf)*4)
			if size < 0 {
				if err == nil {
					t.Errorf("%s: parse succeeded, alsa-lib failed", name)
				}
				continue
			}
			if err != nil || int64(len(db)*4) != size || &db[0] != &buf[off] {
				t.Fatalf("%s: parse = %d words, %v; want %d bytes at %d", name, len(db), err, size, off)
			}
		case "range":
			mn, mx, err := tlvGetDBRange(db, rmin, rmax)
			if (err != nil) != (num(fl[1]) != 0) || mn != num(fl[2]) || mx != num(fl[3]) {
				t.Errorf("%s: dB range = %d..%d, %v; want %s", name, mn, mx, err, fl[1:])
			}
			maxDB = mx
		case "todb":
			r := num(fl[1])
			g, err := tlvConvertToDB(db, rmin, rmax, r)
			if (err != nil) != (num(fl[2]) != 0) || (err == nil && g != num(fl[3])) {
				t.Errorf("%s: to_dB(%d) = %d, %v; want %s", name, r, g, err, fl[2:])
			}
		case "fromdb":
			g, dir := num(fl[1]), int(num(fl[2]))
			v, err := tlvConvertFromDB(db, rmin, rmax, g, dir)
			if (err != nil) != (num(fl[3]) != 0) || (err == nil && v != num(fl[4])) {
				t.Errorf("%s: from_dB(%d, %d) = %d, %v; want %s", name, g, dir, v, err, fl[3:])
			}
		case "bt2raw":
			v := int(num(fl[1]))
			g := btLevelDB(v, maxDB)
			raw, err := tlvConvertFromDB(db, rmin, rmax, g, 0)
			if g != num(fl[2]) || err != nil || raw != num(fl[4]) {
				t.Errorf("%s: BT %d -> %d dB, raw %d, %v; want %s", name, v, g, raw, err, fl[2:])
			}
		case "raw2bt":
			r := num(fl[1])
			g, _ := tlvConvertToDB(db, rmin, rmax, r)
			if v := btVolFromDB([]int64{g, g}, maxDB); v != int(num(fl[2])) {
				t.Errorf("%s: raw %d (%d dB) -> BT %d, want %s", name, r, g, v, fl[2])
			}
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if lines < 10000 {
		t.Fatalf("golden file too short: %d lines", lines)
	}
}

// TestTLVMalformed: a broken TLV gives an error, never a panic.
func TestTLVMalformed(t *testing.T) {
	for _, tlv := range [][]uint32{
		nil,
		{tlvDBScale},
		{tlvDBScale, 4, 0},          // too short
		{tlvDBScale, 300, 0, 0},     // longer than the buffer / 256
		{tlvDBRange, 8, 0, 0},       // range below 4 ints
		{tlvContainer, 8, 99, 1000}, // item claims more than there is
		{tlvDBRange, 24, 0, 10, tlvDBRange, 200, 0, 0},
		{0x1234, 8, 0, 0},
	} {
		db, err := tlvParseDBInfo(tlv, len(tlv)*4)
		if err == nil {
			tlvGetDBRange(db, 0, 10)
			tlvConvertToDB(db, 0, 10, 5)
			tlvConvertFromDB(db, 0, 10, -100, 0)
		}
		// Conversions on raw (unparsed) data must not panic either.
		tlvGetDBRange(tlv, 0, 10)
		tlvConvertToDB(tlv, 0, 10, 5)
		tlvConvertFromDB(tlv, 0, 10, -100, 0)
	}
}

// TestALSAProbe reads a real control, read-only (ELEM_INFO, ELEM_READ, TLV_READ on a
// read-only descriptor), and prints its dB table. Run on the Pi:
//
//	GOARCH=arm GOARM=6 go test -c -o /tmp/alsaprobe . &&
//	SPEAKER_PROBE_CARD=Device SPEAKER_PROBE_NAME=Speaker /tmp/alsaprobe -test.run ALSAProbe -test.v
func TestALSAProbe(t *testing.T) {
	card, name := os.Getenv("SPEAKER_PROBE_CARD"), os.Getenv("SPEAKER_PROBE_NAME")
	if card == "" || name == "" {
		t.Skip("set SPEAKER_PROBE_CARD and SPEAKER_PROBE_NAME")
	}
	fd, err := openCtlDev(card, syscall.O_RDONLY)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	e, err := lookupMixerElem(fd, name)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: volume numid=%d values=%d range %d..%d tlv=%d max %d dB/100; switch numid=%d values=%d; channels %d",
		name, e.volID, e.volCount, e.min, e.max, signed(e.tlv), e.maxDB, e.swID, e.swCount, e.channels)
	cur, err := e.read(fd)
	if err != nil {
		t.Fatal(err)
	}
	dbs, _ := e.chanDB(cur)
	b, _ := cardVol(e, cur, false)
	t.Logf("now: raw %v dB %v switch %v -> BT volume %d muted %v", cur.vol, dbs, cur.sw, b.v, b.muted)
	for r := e.min; r <= e.max; r++ {
		g, err := tlvConvertToDB(e.tlv, e.min, e.max, r)
		v := btVolFromDB([]int64{g, g}, e.maxDB)
		t.Logf("raw %3d  %8.2f dB  %v  -> BT %3d", r, float64(g)/100, err, v)
	}
	for v := 0; v <= btVolMax; v++ {
		want := cardTarget(e, mixerValue{vol: make([]int64, e.volCount), sw: make([]bool, e.swCount)}, btVol{v: v})
		t.Logf("BT %3d -> %6d dB/100 -> raw %v", v, btLevelDB(v, e.maxDB), want.vol)
	}
}

func signed(tlv []uint32) []int32 {
	out := make([]int32, len(tlv))
	for i, x := range tlv {
		out[i] = int32(x)
	}
	return out
}
