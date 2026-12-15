package main

import (
	"errors"
	"math"
)

// dB <-> raw volume conversion for ALSA controls, ported line for line from alsa-lib
// 1.2.14 src/control/tlv.c (snd_tlv_parse_dB_info, snd_tlv_get_dB_range,
// snd_tlv_convert_to_dB, snd_tlv_convert_from_dB), which is what the simple mixer API
// (snd_mixer_selem_set_playback_dB_all & co., used by bluealsa-aplay) runs underneath.
// Keeping its exact rounding is what keeps every Bluetooth volume step on the same card
// step as before. dB values are in 0.01 dB, as in alsa-lib.
//
// C's long is 32 bits on the Pi; int64 here gives the same results for every value a
// real control can produce (alsa-lib's own products stay far below 2^31).

const (
	tlvContainer   = 0
	tlvDBScale     = 1
	tlvDBLinear    = 2
	tlvDBRange     = 3
	tlvDBMinMax    = 4
	tlvDBMinMaxMut = 5

	tlvDBGainMute = -9999999 // SND_CTL_TLV_DB_GAIN_MUTE

	tlvMaxRangeSize = 256 // MAX_TLV_RANGE_SIZE (bytes)
)

var errTLV = errors.New("invalid dB TLV")

// tlvAt reads word i, 0 past the end: C would read whatever follows in its 4 KiB buffer,
// a malformed TLV must not crash us.
func tlvAt(tlv []uint32, i int) uint32 {
	if i < 0 || i >= len(tlv) {
		return 0
	}
	return tlv[i]
}

// int_index(size): bytes to whole ints, rounded up.
func intIndex(size uint32) int { return int((size + 3) / 4) }

// tlvParseDBInfo finds the dB information in a TLV stream of size bytes and returns it
// (type, length and payload). It mirrors snd_tlv_parse_dB_info:
//
//	if (tlv_size < MIN_TLV_STREAM_LEN) return -EINVAL;
//	type = tlv[TYPE]; size = tlv[LEN]; tlv_size -= 2 * sizeof(int);
//	if (size > tlv_size) return -EINVAL;
//	CONTAINER: walk the items, return the first one found;
//	DB_SCALE/MINMAX/MINMAX_MUTE/LINEAR/RANGE: minsize = RANGE ? 4 ints : 2 ints;
//	    size < minsize or size > 256 -> -EINVAL; else found.
func tlvParseDBInfo(tlv []uint32, size int) ([]uint32, error) {
	if size < 8 || len(tlv) < 2 {
		return nil, errTLV
	}
	typ, n := tlv[0], tlv[1]
	size -= 8
	if int64(n) > int64(size) {
		return nil, errTLV
	}
	switch typ {
	case tlvContainer:
		left := intIndex(n) * 4
		rest := tlv[2:]
		for left > 0 {
			db, err := tlvParseDBInfo(rest, left)
			if err == nil {
				return db, nil
			}
			if err != errNoDB {
				return nil, err
			}
			l := intIndex(tlvAt(rest, 1)) + 2
			left -= l * 4
			if l > len(rest) {
				return nil, errNoDB
			}
			rest = rest[l:]
		}
	case tlvDBScale, tlvDBMinMax, tlvDBMinMaxMut, tlvDBLinear, tlvDBRange:
		minsize := uint32(8)
		if typ == tlvDBRange {
			minsize = 16
		}
		if n < minsize || n > tlvMaxRangeSize {
			return nil, errTLV
		}
		end := 2 + intIndex(n)
		if end > len(tlv) {
			return nil, errTLV
		}
		return tlv[:end], nil
	}
	return nil, errNoDB
}

var errNoDB = errors.New("no dB information")

// tlvGetDBRange mirrors snd_tlv_get_dB_range.
func tlvGetDBRange(tlv []uint32, rangemin, rangemax int64) (min, max int64, err error) {
	switch tlvAt(tlv, 0) {
	case tlvDBRange:
		// len = int_index(tlv[LEN]); pos = 2;
		// while (pos + 4 <= len) {
		//	submin = (int)tlv[pos]; submax = (int)tlv[pos + 1];
		//	if (rangemax < submax) submax = rangemax;
		//	get_dB_range(tlv + pos + 2, submin, submax, &rmin, &rmax);
		//	first item sets min/max, later ones widen them;
		//	if (rangemax == submax) return 0;
		//	pos += int_index(tlv[pos + 3]) + 4;
		// }
		l := intIndex(tlvAt(tlv, 1))
		if l > tlvMaxRangeSize {
			return 0, 0, errTLV
		}
		for pos := 2; pos+4 <= l; pos += intIndex(tlvAt(tlv, pos+3)) + 4 {
			submin := int64(int32(tlvAt(tlv, pos)))
			submax := int64(int32(tlvAt(tlv, pos+1)))
			if rangemax < submax {
				submax = rangemax
			}
			rmin, rmax, err := tlvGetDBRange(tlv[pos+2:], submin, submax)
			if err != nil {
				return min, max, err
			}
			if pos > 2 {
				if rmin < min {
					min = rmin
				}
				if rmax > max {
					max = rmax
				}
			} else {
				min, max = rmin, rmax
			}
			if rangemax == submax {
				return min, max, nil
			}
		}
		return min, max, nil
	case tlvDBScale:
		ms := tlvAt(tlv, 3)
		if ms&0x10000 != 0 {
			min = tlvDBGainMute
		} else {
			min = int64(int32(tlvAt(tlv, 2)))
		}
		step := int64(ms & 0xffff)
		max = int64(int32(tlvAt(tlv, 2))) + step*(rangemax-rangemin)
		return min, max, nil
	case tlvDBMinMax, tlvDBLinear:
		return int64(int32(tlvAt(tlv, 2))), int64(int32(tlvAt(tlv, 3))), nil
	case tlvDBMinMaxMut:
		return tlvDBGainMute, int64(int32(tlvAt(tlv, 3))), nil
	}
	return 0, 0, errTLV
}

// tlvConvertToDB mirrors snd_tlv_convert_to_dB: raw volume -> dB.
func tlvConvertToDB(tlv []uint32, rangemin, rangemax, volume int64) (int64, error) {
	typ := tlvAt(tlv, 0)
	switch typ {
	case tlvDBRange:
		l := intIndex(tlvAt(tlv, 1))
		if l > tlvMaxRangeSize {
			return 0, errTLV
		}
		for pos := 2; pos+4 <= l; pos += intIndex(tlvAt(tlv, pos+3)) + 4 {
			rmin := int64(int32(tlvAt(tlv, pos)))
			rmax := int64(int32(tlvAt(tlv, pos+1)))
			if volume >= rmin && volume <= rmax {
				return tlvConvertToDB(tlv[pos+2:], rmin, rmax, volume)
			}
		}
		return 0, errTLV
	case tlvDBScale:
		// mute && volume <= rangemin ? MUTE : (volume - rangemin) * step + min
		min := int64(int32(tlvAt(tlv, 2)))
		step := int64(tlvAt(tlv, 3) & 0xffff)
		mute := (tlvAt(tlv, 3)>>16)&1 != 0
		if mute && volume <= rangemin {
			return tlvDBGainMute, nil
		}
		return (volume-rangemin)*step + min, nil
	case tlvDBMinMax, tlvDBMinMaxMut:
		mindb := int64(int32(tlvAt(tlv, 2)))
		maxdb := int64(int32(tlvAt(tlv, 3)))
		switch {
		case volume <= rangemin || rangemax <= rangemin:
			if typ == tlvDBMinMaxMut {
				return tlvDBGainMute, nil
			}
			return mindb, nil
		case volume >= rangemax:
			return maxdb, nil
		}
		return (maxdb-mindb)*(volume-rangemin)/(rangemax-rangemin) + mindb, nil
	case tlvDBLinear:
		mindb := int64(int32(tlvAt(tlv, 2)))
		maxdb := int64(int32(tlvAt(tlv, 3)))
		switch {
		case volume <= rangemin || rangemax <= rangemin:
			return mindb, nil
		case volume >= rangemax:
			return maxdb, nil
		}
		val := float64(volume-rangemin) / float64(rangemax-rangemin)
		if mindb <= tlvDBGainMute {
			return int64(100.0*20.0*log10(val)) + maxdb, nil
		}
		lmin := math.Pow(10.0, float64(mindb)/2000.0)
		lmax := math.Pow(10.0, float64(maxdb)/2000.0)
		val = (lmax-lmin)*val + lmin
		return int64(100.0 * 20.0 * log10(val)), nil
	}
	return 0, errTLV
}

// tlvConvertFromDB mirrors snd_tlv_convert_from_dB: dB -> raw volume. xdir > 0 rounds up,
// < 0 down, 0 to the nearest step (what bluealsa-aplay uses).
func tlvConvertFromDB(tlv []uint32, rangemin, rangemax, dbGain int64, xdir int) (int64, error) {
	typ := tlvAt(tlv, 0)
	switch typ {
	case tlvDBRange:
		// if (len < 6 || len > MAX_TLV_RANGE_SIZE) return -EINVAL;
		// pos = 2; prev_submax = 0;
		// while (pos + 4 <= len) {
		//	submin, submax (clamped to rangemax) as in get_dB_range;
		//	if (!get_dB_range(sub, submin, submax, &dbmin, &dbmax) &&
		//	    db_gain >= dbmin && db_gain <= dbmax)
		//		return convert_from_dB(sub, submin, submax, db_gain, value, xdir);
		//	else if (db_gain < dbmin) {
		//		*value = xdir > 0 || pos == 2 ? submin : prev_submax; return 0;
		//	}
		//	prev_submax = submax;
		//	if (rangemax == submax) break;
		//	pos += int_index(tlv[pos + 3]) + 4;
		// }
		// *value = prev_submax;
		l := intIndex(tlvAt(tlv, 1))
		if l < 6 || l > tlvMaxRangeSize {
			return 0, errTLV
		}
		var dbmin, dbmax, prevSubmax int64 // dbmin/dbmax keep their value when get fails, as in C
		for pos := 2; pos+4 <= l; pos += intIndex(tlvAt(tlv, pos+3)) + 4 {
			submin := int64(int32(tlvAt(tlv, pos)))
			submax := int64(int32(tlvAt(tlv, pos+1)))
			if rangemax < submax {
				submax = rangemax
			}
			mn, mx, err := tlvGetDBRange(tlv[pos+2:], submin, submax)
			if err == nil {
				dbmin, dbmax = mn, mx
			}
			if err == nil && dbGain >= dbmin && dbGain <= dbmax {
				return tlvConvertFromDB(tlv[pos+2:], submin, submax, dbGain, xdir)
			} else if dbGain < dbmin {
				if xdir > 0 || pos == 2 {
					return submin, nil
				}
				return prevSubmax, nil
			}
			prevSubmax = submax
			if rangemax == submax {
				break
			}
		}
		return prevSubmax, nil
	case tlvDBScale:
		min := int64(int32(tlvAt(tlv, 2)))
		step := int64(tlvAt(tlv, 3) & 0xffff)
		mute := tlvAt(tlv, 3)&0x10000 != 0
		max := min + int64(int32(step*(rangemax-rangemin)))
		return fromDBLinearSteps(dbGain, min, max, rangemin, rangemax, xdir, mute), nil
	case tlvDBMinMax, tlvDBMinMaxMut:
		min := int64(int32(tlvAt(tlv, 2)))
		max := int64(int32(tlvAt(tlv, 3)))
		return fromDBLinearSteps(dbGain, min, max, rangemin, rangemax, xdir, typ == tlvDBMinMaxMut), nil
	case tlvDBLinear:
		min := int64(int32(tlvAt(tlv, 2)))
		max := int64(int32(tlvAt(tlv, 3)))
		switch {
		case dbGain <= min:
			return rangemin, nil
		case dbGain >= max:
			return rangemax, nil
		}
		vmin := 0.0
		if min > tlvDBGainMute {
			vmin = math.Pow(10.0, float64(min)/2000.0)
		}
		vmax := 1.0
		if max != 0 {
			vmax = math.Pow(10.0, float64(max)/2000.0)
		}
		v := math.Pow(10.0, float64(dbGain)/2000.0)
		v = (v - vmin) * float64(rangemax-rangemin) / (vmax - vmin)
		if xdir > 0 {
			v = math.Ceil(v)
		} else if xdir == 0 {
			v = math.RoundToEven(v) // lrint in the default rounding mode
		}
		return int64(v) + rangemin, nil
	}
	return 0, errTLV
}

// fromDBLinearSteps is the shared body of DB_SCALE and DB_MINMAX(_MUTE):
//
//	if (db_gain <= min)
//		*value = db_gain > MUTE && xdir > 0 && mute ? rangemin + 1 : rangemin;
//	else if (db_gain >= max) *value = rangemax;
//	else {
//		long v = (db_gain - min) * (rangemax - rangemin);
//		if (xdir > 0) v += (max - min) - 1;
//		else if (xdir == 0) v += ((max - min) + 1) / 2;
//		*value = v / (max - min) + rangemin;
//	}
func fromDBLinearSteps(dbGain, min, max, rangemin, rangemax int64, xdir int, mute bool) int64 {
	switch {
	case dbGain <= min:
		if dbGain > tlvDBGainMute && xdir > 0 && mute {
			return rangemin + 1
		}
		return rangemin
	case dbGain >= max:
		return rangemax
	}
	v := (dbGain - min) * (rangemax - rangemin)
	if xdir > 0 {
		v += (max - min) - 1
	} else if xdir == 0 {
		v += ((max - min) + 1) / 2
	}
	return v/(max-min) + rangemin
}

// log10 as glibc computes it (within its error, correctly rounded): Go's math.Log10 is
// Log2(x) * (Ln2/Ln10), which misses exact results such as log10(0.1) = -1 by an ulp, and
// the conversions truncate. Of the result and its two neighbours, take the one whose
// power of ten is closest to x.
func log10(x float64) float64 {
	y := math.Log10(x)
	if math.IsInf(y, 0) || math.IsNaN(y) {
		return y
	}
	best, berr := y, math.Abs(math.Pow(10, y)-x)
	for _, c := range []float64{math.Nextafter(y, math.Inf(-1)), math.Nextafter(y, math.Inf(1))} {
		if e := math.Abs(math.Pow(10, c) - x); e < berr {
			best, berr = c, e
		}
	}
	return best
}
