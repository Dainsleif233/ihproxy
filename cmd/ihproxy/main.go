package main

import (
	"flag"
	"fmt"
	"log"
	"os"

	"github.com/Dainsleif233/ihproxy/internal/java"
)

func main() {
	cfgPath := flag.String("config", "", "path to TOML config (optional)")
	listen := flag.String("listen", "", "listen address, e.g. :25565")
	backend := flag.String("backend", "", "backend host:port")
	host := flag.String("host", "", "hostname written into the backend handshake")
	motd := flag.String("motd", "", "MOTD shown in the server list")
	debug := flag.Bool("debug", false, "verbose logging")
	checkConfig := flag.Bool("check-config", false, "validate configuration and exit without listening or probing")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("ihproxy (ih-accel-compatible Hypixel-like proxy)")
		return
	}

	cfg, err := java.LoadConfig(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}
	if *listen != "" {
		cfg.Listen = *listen
	}
	if *backend != "" {
		cfg.Backend = *backend
	}
	if *host != "" {
		cfg.HandshakeHost = *host
	}
	if *motd != "" {
		cfg.MOTD = *motd
	}
	if *debug {
		cfg.Debug = true
	}

	if err := cfg.Normalize(); err != nil {
		fmt.Fprintf(os.Stderr, "invalid config: %v\n", err)
		os.Exit(2)
	}

	srv, err := java.NewServer(cfg)
	if err != nil {
		log.Fatal(err)
	}
	if *checkConfig {
		fmt.Println("configuration OK")
		return
	}
	srv.StartScanner()
	if err := srv.Serve(); err != nil {
		log.Fatal(err)
	}
}
