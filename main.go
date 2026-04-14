package main

import (
	"flag"
	"log"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
)

func main() {
	// Top-level panic recovery — log and exit so systemd can restart us.
	defer func() {
		if r := recover(); r != nil {
			log.Printf("FATAL panic: %v\n%s", r, debug.Stack())
			os.Exit(1)
		}
	}()

	configPath := flag.String("config", "/etc/posixfs/config.yaml", "Path to posixfs config.yaml")
	flag.Parse()

	cfg, err := LoadConfig(*configPath)
	if err != nil {
		log.Printf("ERROR: failed to load config: %v", err)
		os.Exit(1)
	}
	if err := cfg.Validate(); err != nil {
		log.Printf("ERROR: invalid config: %v", err)
		os.Exit(1)
	}

	log.Printf("posixfs starting: %d mount(s) configured", len(cfg.Mounts))

	manager := NewMountManager(cfg)
	manager.StartAll()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	for sig := range sigCh {
		switch sig {
		case syscall.SIGHUP:
			log.Printf("SIGHUP received, reloading config from %s", *configPath)
			newCfg, err := LoadConfig(*configPath)
			if err != nil {
				log.Printf("ERROR: reload failed (keeping current config): %v", err)
				continue
			}
			if err := newCfg.Validate(); err != nil {
				log.Printf("ERROR: new config invalid (keeping current config): %v", err)
				continue
			}
			manager.Reload(newCfg)

		case syscall.SIGINT, syscall.SIGTERM:
			log.Printf("received %v, shutting down...", sig)
			manager.StopAll()
			log.Printf("posixfs stopped")
			return
		}
	}
}
