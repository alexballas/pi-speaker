//! The card's one volume control, shared with AirPlay, UPnP and the web UI, and its mapping
//! to the Bluetooth volume (0..127): 10 dB per halving of the Bluetooth value, below the
//! control's maximum (what bluealsa-aplay used, so every slider position sounds the same).

use alsa::mixer::{MilliBel, Mixer, Selem, SelemChannelId, SelemId};
use alsa::poll::Descriptors;
use alsa::Round;

const VOL_MAX: u16 = 127;

pub struct Card {
    device: String,
    id: SelemId,
    mixer: Option<Mixer>,
    /// What the control held when we last looked.
    known: Option<State>,
    /// The Bluetooth volume `known` was written for: given back instead of the control's
    /// rounded one (several Bluetooth values share a step).
    known_bt: Option<u16>,
}

#[derive(Clone, Copy, PartialEq, Debug)]
struct State {
    left: i64,
    right: i64,
    on: bool,
}

fn level_db(v: u16, max_db: i64) -> i64 {
    (10.0 * (v as f64 / VOL_MAX as f64).log2() * 100.0) as i64 + max_db
}

fn volume_from_db(db: f64, max_db: i64) -> u16 {
    (2f64.powf((db - max_db as f64) / 100.0 / 10.0) * VOL_MAX as f64).round().clamp(0.0, VOL_MAX as f64) as u16
}

impl Card {
    pub fn new(card: &str, control: &str) -> Card {
        Card { device: format!("hw:{card}"), id: SelemId::new(control, 0), mixer: None, known: None, known_bt: None }
    }

    /// Opens the mixer if it is not open. The softvol control only exists after its first use.
    fn with<T>(&mut self, f: impl Fn(&Selem) -> alsa::Result<T>) -> alsa::Result<T> {
        if self.mixer.is_none() {
            self.mixer = Some(Mixer::new(&self.device, true)?);
        }
        let r = {
            let m = self.mixer.as_ref().unwrap();
            m.handle_events().and_then(|_| match m.find_selem(&self.id) {
                Some(e) => f(&e),
                None => Err(alsa::Error::new("find control", libc::ENOENT)),
            })
        };
        if r.is_err() {
            self.close();
        }
        r
    }

    pub fn close(&mut self) {
        self.mixer = None;
        self.known = None;
        self.known_bt = None;
    }

    fn state(&mut self) -> alsa::Result<(State, u16)> {
        self.with(|e| {
            let ch = |c| e.get_playback_volume(c);
            let left = ch(SelemChannelId::FrontLeft)?;
            let right = if e.has_playback_channel(SelemChannelId::FrontRight) { ch(SelemChannelId::FrontRight)? } else { left };
            let mut on = true;
            if e.has_playback_switch() {
                on = e.get_playback_switch(SelemChannelId::FrontLeft)? != 0;
                if e.has_playback_channel(SelemChannelId::FrontRight) {
                    on |= e.get_playback_switch(SelemChannelId::FrontRight)? != 0;
                }
            }
            let max = e.get_playback_db_range().1 .0;
            let db = (e.ask_playback_vol_db(left)?.0 + e.ask_playback_vol_db(right)?.0) as f64 / 2.0;
            Ok((State { left, right, on }, if on { volume_from_db(db, max) } else { 0 }))
        })
    }

    /// Sets the control to a Bluetooth volume, unmuting it.
    pub fn set(&mut self, v: u16) -> alsa::Result<()> {
        let v = v.min(VOL_MAX);
        self.with(|e| {
            if v == 0 {
                e.set_playback_volume_all(e.get_playback_volume_range().0)?;
            } else {
                let (min, max) = e.get_playback_db_range();
                e.set_playback_db_all(MilliBel(level_db(v, max.0).max(min.0)), Round::Floor)?;
            }
            if e.has_playback_switch() {
                e.set_playback_switch_all(1)?;
            }
            Ok(())
        })?;
        self.known = Some(self.state()?.0);
        self.known_bt = Some(v);
        Ok(())
    }

    /// The control as a Bluetooth volume.
    pub fn get(&mut self) -> alsa::Result<u16> {
        let (st, v) = self.state()?;
        if self.known != Some(st) {
            self.known = Some(st);
            self.known_bt = None;
        }
        Ok(self.known_bt.unwrap_or(v))
    }

    /// The new volume if someone else has changed the control since we last looked.
    pub fn changed(&mut self) -> alsa::Result<Option<u16>> {
        let before = self.known;
        let v = self.get()?;
        Ok((self.known != before).then_some(v))
    }

    pub fn poll_fds(&self) -> Vec<libc::pollfd> {
        self.mixer.as_ref().and_then(|m| m.get().ok()).unwrap_or_default()
    }

    pub fn is_open(&self) -> bool {
        self.mixer.is_some()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn mapping() {
        assert_eq!(level_db(127, 0), 0);
        assert_eq!(level_db(14, 0), -3181); // BlueALSA logged -31.81 dB for 14
        assert_eq!(volume_from_db(0.0, 0), 127);
        for v in 1..=127 {
            assert_eq!(volume_from_db(level_db(v, 400) as f64, 400), v);
        }
    }
}
