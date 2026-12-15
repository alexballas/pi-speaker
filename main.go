// speakerd: tiny control daemon for a Pi Zero wireless speaker.
//
//	speakerd serve     web UI (socket-activated by systemd, exits when idle)
//	speakerd apply     regenerate all service configs from /etc/speaker/speaker.conf
//	speakerd bt-agent  Bluetooth pairing agent (auto-accepts "Just Works" pairing)
package main

import (
	"fmt"
	"log"
	"os"
)

func main() {
	log.SetFlags(0)
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve()
	case "apply":
		var c Config
		if c, err = loadConfig(); err == nil {
			var r ApplyResult
			r, err = apply(c)
			fmt.Printf("changed: %v, reboot required: %v\n", r.Changed, r.RebootRequired)
		}
	case "bt-agent":
		err = runAgent()
	default:
		usage()
	}
	if err != nil {
		log.Fatal(err)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: speakerd serve|apply|bt-agent")
	os.Exit(2)
}
