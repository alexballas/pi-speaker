//! Stereo resampler with a continuously variable ratio: a windowed-sinc filter bank, using
//! the nearest of 512 phases. It converts 48 kHz streams to the mixer's 44.1 kHz and, by
//! running a fraction of a percent fast or slow, keeps the buffer at its target level
//! without ever dropping or repeating a sample.
//!
//! Integer arithmetic: the Zero W's ARMv6 has no vector unit, but multiplies and adds two
//! pairs of 16-bit values in one instruction.

const TAPS: usize = 32;
const PHASES: usize = 512;
/// Coefficients are Q14: the sums below then fit 32 bits for any 16-bit input.
const Q: u32 = 14;

pub type Frame = [i16; 2];

pub struct Resampler {
    /// PHASES + 1 filters of TAPS coefficients.
    bank: Vec<[i16; TAPS]>,
    left: Vec<i16>,
    right: Vec<i16>,
    /// Position of the next output frame in the history, in input frames (first tap).
    pos: usize,
    /// ...and its fraction, Q32; `step` is Q32 input frames per output frame.
    frac: u32,
    step: u64,
}

fn q32(v: f64) -> u64 {
    (v * 4294967296.0).round() as u64
}

fn bessel_i0(x: f64) -> f64 {
    let (mut sum, mut term) = (1.0, 1.0);
    for k in 1..40 {
        term *= (x / (2.0 * k as f64)).powi(2);
        sum += term;
    }
    sum
}

impl Resampler {
    pub fn new(rate_in: u32, rate_out: u32) -> Resampler {
        // Cutoff relative to the input rate: just below the lower of the two Nyquist rates.
        let fc = 0.5 * (rate_out as f64 / rate_in as f64).min(1.0) * 0.945;
        let beta = 6.0;
        let half = TAPS as f64 / 2.0;
        let bank = (0..=PHASES)
            .map(|p| {
                let mut h = [0f64; TAPS];
                for (i, h) in h.iter_mut().enumerate() {
                    let t = i as f64 - (half - 1.0) - p as f64 / PHASES as f64;
                    let sinc = if t.abs() < 1e-9 {
                        2.0 * fc
                    } else {
                        (2.0 * std::f64::consts::PI * fc * t).sin() / (std::f64::consts::PI * t)
                    };
                    let w = 1.0 - (t / half).powi(2);
                    *h = if w > 0.0 { sinc * bessel_i0(beta * w.sqrt()) / bessel_i0(beta) } else { 0.0 };
                }
                let sum: f64 = h.iter().sum();
                quantize(&h.map(|v| v / sum))
            })
            .collect();
        Resampler {
            bank,
            left: vec![0; TAPS - 1],
            right: vec![0; TAPS - 1],
            pos: 0,
            frac: 0,
            step: q32(rate_in as f64 / rate_out as f64),
        }
    }

    /// Input frames consumed per output frame.
    pub fn set_step(&mut self, step: f64) {
        self.step = q32(step);
    }

    pub fn push(&mut self, input: impl Iterator<Item = Frame>) {
        let n = self.pos.min(self.left.len());
        if n > 0 {
            self.left.drain(..n);
            self.right.drain(..n);
            self.pos -= n;
        }
        for [l, r] in input {
            self.left.push(l);
            self.right.push(r);
        }
    }

    /// Input frames `push` must add before `n` more output frames can be made.
    pub fn needed(&self, n: usize) -> usize {
        if n == 0 {
            return 0;
        }
        let last = self.pos + ((self.frac as u64 + self.step * (n as u64 - 1)) >> 32) as usize + TAPS;
        last.saturating_sub(self.left.len())
    }

    /// Appends up to `max` frames, as many as the input allows.
    pub fn pull(&mut self, out: &mut Vec<Frame>, max: usize) {
        const SHIFT: u32 = 32 - PHASES.ilog2();
        for _ in 0..max {
            let at = self.pos..self.pos + TAPS;
            let (Some(l), Some(r)) = (self.left.get(at.clone()), self.right.get(at)) else { return };
            let phase = ((self.frac as u64 + (1 << (SHIFT - 1))) >> SHIFT) as usize;
            let (l, r) = dot(&self.bank[phase], l.try_into().unwrap(), r.try_into().unwrap());
            out.push([narrow(l), narrow(r)]);
            let next = self.frac as u64 + self.step;
            self.pos += (next >> 32) as usize;
            self.frac = next as u32;
        }
    }
}

/// Rounds a filter to Q14, keeping its sum exactly 1.0 (put the rest on the largest tap).
fn quantize(h: &[f64; TAPS]) -> [i16; TAPS] {
    let one = 1i32 << Q;
    let mut c = h.map(|v| (v * one as f64).round() as i16);
    let rest = one - c.iter().map(|&v| v as i32).sum::<i32>();
    let max = (0..TAPS).max_by_key(|&i| c[i]).unwrap();
    c[max] += rest as i16;
    c
}

fn narrow(v: i32) -> i16 {
    ((v + (1 << (Q - 1))) >> Q).clamp(i16::MIN as i32, i16::MAX as i32) as i16
}

#[cfg(target_arch = "arm")]
#[inline(always)]
fn dot(h: &[i16; TAPS], l: &[i16; TAPS], r: &[i16; TAPS]) -> (i32, i32) {
    let (mut suml, mut sumr) = (0i32, 0i32);
    // SAFETY: reads exactly TAPS (even) 16-bit values from each array. ARMv6 allows
    // unaligned word loads with ldr.
    unsafe {
        std::arch::asm!(
            "2:",
            "ldr {c}, [{h}], #4",
            "ldr {a}, [{l}], #4",
            "ldr {b}, [{r}], #4",
            "subs {n}, {n}, #1",
            "smlad {suml}, {c}, {a}, {suml}",
            "smlad {sumr}, {c}, {b}, {sumr}",
            "bne 2b",
            h = inout(reg) h.as_ptr() => _,
            l = inout(reg) l.as_ptr() => _,
            r = inout(reg) r.as_ptr() => _,
            n = inout(reg) TAPS / 2 => _,
            a = out(reg) _, b = out(reg) _, c = out(reg) _,
            suml = inout(reg) suml, sumr = inout(reg) sumr,
            options(readonly, nostack)
        );
    }
    (suml, sumr)
}

#[cfg(not(target_arch = "arm"))]
fn dot(h: &[i16; TAPS], l: &[i16; TAPS], r: &[i16; TAPS]) -> (i32, i32) {
    let sum = |x: &[i16; TAPS]| h.iter().zip(x).map(|(&h, &x)| h as i32 * x as i32).sum();
    (sum(l), sum(r))
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Resamples a sine and returns the error relative to the ideal output, in dB.
    fn sine_error(rin: u32, step_adj: f64, hz: f64) -> f64 {
        let step = rin as f64 / 44100.0 * (1.0 + step_adj);
        let mut r = Resampler::new(rin, 44100);
        r.set_step(step);
        let amp = 20000.0;
        let w = 2.0 * std::f64::consts::PI * hz / rin as f64;
        let mut out = Vec::new();
        let mut n = 0usize;
        while out.len() < 20000 {
            let chunk: Vec<Frame> = (0..113).map(|i| [((w * (n + i) as f64).sin() * amp).round() as i16; 2]).collect();
            n += chunk.len();
            r.push(chunk.into_iter());
            r.pull(&mut out, 500);
        }
        // Tap (TAPS/2 - 1) of a history primed with TAPS-1 zeros is input sample -(TAPS/2).
        let lag = TAPS as f64 / 2.0;
        let (mut e, mut s) = (0.0, 0.0);
        for (i, f) in out.iter().enumerate().skip(200) {
            let want = (w * (i as f64 * step - lag)).sin() * amp;
            e += (f[0] as f64 - want).powi(2);
            s += want * want;
        }
        10.0 * (e / s).log10()
    }

    #[test]
    fn accurate_in_the_audible_band() {
        for (rin, adj) in [(48000, 0.0), (48000, 0.002), (44100, -0.002), (44100, 0.0)] {
            for hz in [100.0, 1000.0, 8000.0, 14000.0] {
                let db = sine_error(rin, adj, hz);
                assert!(db < -55.0, "{rin} adj {adj} {hz} Hz: {db:.1} dB");
            }
        }
    }

    /// Full-scale input that lines up with every coefficient's sign must not wrap.
    #[test]
    fn no_overflow() {
        for h in &Resampler::new(48000, 44100).bank {
            let worst: i64 = h.iter().map(|&c| (c as i64).abs() * 32768).sum();
            assert!(worst + (1 << Q) < i32::MAX as i64);
            assert_eq!(h.iter().map(|&c| c as i32).sum::<i32>(), 1 << Q);
        }
    }

    /// Run on the Pi: speaker-bt-test --ignored --nocapture speed
    #[test]
    #[ignore]
    fn speed() {
        let mut r = Resampler::new(48000, 44100);
        let mut out = Vec::new();
        let t = std::time::Instant::now();
        for _ in 0..300 {
            let n = r.needed(441);
            r.push(std::iter::repeat_n([1000, -1000], n));
            out.clear();
            r.pull(&mut out, 441);
        }
        println!("{:.2}% of real time", t.elapsed().as_secs_f64() / 3.0 * 100.0);
    }

    #[test]
    fn needed_is_enough() {
        let mut r = Resampler::new(48000, 44100);
        r.set_step(48000.0 / 44100.0 * 1.0017);
        for n in [1usize, 7, 294, 1176, 3] {
            let need = r.needed(n);
            r.push(std::iter::repeat_n([1, 1], need));
            let mut out = Vec::new();
            r.pull(&mut out, n);
            assert_eq!(out.len(), n);
        }
    }
}
