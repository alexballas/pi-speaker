//! One playing stream: Bluetooth packets in, ALSA out, on one real-time thread.
//!
//! Senders deliver audio in clumps (gaps up to ~60 ms) on a radio shared with Wi-Fi, and
//! their clock is not the card's. So decoded audio waits in a queue in front of the mixer's
//! 27 ms buffer. What matters is the *lowest* point the two together reach between clumps:
//! that is the reserve against a late packet, and everything above it is needless delay.
//! The thread holds that floor at a target by playing up to 0.4% fast or slow (inaudible;
//! no sample is dropped or repeated), which also absorbs the clock difference.
//!
//! If the reserve does run out, the sound is faded out, the queue refills, and it fades back
//! in: one short gap, not a series of clicks. Each gap raises the target for a while.

use crate::resample::{Frame, Resampler};
use crate::sbc;
use alsa::pcm::{Access, Format, HwParams, State, PCM};
use alsa::{Direction, ValueOr};
use std::collections::VecDeque;
use std::os::fd::{AsRawFd, OwnedFd};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

const RATE: u32 = 44100;
const fn ms(n: usize) -> usize {
    RATE as usize * n / 1000
}

/// Floor held in queue + ALSA buffer.
const TARGET: usize = ms(45);
const TARGET_MAX: usize = ms(90);
const TARGET_STEP: usize = ms(10);
/// How long a raised target takes to come down by one step.
const TARGET_DECAY: Duration = Duration::from_secs(600);
/// Collected before the first sound, and again after a gap.
const PREBUFFER: usize = ms(80);
/// A sound shorter than that plays after this long.
const PREBUFFER_WAIT: Duration = Duration::from_millis(250);
/// More than this queued is a stall's backlog arriving at once: cut to the pre-buffer level.
const QUEUE_MAX: usize = ms(350);
/// The floor is measured over windows of this length.
const WINDOW: Duration = Duration::from_secs(3);
/// Largest playing speed change: near the target, and with more than FAR to correct (the
/// backlog after a start; 0.4% is 7 cents). And the floor error that is left alone.
const MAX_ADJ: f64 = 0.002;
const MAX_ADJ_FAR: f64 = 0.004;
const FAR: i64 = ms(12) as i64;
const DEADBAND: i64 = ms(4) as i64;
/// Time over which a floor error is corrected, in seconds.
const CORRECT_SECS: f64 = 10.0;
/// With less than this left in the ALSA buffer and nothing queued, fade out.
const GAP_MARGIN: usize = ms(8);
/// Refill the ALSA buffer (27 ms) when this much is left.
const REFILL: usize = ms(14);
const FADE: usize = ms(3);
/// Close the device after this long without audio.
const IDLE_CLOSE: Duration = Duration::from_millis(500);
/// Longest run of lost packets replaced by silence (longer: a stall, left to the queue).
const CONCEAL_MAX: usize = ms(100);
const CARD_RETRY: Duration = Duration::from_secs(1);

pub struct Stream {
    pub name: String,
    pub rate: u32,
    pub fd: OwnedFd,
    pub mtu: usize,
    /// No output card configured: read and discard.
    pub discard: bool,
    pub stop: Arc<AtomicBool>,
}

#[derive(Default)]
struct Stats {
    packets: u64,
    lost: u64,
    damaged: u64,
    gaps: u32,
    xruns: u32,
    cuts: u32,
    floor_min: Option<usize>,
}

/// Decides the playing speed from the lowest fill of each window.
struct Regulator {
    target: usize,
    raised: Instant,
    window: Instant,
    floor: usize,
    adj: f64,
}

impl Regulator {
    fn new(now: Instant) -> Regulator {
        Regulator { target: TARGET, raised: now, window: now, floor: usize::MAX, adj: 0.0 }
    }

    fn restart(&mut self, now: Instant) {
        self.window = now;
        self.floor = usize::MAX;
    }

    fn gap(&mut self, now: Instant) {
        self.target = (self.target + TARGET_STEP).min(TARGET_MAX);
        self.raised = now;
        self.restart(now);
    }

    /// Feeds one measurement of the total fill, taken just before new audio is added.
    /// Returns the floor when a window ends.
    fn measure(&mut self, now: Instant, fill: usize) -> Option<usize> {
        self.floor = self.floor.min(fill);
        if now - self.window < WINDOW {
            return None;
        }
        if self.target > TARGET && now - self.raised > TARGET_DECAY {
            self.target = (self.target - TARGET_STEP).max(TARGET);
            self.raised = now;
        }
        let floor = self.floor;
        let err = floor as i64 - self.target as i64;
        let err = if err.abs() <= DEADBAND { 0 } else { err - DEADBAND * err.signum() };
        let max = if err.abs() > FAR { MAX_ADJ_FAR } else { MAX_ADJ };
        let want = (err as f64 / (RATE as f64 * CORRECT_SECS)).clamp(-max, max);
        // Halfway each window: the clock difference stays learned while in the deadband.
        self.adj = if err == 0 { self.adj * 0.8 } else { (self.adj + want) / 2.0 };
        self.restart(now);
        Some(floor)
    }
}

/// Spawns the stream's thread. `report` is called with the playing delay in 1/10 ms when it
/// has changed noticeably, and `done` when the stream has ended.
pub fn spawn(s: Stream, report: impl Fn(u16) + Send + 'static, done: impl FnOnce() + Send + 'static) {
    let r = std::thread::Builder::new().name("bt-audio".into()).stack_size(256 * 1024).spawn(move || {
        set_realtime();
        let name = s.name.clone();
        let mut e = Engine::new(s);
        if let Err(err) = e.run(&report) {
            eprintln!("{name}: {err}");
        }
        e.summary();
        done();
    });
    if let Err(e) = r {
        eprintln!("bt-audio thread: {e}");
    }
}

fn set_realtime() {
    // SAFETY: plain system calls on the calling thread.
    unsafe {
        let p = libc::sched_param { sched_priority: 50 };
        if libc::sched_setscheduler(0, libc::SCHED_FIFO, &p) != 0 {
            eprintln!("real-time scheduling: {}", std::io::Error::last_os_error());
        }
    }
}

struct Engine {
    s: Stream,
    dec: sbc::Decoder,
    queue: VecDeque<Frame>,
    rs: Resampler,
    reg: Regulator,
    pcm: Option<PCM>,
    playing: bool,
    /// When the ALSA buffer will have played out, as of the last write.
    alsa_end: Instant,
    /// When the queue got its first audio since playing stopped.
    filling: Option<Instant>,
    last_audio: Instant,
    seq: Option<u16>,
    per_packet: usize,
    fade_in: usize,
    last: Frame,
    out: Vec<Frame>,
    delay_sum: u64,
    delay_n: u64,
    delay_sent: i64,
    /// While the card cannot be used: when to try it again, and why.
    card_retry: Option<Instant>,
    card_error: String,
    started: Instant,
    /// SPEAKER_BT_DEBUG=1: log every window.
    debug: bool,
    st: Stats,
}

impl Engine {
    fn new(s: Stream) -> Engine {
        let now = Instant::now();
        Engine {
            rs: Resampler::new(s.rate, RATE),
            s,
            dec: sbc::Decoder::new(),
            queue: VecDeque::with_capacity(QUEUE_MAX * 2),
            reg: Regulator::new(now),
            pcm: None,
            playing: false,
            alsa_end: now,
            filling: None,
            last_audio: now,
            seq: None,
            per_packet: 0,
            fade_in: 0,
            last: [0; 2],
            out: Vec::with_capacity(4096),
            delay_sum: 0,
            delay_n: 0,
            delay_sent: 0,
            card_retry: None,
            card_error: String::new(),
            started: now,
            debug: std::env::var_os("SPEAKER_BT_DEBUG").is_some(),
            st: Stats::default(),
        }
    }

    /// Queued audio, in frames at the output rate.
    fn queued(&self) -> usize {
        (self.queue.len() as u64 * RATE as u64 / self.s.rate as u64) as usize
    }

    /// Frames in the ALSA buffer that are still to be played.
    fn in_alsa(&self) -> usize {
        if !self.playing {
            return 0;
        }
        let left = self.alsa_end.saturating_duration_since(Instant::now());
        (left.as_micros() as u64 * RATE as u64 / 1_000_000) as usize
    }

    fn run(&mut self, report: &impl Fn(u16)) -> Result<(), String> {
        let mut buf = vec![0u8; self.s.mtu.max(1024)];
        loop {
            if self.s.stop.load(Ordering::Relaxed) {
                // What is left in the socket would otherwise play at the next start.
                self.receive(&mut buf);
                return self.finish();
            }
            let mut pfd = libc::pollfd { fd: self.s.fd.as_raw_fd(), events: libc::POLLIN, revents: 0 };
            // SAFETY: one valid pollfd.
            let r = unsafe { libc::poll(&mut pfd, 1, self.timeout_ms()) };
            if r < 0 && std::io::Error::last_os_error().kind() != std::io::ErrorKind::Interrupted {
                return Err(format!("poll: {}", std::io::Error::last_os_error()));
            }
            let mut ended = false;
            if r > 0 {
                if self.playing {
                    self.measure(report);
                }
                ended = !self.receive(&mut buf);
            }
            if !self.s.discard {
                self.play()?;
            }
            if ended {
                return self.finish();
            }
        }
    }

    /// Plays what is queued: the stream has ended.
    fn finish(&mut self) -> Result<(), String> {
        if self.filling.is_some() && !self.s.discard {
            self.start(); // a sound shorter than the pre-buffer
        }
        let limit = Instant::now() + Duration::from_secs(1);
        while self.playing && Instant::now() < limit {
            std::thread::sleep(Duration::from_millis(self.timeout_ms() as u64));
            self.play()?;
        }
        std::thread::sleep(self.alsa_end.saturating_duration_since(Instant::now()));
        Ok(())
    }

    fn timeout_ms(&self) -> i32 {
        if self.playing {
            // Refill once half of the ALSA buffer is played; when nothing is queued, wait
            // for a packet as long as possible.
            let left = self.in_alsa();
            let keep = if self.queue.is_empty() { GAP_MARGIN } else { REFILL };
            return ((left.saturating_sub(keep) * 1000 / RATE as usize) as i32).max(1);
        }
        if self.filling.is_some() { 20 } else { 250 }
    }

    /// Before new audio is added: the low point between two clumps.
    fn measure(&mut self, report: &impl Fn(u16)) {
        let fill = self.queued() + self.in_alsa();
        self.delay_sum += fill as u64;
        self.delay_n += 1;
        if let Some(floor) = self.reg.measure(Instant::now(), fill) {
            self.st.floor_min = Some(self.st.floor_min.map_or(floor, |m| m.min(floor)));
            self.rs.set_step(self.s.rate as f64 / RATE as f64 * (1.0 + self.reg.adj));
            if self.debug {
                eprintln!("{}: reserve {} ms (target {}), queued {} ms, speed {:+.0} ppm", self.s.name, floor * 1000 / RATE as usize,
                    self.reg.target * 1000 / RATE as usize, self.queued() * 1000 / RATE as usize, self.reg.adj * 1e6);
            }
            let avg = (self.delay_sum / self.delay_n.max(1)) as i64 * 10_000 / RATE as i64;
            (self.delay_sum, self.delay_n) = (0, 0);
            if (avg - self.delay_sent).abs() > 150 {
                self.delay_sent = avg;
                report(avg.clamp(0, u16::MAX as i64) as u16);
            }
        }
    }

    /// Reads and decodes every packet that is waiting. False when the stream has ended.
    fn receive(&mut self, buf: &mut [u8]) -> bool {
        loop {
            // SAFETY: reads at most buf.len() bytes into buf.
            let n = unsafe {
                libc::recv(self.s.fd.as_raw_fd(), buf.as_mut_ptr().cast(), buf.len(), libc::MSG_DONTWAIT)
            };
            if n < 0 {
                return matches!(std::io::Error::last_os_error().kind(),
                    std::io::ErrorKind::WouldBlock | std::io::ErrorKind::Interrupted);
            }
            if n == 0 {
                return false;
            }
            if self.card_retry.is_some_and(|t| Instant::now() < t) {
                self.seq = None;
            } else if !self.s.discard {
                self.packet(&buf[..n as usize]);
            }
        }
    }

    fn packet(&mut self, p: &[u8]) {
        let Some((seq, frames)) = sbc::parse_rtp(p) else {
            self.st.damaged += 1;
            return;
        };
        self.st.packets += 1;
        let missing = self.seq.map_or(0, |s| seq.wrapping_sub(s).wrapping_sub(1));
        self.seq = Some(seq);
        let mut pcm = std::mem::take(&mut self.out);
        pcm.clear();
        if !self.dec.decode(frames, &mut pcm) {
            self.st.damaged += 1;
        }
        // A jump backwards or a huge one is a restarted counter, not loss.
        if missing > 0 && missing < 1000 {
            self.st.lost += missing as u64;
            let silence = missing as usize * self.per_packet;
            if self.filling.is_some() || self.playing {
                let n = self.queue.len();
                for (i, f) in self.queue.range_mut(n - n.min(FADE)..).rev().enumerate() {
                    *f = scale(*f, i, FADE);
                }
                if silence <= CONCEAL_MAX {
                    self.queue.extend(std::iter::repeat_n([0; 2], silence));
                }
                for (i, f) in pcm.iter_mut().take(FADE).enumerate() {
                    *f = scale(*f, i, FADE);
                }
            }
        }
        self.per_packet = pcm.len();
        self.queue.extend(pcm.iter().copied());
        pcm.clear();
        self.out = pcm;
        self.last_audio = Instant::now();
        if !self.playing && self.filling.is_none() {
            self.filling = Some(self.last_audio);
        }
        if self.queued() > QUEUE_MAX {
            let keep = PREBUFFER * self.s.rate as usize / RATE as usize;
            self.queue.drain(..self.queue.len() - keep);
            for (i, f) in self.queue.iter_mut().take(FADE).enumerate() {
                *f = scale(*f, i, FADE);
            }
            self.st.cuts += 1;
            eprintln!("{}: backlog over {} ms, cut", self.s.name, QUEUE_MAX * 1000 / RATE as usize);
        }
    }

    fn play(&mut self) -> Result<(), String> {
        if !self.playing {
            match self.filling {
                Some(t) if self.queued() >= PREBUFFER || t.elapsed() >= PREBUFFER_WAIT => {
                    self.start();
                    if !self.playing {
                        return Ok(());
                    }
                }
                Some(_) => return Ok(()),
                None => {
                    if self.pcm.is_some() && self.last_audio.elapsed() > IDLE_CLOSE {
                        self.pcm = None; // the other receivers and the web UI see it as free
                    }
                    return Ok(());
                }
            }
        }
        // The packets of a clump need not each cost a write.
        if self.in_alsa() > REFILL {
            return Ok(());
        }
        let pcm = self.pcm.as_ref().unwrap();
        let avail = match pcm.avail_update() {
            Ok(n) => n.max(0) as usize,
            Err(e) => return self.xrun(e),
        };
        self.out.clear();
        let need = self.rs.needed(avail).min(self.queue.len());
        self.rs.push(self.queue.drain(..need));
        self.rs.pull(&mut self.out, avail);
        for f in self.out.iter_mut() {
            if self.fade_in == 0 {
                break;
            }
            *f = scale(*f, FADE - self.fade_in, FADE);
            self.fade_in -= 1;
        }
        if let Some(&f) = self.out.last() {
            self.last = f;
        }
        let gap = self.queue.is_empty() && self.out.len() + self.in_alsa() <= GAP_MARGIN;
        if gap {
            let last = self.last;
            self.out.extend((0..FADE).rev().map(|i| scale(last, i, FADE)));
        }
        if let Err(e) = self.write() {
            return self.xrun(e);
        }
        if gap {
            self.stopped();
        }
        Ok(())
    }

    fn write(&mut self) -> alsa::Result<()> {
        let pcm = self.pcm.as_ref().unwrap();
        // SAFETY: [i16; 2] is two interleaved samples, without padding.
        let samples = unsafe { std::slice::from_raw_parts(self.out.as_ptr().cast::<i16>(), self.out.len() * 2) };
        if !samples.is_empty() {
            pcm.io_i16()?.writei(samples)?;
            if pcm.state() == State::Prepared {
                pcm.start()?;
            }
            let left = pcm.delay()?.max(0) as u64;
            self.alsa_end = Instant::now() + Duration::from_micros(left * 1_000_000 / RATE as u64);
        }
        Ok(())
    }

    /// The reserve ran out and the sound was faded; what is left in ALSA plays by itself.
    /// If the sender goes on this was a gap, which is counted when it does.
    fn stopped(&mut self) {
        self.playing = false;
        self.filling = None;
    }

    /// The device itself ran dry: this thread was late.
    fn xrun(&mut self, e: alsa::Error) -> Result<(), String> {
        if e.errno() == libc::EAGAIN {
            return Ok(());
        }
        if e.errno() != libc::EPIPE {
            self.no_card(e); // unplugged?
            return Ok(());
        }
        self.st.xruns += 1;
        eprintln!("{}: ALSA underrun", self.s.name);
        self.playing = false;
        self.filling = Some(Instant::now());
        Ok(())
    }

    fn start(&mut self) {
        let now = Instant::now();
        if let Some(p) = &self.pcm {
            // Still open: the sound stopped less than half a second ago.
            let _ = p.drop();
            if let Err(e) = p.prepare() {
                self.no_card(e);
                return;
            }
            self.st.gaps += 1;
            self.reg.gap(now);
            eprintln!("{}: gap (no audio in time), reserve now {} ms", self.s.name,
                self.reg.target * 1000 / RATE as usize);
        } else {
            match open() {
                Ok(p) => self.pcm = Some(p),
                Err(e) => {
                    self.no_card(e);
                    return;
                }
            }
            self.card_error.clear();
        }
        if self.debug {
            eprintln!("{}: playing, {} ms collected", self.s.name, self.queued() * 1000 / RATE as usize);
        }
        self.reg.restart(now);
        self.playing = true;
        self.filling = None;
        self.alsa_end = now;
        self.fade_in = FADE;
    }

    /// The card cannot be used now: drop the audio and try again in a moment.
    fn no_card(&mut self, e: alsa::Error) {
        let e = e.to_string();
        if e != self.card_error {
            eprintln!("{}: {e}; retrying", self.s.name);
            self.card_error = e;
        }
        self.pcm = None;
        self.playing = false;
        self.filling = None;
        self.queue.clear();
        self.card_retry = Some(Instant::now() + CARD_RETRY);
    }

    fn summary(&self) {
        if self.s.discard {
            return;
        }
        let s = &self.st;
        eprintln!(
            "{}: stream ended after {} s: {} packets, {} lost, {} damaged, {} gaps, {} ALSA underruns, {} cuts, \
             lowest reserve {} ms, speed {:+.0} ppm",
            self.s.name, self.started.elapsed().as_secs(), s.packets, s.lost, s.damaged, s.gaps, s.xruns, s.cuts,
            s.floor_min.map_or(-1, |f| (f * 1000 / RATE as usize) as i64), self.reg.adj * 1e6
        );
    }
}

/// f * i / n
fn scale(f: Frame, i: usize, n: usize) -> Frame {
    f.map(|s| (s as i32 * i as i32 / n as i32) as i16)
}

/// If this file exists, it names the ALSA device to play to (tools/latency-tap.py).
const DEVICE_OVERRIDE: &str = "/run/speaker-bt-device";

extern "C" {
    fn snd_config_update_free_global() -> libc::c_int;
}

/// The shared mixer (asound.conf): 1176 frames in 294-frame periods, 27 ms.
fn open() -> alsa::Result<PCM> {
    let device = std::fs::read_to_string(DEVICE_OVERRIDE);
    if device.is_ok() {
        // alsa-lib caches its configuration and would not see a device added since.
        // SAFETY: takes no arguments and locks internally; devices already open keep theirs.
        unsafe { snd_config_update_free_global() };
    }
    let device = device.unwrap_or_else(|_| "default".into());
    let pcm = PCM::new(device.trim(), Direction::Playback, true)?;
    {
        let hw = HwParams::any(&pcm)?;
        hw.set_access(Access::RWInterleaved)?;
        hw.set_format(Format::s16())?;
        hw.set_channels(2)?;
        hw.set_rate(RATE, ValueOr::Nearest)?;
        hw.set_buffer_size_near(1176)?;
        pcm.hw_params(&hw)?;
        let sw = pcm.sw_params_current()?;
        sw.set_start_threshold(hw.get_buffer_size()? * 2)?; // started explicitly
        pcm.sw_params(&sw)?;
    }
    Ok(pcm)
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Runs the regulator against a simulated queue: `ppm` clock difference, floor `start`.
    fn settle(start: usize, ppm: f64, secs: u32) -> (f64, f64) {
        let t0 = Instant::now();
        let mut reg = Regulator::new(t0);
        let (mut fill, mut worst) = (start as f64, 0f64);
        for i in 0..secs * 20 {
            fill += (ppm * 1e-6 - reg.adj) * RATE as f64 / 20.0;
            // Clumps: the fill seen just before a packet varies by 30 ms.
            let seen = fill + (i * 7 % 10) as f64 * ms(3) as f64;
            reg.measure(t0 + Duration::from_millis(50) * i, seen.max(0.0) as usize);
            worst = worst.max(reg.adj.abs());
        }
        (fill, worst)
    }

    #[test]
    fn regulator_settles_near_target() {
        for (start, ppm) in [(ms(45), 0.0), (ms(110), 0.0), (ms(15), 0.0), (ms(45), 150.0), (ms(45), -150.0)] {
            let (fill, worst) = settle(start, ppm, 180);
            let off = (fill - TARGET as f64).abs();
            assert!(off < ms(9) as f64, "start {start}, {ppm} ppm: {off} frames off");
            assert!(worst <= MAX_ADJ_FAR);
        }
        // A start's backlog is gone within 20 s.
        assert!(settle(ms(90), 0.0, 20).0 < ms(57) as f64);
    }

    #[test]
    fn gaps_raise_the_target_and_it_decays() {
        let t0 = Instant::now();
        let mut r = Regulator::new(t0);
        for _ in 0..20 {
            r.gap(t0);
        }
        assert_eq!(r.target, TARGET_MAX);
        let mut t = t0;
        for _ in 0..12 {
            t += TARGET_DECAY + WINDOW;
            r.measure(t, TARGET);
        }
        assert_eq!(r.target, TARGET);
    }

    #[test]
    fn fades() {
        assert_eq!(scale([1000, -1000], 0, FADE), [0, 0]);
        assert_eq!(scale([1000, -1000], FADE / 2, FADE), [500, -500]);
    }
}
