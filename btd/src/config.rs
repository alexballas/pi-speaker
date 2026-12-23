//! The settings speakerd writes to /etc/speaker/speaker.conf (see config.go).

pub const PATH: &str = "/etc/speaker/speaker.conf";
/// The softvol control speakerd puts in asound.conf for cards without a hardware one.
const SOFTVOL: &str = "SoftMaster";

#[derive(Debug, PartialEq)]
pub struct Config {
    pub name: String,
    /// ALSA card id; empty: discard audio.
    pub output: String,
    mixer: String,
}

impl Config {
    pub fn load() -> Config {
        Config::parse(&std::fs::read_to_string(PATH).unwrap_or_default())
    }

    fn parse(text: &str) -> Config {
        let mut c = Config { name: "Pi Speaker".into(), output: String::new(), mixer: String::new() };
        for line in text.lines() {
            let Some((k, v)) = line.trim().split_once('=') else { continue };
            // speakerd's validation allows neither quotes nor backslashes in values.
            let v = v.trim().trim_matches('"').to_string();
            match k.trim() {
                "NAME" if !v.is_empty() => c.name = v,
                "OUTPUT" => c.output = v,
                "MIXER" => c.mixer = v,
                _ => {}
            }
        }
        c
    }

    pub fn mixer(&self) -> &str {
        if self.mixer.is_empty() { SOFTVOL } else { &self.mixer }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_speakerd_config() {
        let c = Config::parse("# x\nNAME=\"Living Room\"\nAIRPLAY=1\nOUTPUT=\"Device\"\nMIXER=\"Speaker\"\n");
        assert_eq!((c.name.as_str(), c.output.as_str(), c.mixer()), ("Living Room", "Device", "Speaker"));
        let c = Config::parse("OUTPUT=\"X\"\nMIXER=\"\"\n");
        assert_eq!((c.name.as_str(), c.mixer()), ("Pi Speaker", SOFTVOL));
    }
}
