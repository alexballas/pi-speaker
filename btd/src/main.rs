//! speaker-bt: the speaker's whole Bluetooth side in one process.
//!
//! - Pairing agent ("Just Works") and adapter setup: name, pairing window closed at start.
//! - A2DP sink: registers SBC endpoints with BlueZ and plays each stream (audio.rs).
//! - Volume: the sender's Bluetooth volume and the card's volume control move together.
//! - Reports the real playing delay to the sender, which players use to sync video.
//!
//! One thread waits for D-Bus, the card's mixer and the streams; it never makes a blocking
//! D-Bus call once running. Each stream has its own real-time thread and touches no D-Bus.
//! The web UI (speakerd) opens the pairing window itself, through BlueZ.

mod audio;
mod config;
mod resample;
mod sbc;
mod volume;

use config::Config;
use dbus::arg::{prop_cast, OwnedFd, PropMap, RefArg, Variant};
use dbus::channel::{BusType, Channel};
use dbus::message::MessageType;
use dbus::strings::Path;
use dbus::Message;
use std::collections::HashMap;
use std::io::{Read, Write};
use std::os::fd::{AsRawFd, FromRawFd};
use std::os::unix::net::{UnixDatagram, UnixStream};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{mpsc, Arc};
use std::time::{Duration, Instant};
use volume::Card;

type Error = Box<dyn std::error::Error>;
type Objects = HashMap<Path<'static>, HashMap<String, PropMap>>;

const BLUEZ: &str = "org.bluez";
const PROPS: &str = "org.freedesktop.DBus.Properties";
const TRANSPORT: &str = "org.bluez.MediaTransport1";
const ENDPOINT: &str = "org.bluez.MediaEndpoint1";
const AGENT: &str = "org.bluez.Agent1";
const AGENT_PATH: &str = "/speaker/agent";
const SINK_UUID: &str = "0000110b-0000-1000-8000-00805f9b34fb";
const SOURCE_UUID: &str = "0000110a-0000-1000-8000-00805f9b34fb";
/// One endpoint serves one connected sender.
const ENDPOINTS: usize = 3;
const PAIRING_WINDOW_SECS: u32 = 180;
/// Written by speakerd while the pairing window is open.
const VISIBLE_UNTIL: &str = "/run/speaker-bt-visible-until";
/// A volume signal later than this is not the echo of our own change.
const ECHO_TTL: Duration = Duration::from_secs(30);
/// The devices with an audio connection, one BlueZ path per line.
const CONNECTED: &str = "/var/lib/speaker/bt-connected";
const STATE_DIR: &str = "/var/lib/speaker";
const BUSY_TRIES: u32 = 20;
const RESUME_WAIT: Duration = Duration::from_secs(2);
const RESUME_TRIES: u8 = 6;
/// A call the sender misses fails after 5.1 s (the page timeout), but BlueZ only says so ~40 s
/// later. A connection takes up to 1.5 s more.
const RESUME_LIMIT: Duration = Duration::from_secs(8);
const VOLUME_TRIES: u8 = 5;
const VOLUME_RETRY: Duration = Duration::from_secs(2);
const MIXER_RETRY: Duration = Duration::from_secs(5);

/// SBC: every rate, channel mode, block length, subband count and allocation; bitpool 2-250.
/// SPEAKER_BT_44K_ONLY=1 offers only 44.1 kHz, so that the sender resamples.
fn capabilities() -> [u8; 4] {
    let only44 = std::env::var("SPEAKER_BT_44K_ONLY").is_ok_and(|v| v == "1");
    [if only44 { 0x2f } else { 0xff }, 0xff, 2, 250]
}

enum Event {
    Delay(String, u16),
    /// The path and the stream's number.
    Ended(String, u32),
}

/// A call whose reply has not arrived.
enum Pending {
    Acquire(String),
    Volume(String, u16),
    Resume(String),
    Other(String),
}

struct Transport {
    device: String,
    rate: u32,
    active: bool,
    acquiring: bool,
    /// The playing stream: its number and its stop flag.
    stream: Option<(u32, Arc<AtomicBool>)>,
    volume: Option<u16>,
    /// Failed attempts to set it since the stream started; reset by success.
    volume_tries: u8,
    /// Volumes we set whose signal has not come back.
    echoes: Vec<(u16, Instant)>,
}

struct Daemon {
    bus: Channel,
    caps: [u8; 4],
    discard: bool,
    transports: HashMap<String, Transport>,
    pending: HashMap<u32, Pending>,
    card: Option<Card>,
    card_retry: Option<Instant>,
    card_error: String,
    /// The newest Bluetooth volume that is not on the card yet.
    want: Option<u16>,
    /// When to send the card's volume again after a failure.
    volume_retry: Option<Instant>,
    /// Senders to reconnect after a restart (find_resumable).
    resume: Vec<String>,
    resume_tries: u8,
    resume_at: Option<Instant>,
    /// When to give up on the calls under way.
    resume_until: Option<Instant>,
    /// What CONNECTED holds.
    saved: String,
    events: mpsc::Sender<Event>,
    wake: Arc<UnixStream>,
    streams: u32,
}

fn boxed<T: RefArg + 'static>(v: T) -> Variant<Box<dyn RefArg>> {
    Variant(Box::new(v))
}

fn call(path: &str, iface: &str, method: &str) -> Message {
    Message::call_with_args(BLUEZ, path.to_string(), iface, method, ())
}

fn set_prop<T: RefArg + 'static>(path: &str, iface: &str, name: &str, v: T) -> Message {
    call(path, PROPS, "Set").append3(iface, name, boxed(v))
}

/// "00:11:22:33:44:55" from a device or transport path, for the log.
fn address(path: &str) -> String {
    path.split('/').find_map(|p| p.strip_prefix("dev_")).unwrap_or(path).replace('_', ":")
}

/// The device a transport belongs to: ".../dev_X/fd1" or ".../dev_X/sep2/fd1".
fn device_path(transport: &str) -> &str {
    let dev = transport.find("/dev_").map_or(0, |i| i + 1);
    transport[dev..].find('/').map_or(transport, |i| &transport[..dev + i])
}

impl Daemon {
    /// Setup only: waits for the reply.
    fn ask(&self, m: Message) -> Result<Message, dbus::Error> {
        self.bus.send_with_reply_and_block(m, Duration::from_secs(10))
    }

    fn send(&mut self, m: Message, p: Pending) {
        match self.bus.send(m) {
            Ok(serial) => {
                self.pending.insert(serial, p);
            }
            Err(()) => eprintln!("D-Bus: send failed"),
        }
    }

    fn objects(&self) -> Option<Objects> {
        let m = Message::call_with_args(BLUEZ, "/", "org.freedesktop.DBus.ObjectManager", "GetManagedObjects", ());
        self.ask(m).ok()?.read1().ok()
    }

    fn adapter(&self) -> Option<String> {
        self.objects()?.iter().find(|(_, i)| i.contains_key("org.bluez.Adapter1")).map(|(p, _)| p.to_string())
    }

    fn setup(&mut self, cfg: &Config) -> Result<(), Error> {
        for rule in [
            format!("type='signal',sender='{BLUEZ}',interface='{PROPS}',member='PropertiesChanged',arg0='{TRANSPORT}'"),
            format!("type='signal',sender='org.freedesktop.DBus',member='NameOwnerChanged',arg0='{BLUEZ}'"),
        ] {
            let m = Message::call_with_args("org.freedesktop.DBus", "/", "org.freedesktop.DBus", "AddMatch", (rule,));
            self.ask(m)?;
        }
        unblock_radio();
        // On the Zero W the controller sits on a UART and appears a while after bluetoothd.
        let adapter = loop {
            match self.adapter() {
                Some(a) => break a,
                None => std::thread::sleep(Duration::from_secs(1)),
            }
        };
        let agent = Path::from(AGENT_PATH);
        self.ask(call("/org/bluez", "org.bluez.AgentManager1", "RegisterAgent").append2(&agent, "NoInputNoOutput"))?;
        self.ask(call("/org/bluez", "org.bluez.AgentManager1", "RequestDefaultAgent").append1(&agent))?;
        for n in 0..ENDPOINTS {
            let mut p = PropMap::new();
            p.insert("UUID".into(), boxed(SINK_UUID.to_string()));
            p.insert("Codec".into(), boxed(0u8));
            p.insert("Capabilities".into(), boxed(self.caps.to_vec()));
            p.insert("DelayReporting".into(), boxed(true));
            let m = call(&adapter, "org.bluez.Media1", "RegisterEndpoint");
            self.ask(m.append2(Path::from(format!("/speaker/sbc{n}")), p))?;
        }
        let a = "org.bluez.Adapter1";
        // Never come up visible: pairing needs the web UI to open a window.
        for (name, v) in [
            ("Powered", boxed(true)),
            ("Alias", boxed(cfg.name.clone())),
            ("DiscoverableTimeout", boxed(PAIRING_WINDOW_SECS)),
            ("PairableTimeout", boxed(PAIRING_WINDOW_SECS)),
            ("Discoverable", boxed(false)),
            ("Pairable", boxed(false)),
        ] {
            // At boot the adapter is still powering up and answers "busy" for a moment. Not
            // being pairable matters, so insist.
            for left in (0..BUSY_TRIES).rev() {
                let m = call(&adapter, PROPS, "Set").append3(a, name, Variant(v.0.box_clone()));
                let Err(e) = self.ask(m) else { break };
                if left > 0 && e.name() == Some("org.bluez.Error.Busy") {
                    std::thread::sleep(Duration::from_millis(250));
                    continue;
                }
                // BlueZ often leaves the message empty: the error's name says more.
                eprintln!("adapter: set {name}: {} {}", e.name().unwrap_or("failed"), e.message().unwrap_or(""));
                break;
            }
        }
        let _ = std::fs::remove_file(VISIBLE_UNTIL);
        self.find_resumable();
        Ok(())
    }

    /// Reconnects the senders that had an audio connection when this program last stopped
    /// (a reboot, a power cut, an update): they do not come back by themselves after a clean
    /// disconnect, or after their endpoint went away. One that disconnected before that is
    /// not in the list. A link that is still up is closed first: many senders do that by
    /// themselves a few seconds later, and a request that meets their disconnect hangs for
    /// 45 s.
    fn find_resumable(&mut self) {
        self.saved = std::fs::read_to_string(CONNECTED).unwrap_or_default();
        for (path, ifaces) in self.objects().unwrap_or_default() {
            let Some(d) = ifaces.get("org.bluez.Device1") else { continue };
            let is = |k: &str| prop_cast::<bool>(d, k) == Some(&true);
            let sender = prop_cast::<Vec<String>>(d, "UUIDs").is_some_and(|u| u.iter().any(|u| u == SOURCE_UUID));
            let (connected, saved) = (is("Connected"), is("Paired") && self.saved.lines().any(|l| l == &*path));
            if !sender || !(connected || saved) {
                continue;
            }
            self.resume.push(path.to_string());
            if connected {
                self.send(call(&path, "org.bluez.Device1", "Disconnect"), Pending::Resume(path.to_string()));
            }
        }
        self.resume_tries = RESUME_TRIES;
        if !self.resume.is_empty() && !self.resuming() {
            self.resume_at = Some(Instant::now());
        }
    }

    fn resuming(&self) -> bool {
        self.pending.values().any(|p| matches!(p, Pending::Resume(_)))
    }

    /// Keeps the list for find_resumable; written only when it changes.
    fn save_connected(&mut self) {
        let mut l: Vec<&str> = self.transports.keys().map(|p| device_path(p)).chain(self.resume.iter().map(|p| p.as_str())).collect();
        l.sort_unstable();
        l.dedup();
        let text: String = l.iter().map(|p| format!("{p}\n")).collect();
        if text == self.saved {
            return;
        }
        let tmp = format!("{CONNECTED}.tmp");
        let r = std::fs::create_dir_all(STATE_DIR)
            .and_then(|_| std::fs::write(&tmp, &text))
            .and_then(|_| std::fs::rename(&tmp, CONNECTED));
        if let Err(e) = r {
            eprintln!("{CONNECTED}: {e}");
        }
        self.saved = text;
    }

    fn resume(&mut self) {
        let have: Vec<String> = self.transports.values().map(|t| t.device.clone()).collect();
        self.resume.retain(|p| !have.contains(&address(p)));
        self.resume_at = None;
        if self.resume_tries == 0 {
            for p in std::mem::take(&mut self.resume) {
                println!("{}: not reachable, no longer trying", address(&p));
            }
        }
        self.save_connected();
        if self.resume.is_empty() {
            return;
        }
        self.resume_tries -= 1;
        self.resume_until = Some(Instant::now() + RESUME_LIMIT);
        for path in self.resume.clone() {
            println!("{}: reconnect audio", address(&path));
            self.send(call(&path, "org.bluez.Device1", "ConnectProfile").append1(SOURCE_UUID), Pending::Resume(path));
        }
    }

    /// Ends calls that take too long: Disconnect makes BlueZ answer them, and resume() follows.
    fn resume_timeout(&mut self) {
        self.resume_until = None;
        if self.resuming() {
            for path in self.resume.clone() {
                self.send(call(&path, "org.bluez.Device1", "Disconnect"), Pending::Resume(path));
            }
        }
    }

    fn message(&mut self, m: Message) -> Result<(), Error> {
        match m.msg_type() {
            MessageType::MethodCall => self.method(&m),
            MessageType::MethodReturn | MessageType::Error => self.reply(m),
            MessageType::Signal => {
                let member = m.member().map(|s| s.to_string()).unwrap_or_default();
                if member == "NameOwnerChanged" {
                    if let (_, _, Some("")) = m.get3::<&str, &str, &str>() {
                        return Err("bluetoothd stopped".into());
                    }
                } else if member == "PropertiesChanged" {
                    if let (Some(path), (Some(TRANSPORT), Some(p))) = (m.path(), m.get2::<&str, PropMap>()) {
                        self.transport_changed(&path, &p);
                    }
                }
            }
        }
        Ok(())
    }

    fn method(&mut self, m: &Message) {
        let iface = m.interface().map(|s| s.to_string()).unwrap_or_default();
        let member = m.member().map(|s| s.to_string()).unwrap_or_default();
        let mut ret = m.method_return();
        match (iface.as_str(), member.as_str()) {
            (AGENT, "RequestPinCode") => {
                self.trust(m);
                ret = ret.append1("0000");
            }
            (AGENT, "RequestPasskey") => {
                self.trust(m);
                ret = ret.append1(0u32);
            }
            (AGENT, "RequestConfirmation" | "RequestAuthorization" | "AuthorizeService") => self.trust(m),
            (AGENT, _) => {} // Release, Cancel, DisplayPinCode, DisplayPasskey
            (ENDPOINT, "SelectConfiguration") => {
                match m.read1::<Vec<u8>>().ok().and_then(|c| sbc::select_config(&c, &self.caps)) {
                    Some(c) => ret = ret.append1(c.to_vec()),
                    None => ret = refuse(m, "no common SBC configuration"),
                }
            }
            (ENDPOINT, "SetConfiguration") => {
                if let Err(e) = self.configured(m) {
                    ret = refuse(m, &e);
                }
            }
            (ENDPOINT, "ClearConfiguration") => {
                if let Some(p) = m.get1::<Path>() {
                    self.forget(&p);
                    self.save_connected();
                }
            }
            (ENDPOINT, "Release") => {}
            _ => ret = refuse(m, "unknown method"),
        }
        if self.bus.send(ret).is_err() {
            eprintln!("D-Bus: reply failed");
        }
    }

    /// Accept the pairing and trust the device, so that it reconnects without prompts.
    fn trust(&mut self, m: &Message) {
        if let Some(dev) = m.get1::<Path>() {
            if m.member().is_some_and(|n| &*n == "RequestConfirmation") {
                println!("pairing {}", address(&dev));
            }
            self.send(set_prop(&dev, "org.bluez.Device1", "Trusted", true), Pending::Other(format!("trust {}", address(&dev))));
        }
    }

    fn configured(&mut self, m: &Message) -> Result<(), String> {
        let (path, p) = m.read2::<Path, PropMap>().map_err(|e| e.to_string())?;
        let cfg = prop_cast::<Vec<u8>>(&p, "Configuration").ok_or("no configuration")?;
        let rate = sbc::config_rate(cfg).ok_or("unsupported sampling rate")?;
        let device = address(&path);
        println!("{device}: SBC {rate} Hz, bitpool up to {}", cfg.get(3).unwrap_or(&0));
        self.forget(&path);
        self.transports.insert(path.to_string(), Transport {
            device,
            rate,
            active: false,
            acquiring: false,
            stream: None,
            volume: prop_cast::<u16>(&p, "Volume").copied(),
            volume_tries: 0,
            echoes: vec![],
        });
        self.resume.retain(|p| p != device_path(&path)); // it is back
        self.save_connected();
        if let Some(state) = prop_cast::<String>(&p, "State").cloned() {
            self.transport_state(&path, &state);
        }
        Ok(())
    }

    fn forget(&mut self, path: &str) {
        if let Some((_, stop)) = self.transports.remove(path).and_then(|t| t.stream) {
            stop.store(true, Ordering::Relaxed);
        }
    }

    fn transport_changed(&mut self, path: &str, p: &PropMap) {
        if let Some(&v) = prop_cast::<u16>(p, "Volume") {
            self.sender_volume(path, v);
        }
        if let Some(s) = prop_cast::<String>(p, "State") {
            self.transport_state(path, s);
        }
    }

    fn transport_state(&mut self, path: &str, state: &str) {
        let Some(t) = self.transports.get_mut(path) else { return };
        // The sender paused. BlueZ has taken the stream back: each start is acquired anew.
        if state == "idle" {
            if let Some((_, stop)) = t.stream.take() {
                stop.store(true, Ordering::Relaxed);
            }
            t.active = false;
        }
        // "pending": the sender started the stream and waits for us to take it.
        if state == "pending" && !t.acquiring && t.stream.is_none() {
            t.acquiring = true;
            self.send(call(path, TRANSPORT, "TryAcquire"), Pending::Acquire(path.to_string()));
        }
    }

    fn reply(&mut self, mut m: Message) {
        let Some(p) = m.get_reply_serial().and_then(|s| self.pending.remove(&s)) else { return };
        let err = m.as_result().err().map(|e| e.to_string());
        match p {
            Pending::Acquire(path) => {
                if let Some(t) = self.transports.get_mut(&path) {
                    t.acquiring = false;
                }
                match (err, m.read3::<OwnedFd, u16, u16>()) {
                    (None, Ok((fd, mtu, _))) => self.start(&path, fd, mtu),
                    (None, Err(e)) => eprintln!("{}: acquire: {e}", address(&path)),
                    (Some(e), _) => eprintln!("{}: acquire: {e}", address(&path)),
                }
            }
            Pending::Volume(path, v) => {
                if let Some(e) = err {
                    // At a stream's start the sender's remote-control channel may not be up
                    // yet ("No such file or directory").
                    let retry = self.transports.get_mut(&path).filter(|t| t.active && t.volume_tries < VOLUME_TRIES);
                    if let Some(t) = retry {
                        t.volume_tries += 1;
                        self.volume_retry = Some(Instant::now() + VOLUME_RETRY);
                    } else {
                        eprintln!("{}: set volume: {e}", address(&path));
                    }
                } else if let Some(t) = self.transports.get_mut(&path) {
                    t.volume_tries = 0;
                }
                // The signal precedes the reply: an echo still listed is not coming.
                if let Some(t) = self.transports.get_mut(&path) {
                    if let Some(i) = t.echoes.iter().position(|e| e.0 == v) {
                        t.echoes.remove(i);
                    }
                }
            }
            Pending::Resume(path) => {
                // The old link is closed, or a connection was tried: resume() looks what is left.
                if let Some(e) = err {
                    eprintln!("{}: reconnect audio: {e}", address(&path));
                }
                // With several senders, wait for every answer before trying again.
                if !self.resuming() {
                    self.resume_at = Some(Instant::now() + RESUME_WAIT);
                }
            }
            Pending::Other(what) => {
                if let Some(e) = err {
                    eprintln!("{what}: {e}");
                }
            }
        }
    }

    fn start(&mut self, path: &str, fd: OwnedFd, mtu: u16) {
        let Some(t) = self.transports.get_mut(path) else { return };
        let stop = Arc::new(AtomicBool::new(false));
        self.streams += 1;
        let n = self.streams;
        t.stream = Some((n, stop.clone()));
        t.active = true;
        t.volume_tries = 0;
        // SAFETY: into_fd gives up ownership of a valid descriptor.
        let fd = unsafe { std::os::fd::OwnedFd::from_raw_fd(fd.into_fd()) };
        let s = audio::Stream { name: t.device.clone(), rate: t.rate, fd, mtu: mtu as usize, discard: self.discard, stop };
        let notify = |tx: mpsc::Sender<Event>, wake: Arc<UnixStream>| {
            move |e: Event| {
                let _ = tx.send(e);
                let _ = (&*wake).write(&[0]);
            }
        };
        let (delay, ended) = (notify(self.events.clone(), self.wake.clone()), notify(self.events.clone(), self.wake.clone()));
        let (p1, p2) = (path.to_string(), path.to_string());
        audio::spawn(s, move |d| delay(Event::Delay(p1.clone(), d)), move || ended(Event::Ended(p2, n)));
        // The speaker's volume is the truth when a stream starts.
        if let Some(v) = self.card_do(|c| c.get()) {
            self.push_volume(path, v, true);
        }
    }

    fn event(&mut self, e: Event) {
        match e {
            Event::Delay(path, d) => {
                if self.transports.get(&path).is_some_and(|t| t.active) {
                    self.send(set_prop(&path, TRANSPORT, "Delay", d), Pending::Other(format!("{}: report delay", address(&path))));
                }
            }
            Event::Ended(path, n) => {
                let t = self.transports.get_mut(&path);
                if let Some(t) = t.filter(|t| t.stream.as_ref().is_some_and(|s| s.0 == n)) {
                    t.active = false;
                    t.stream = None;
                }
            }
        }
    }

    // --- volume ---

    /// Runs `f` on the card's control, if there is one; logs an error once.
    fn card_do<T>(&mut self, f: impl FnOnce(&mut Card) -> alsa::Result<T>) -> Option<T> {
        match f(self.card.as_mut()?) {
            Ok(v) => {
                self.card_error.clear();
                self.card_retry = None;
                Some(v)
            }
            Err(e) => {
                let e = e.to_string();
                if e != self.card_error {
                    eprintln!("volume control: {e}");
                    self.card_error = e;
                }
                self.card_retry = Some(Instant::now() + MIXER_RETRY);
                None
            }
        }
    }

    fn push_volume(&mut self, path: &str, v: u16, force: bool) {
        let Some(t) = self.transports.get_mut(path) else { return };
        if t.volume == Some(v) && !force {
            return; // the sender has this volume
        }
        t.echoes.retain(|e| e.1.elapsed() < ECHO_TTL);
        t.echoes.push((v, Instant::now()));
        t.volume = Some(v);
        self.send(set_prop(path, TRANSPORT, "Volume", v), Pending::Volume(path.to_string(), v));
    }

    fn sender_volume(&mut self, path: &str, v: u16) {
        let Some(t) = self.transports.get_mut(path) else { return };
        if let Some(i) = t.echoes.iter().position(|e| e.0 == v && e.1.elapsed() < ECHO_TTL) {
            t.echoes.drain(..=i);
            // If the sender moved in between, BlueZ now holds ours and the card theirs.
            if let Some(theirs) = t.volume.replace(v).filter(|&o| o != v) {
                self.push_volume(path, theirs, true);
            }
            return;
        }
        if t.volume.replace(v) != Some(v) && t.active {
            self.want = Some(v); // as before, the card follows a sender only while it plays
        }
    }

    fn active(&self) -> Vec<String> {
        self.transports.iter().filter(|(_, t)| t.active).map(|(p, _)| p.clone()).collect()
    }

    /// Runs once all waiting messages are handled, so a burst of steps costs one write.
    fn sync_volume(&mut self) {
        if let Some(v) = self.want.take() {
            self.card_do(|c| c.set(v));
        } else if let Some(Some(v)) = self.card_do(|c| c.changed()) {
            for p in self.active() {
                self.push_volume(&p, v, false);
            }
        }
    }

    fn run(&mut self, wake: UnixStream, events: mpsc::Receiver<Event>) -> Result<(), Error> {
        let mut buf = [0u8; 64];
        self.card_do(|c| c.get());
        loop {
            while let Some(m) = self.bus.pop_message() {
                self.message(m)?;
            }
            while let Ok(e) = events.try_recv() {
                self.event(e);
            }
            let retry = self.card_retry.is_some_and(|t| Instant::now() >= t);
            if self.want.is_some() || retry {
                self.sync_volume();
            }
            if self.resume_at.is_some_and(|t| Instant::now() >= t) {
                self.resume();
            }
            if self.resume_until.is_some_and(|t| Instant::now() >= t) {
                self.resume_timeout();
            }
            if self.volume_retry.is_some_and(|t| Instant::now() >= t) {
                self.volume_retry = None;
                if let Some(v) = self.card_do(|c| c.get()) {
                    for p in self.active() {
                        if self.transports[&p].volume_tries > 0 {
                            self.push_volume(&p, v, true);
                        }
                    }
                }
            }
            self.bus.flush();

            let w = self.bus.watch();
            let mut fds = vec![
                libc::pollfd { fd: w.fd, events: libc::POLLIN, revents: 0 },
                libc::pollfd { fd: wake.as_raw_fd(), events: libc::POLLIN, revents: 0 },
            ];
            if let Some(c) = &self.card {
                fds.extend(c.poll_fds());
            }
            let next = self.card_retry.into_iter().chain(self.volume_retry).chain(self.resume_at).chain(self.resume_until).min();
            let timeout = next.map_or(-1, |t| {
                t.saturating_duration_since(Instant::now()).as_millis() as i32 + 1
            });
            // SAFETY: a valid array of pollfds.
            unsafe { libc::poll(fds.as_mut_ptr(), fds.len() as libc::nfds_t, timeout) };
            if fds[1].revents != 0 {
                let _ = (&wake).read(&mut buf);
            }
            self.bus.read_write(Some(Duration::ZERO)).map_err(|_| "D-Bus connection lost")?;
            if fds[2..].iter().any(|f| f.revents != 0) {
                // A volume from the sender that is waiting on the bus goes first.
                while let Some(m) = self.bus.pop_message() {
                    self.message(m)?;
                }
                self.sync_volume();
            }
        }
    }
}

fn refuse(m: &Message, why: &str) -> Message {
    m.error(&"org.bluez.Error.Rejected".into(), &std::ffi::CString::new(why).unwrap_or_default())
}

/// systemd-rfkill saves the state at shutdown and restores it at boot, so this persists.
fn unblock_radio() {
    for d in std::fs::read_dir("/sys/class/rfkill").into_iter().flatten().flatten() {
        let p = d.path();
        let read = |f: &str| std::fs::read_to_string(p.join(f)).unwrap_or_default();
        if read("type").trim() == "bluetooth" && read("soft").trim() != "0" {
            if let Err(e) = std::fs::write(p.join("soft"), "0") {
                eprintln!("rfkill: {e}");
            }
        }
    }
}

/// Tell systemd (Type=notify) that senders can connect now.
fn notify_ready() {
    if let Some(socket) = std::env::var_os("NOTIFY_SOCKET") {
        if let Err(e) = UnixDatagram::unbound().and_then(|s| s.send_to(b"READY=1", socket)) {
            eprintln!("notify: {e}");
        }
    }
}

fn main() -> Result<(), Error> {
    let cfg = Config::load();
    let mut bus = Channel::get_private(BusType::System)?;
    bus.set_watch_enabled(true);
    let (tx, rx) = mpsc::channel();
    let (wake_r, wake_w) = UnixStream::pair()?;
    wake_r.set_nonblocking(true)?;
    wake_w.set_nonblocking(true)?;
    let discard = cfg.output.is_empty();
    let mut d = Daemon {
        bus,
        caps: capabilities(),
        discard,
        transports: HashMap::new(),
        pending: HashMap::new(),
        card: (!discard).then(|| Card::new(&cfg.output, cfg.mixer())),
        card_retry: None,
        card_error: String::new(),
        want: None,
        volume_retry: None,
        resume: vec![],
        resume_tries: 0,
        resume_at: None,
        resume_until: None,
        saved: String::new(),
        events: tx,
        wake: Arc::new(wake_w),
        streams: 0,
    };
    d.setup(&cfg)?;
    println!("ready, not visible");
    notify_ready();
    d.run(wake_r, rx)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn paths() {
        let d = "/org/bluez/hci0/dev_00_11_22_33_44_55";
        for p in [d.to_string(), format!("{d}/fd3"), format!("{d}/sep11/fd12")] {
            assert_eq!(device_path(&p), d);
            assert_eq!(address(&p), "00:11:22:33:44:55");
        }
    }
}
