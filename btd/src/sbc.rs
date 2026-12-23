//! SBC over RTP (A2DP): packet parsing, and decoding with libsbc.

use crate::resample::Frame;
use libc::{c_int, c_ulong, c_void, size_t, ssize_t};

#[repr(C)]
struct RawSbc {
    flags: c_ulong,
    frequency: u8,
    blocks: u8,
    subbands: u8,
    mode: u8,
    allocation: u8,
    bitpool: u8,
    endian: u8,
    priv_: *mut c_void,
    priv_alloc_base: *mut c_void,
}

#[link(name = "sbc")]
extern "C" {
    fn sbc_init(sbc: *mut RawSbc, flags: c_ulong) -> c_int;
    fn sbc_decode(sbc: *mut RawSbc, input: *const c_void, input_len: size_t, output: *mut c_void,
        output_len: size_t, written: *mut size_t) -> ssize_t;
    fn sbc_finish(sbc: *mut RawSbc);
}

pub struct Decoder(Box<RawSbc>);

impl Decoder {
    pub fn new() -> Decoder {
        // SAFETY: an all-zero sbc_t is what sbc_init expects; it allocates its own state.
        let mut raw: Box<RawSbc> = Box::new(unsafe { std::mem::zeroed() });
        let r = unsafe { sbc_init(&mut *raw, 0) };
        assert_eq!(r, 0, "sbc_init");
        Decoder(raw)
    }

    /// Decodes the SBC frames in `data`, appending to `out`. False if some were damaged.
    pub fn decode(&mut self, mut data: &[u8], out: &mut Vec<Frame>) -> bool {
        let mut pcm = [0i16; 16 * 8 * 2]; // the largest SBC frame
        while !data.is_empty() {
            let mut written: size_t = 0;
            // SAFETY: both buffers are passed with their true sizes in bytes.
            let n = unsafe {
                sbc_decode(&mut *self.0, data.as_ptr().cast(), data.len(), pcm.as_mut_ptr().cast(),
                    std::mem::size_of_val(&pcm), &mut written)
            };
            if n <= 0 {
                return false;
            }
            let pcm = &pcm[..written / 2];
            if self.0.mode == 0 {
                out.extend(pcm.iter().map(|&s| [s, s]));
            } else {
                out.extend(pcm.chunks_exact(2).map(|s| [s[0], s[1]]));
            }
            data = &data[(n as usize).min(data.len())..];
        }
        true
    }
}

impl Drop for Decoder {
    fn drop(&mut self) {
        // SAFETY: initialised in new, finished once.
        unsafe { sbc_finish(&mut *self.0) }
    }
}

/// The sequence number and SBC frames of an A2DP media packet.
pub fn parse_rtp(p: &[u8]) -> Option<(u16, &[u8])> {
    if p.len() < 13 || p[0] >> 6 != 2 {
        return None;
    }
    let seq = u16::from_be_bytes([p[2], p[3]]);
    let hdr = 12 + 4 * (p[0] & 0x0f) as usize;
    let payload = p.get(hdr..)?;
    // SBC media payload header: fragmented frames (0x80) are not used at these MTUs.
    let (&h, frames) = payload.split_first()?;
    (h & 0x80 == 0 && !frames.is_empty()).then_some((seq, frames))
}

/// Sampling rate in an SBC configuration (exactly one bit set).
pub fn config_rate(cfg: &[u8]) -> Option<u32> {
    match cfg.first()? >> 4 {
        8 => Some(16000),
        4 => Some(32000),
        2 => Some(44100),
        1 => Some(48000),
        _ => None,
    }
}

/// Picks a configuration from a sender's capabilities, for connections we start.
pub fn select_config(theirs: &[u8], ours: &[u8; 4]) -> Option<[u8; 4]> {
    let caps: [u8; 4] = theirs.try_into().ok()?;
    let (c0, c1) = (caps[0] & ours[0], caps[1] & ours[1]);
    // Preference: 44.1 kHz; joint stereo; 16 blocks, 8 subbands, loudness.
    let pick = |v: u8, order: &[u8]| order.iter().copied().find(|b| v & b != 0);
    Some([
        pick(c0, &[0x20, 0x10, 0x40, 0x80])? | pick(c0, &[0x01, 0x02, 0x04, 0x08])?,
        pick(c1, &[0x10, 0x20, 0x40, 0x80])? | pick(c1, &[0x04, 0x08])? | pick(c1, &[0x01, 0x02])?,
        caps[2].max(ours[2]),
        caps[3].min(53).max(caps[2]),
    ])
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn rtp() {
        let mut p = vec![0x80, 96, 0x12, 0x34, 0, 0, 0, 0, 0, 0, 0, 1, 2, 0x9c, 7];
        assert_eq!(parse_rtp(&p), Some((0x1234, &[0x9c, 7][..])));
        p[12] = 0x82; // fragmented
        assert_eq!(parse_rtp(&p), None);
        assert_eq!(parse_rtp(&p[..13]), None);
        assert_eq!(parse_rtp(&[0x8f; 20]), None); // CSRC list longer than the packet
        assert_eq!(parse_rtp(&[]), None);
    }

    #[test]
    fn configs() {
        assert_eq!(config_rate(&[0x11, 0x15, 2, 58]), Some(48000));
        assert_eq!(config_rate(&[0x21, 0x15, 2, 53]), Some(44100));
        assert_eq!(config_rate(&[0x31]), None);
        assert_eq!(config_rate(&[]), None);
        assert_eq!(select_config(&[0xff, 0xff, 2, 250], &[0xff, 0xff, 2, 250]), Some([0x21, 0x15, 2, 53]));
        assert_eq!(select_config(&[0x1f, 0xff, 2, 40], &[0xff, 0xff, 2, 250]), Some([0x11, 0x15, 2, 40]));
        assert_eq!(select_config(&[0x1f, 0xff, 2, 40], &[0x2f, 0xff, 2, 250]), None);
    }
}
