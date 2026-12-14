package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	versionFlag := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *versionFlag {
		fmt.Println("hostrecord", version)
		return
	}

	if err := run(); err != nil {
		log.Fatalf("hostrecord: %v", err)
	}
}

func run() error {
	cfg, err := LoadConfig()
	if err != nil {
		return err
	}

	// SIGINT and SIGTERM (sent by procd on stop) shut down cleanly.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dns, err := NewRoute53(ctx, cfg)
	if err != nil {
		return fmt.Errorf("route53: %w", err)
	}

	watcher, err := NewWatcher(cfg)
	if err != nil {
		return err
	}

	log.Printf("hostrecord %s: watching %s, publishing %s (stack %d, ttl %d)",
		version, cfg.Interface, cfg.DNSName, cfg.Stack, cfg.DNSTTL)

	events := make(chan AddrEvent, 64)
	watchErr := make(chan error, 1)
	go func() {
		watchErr <- watcher.Watch(ctx, events)
		close(events)
	}()

	if err := NewReconciler(cfg, dns).Run(ctx, events); err != nil {
		return err
	}
	stop()
	return <-watchErr
}
