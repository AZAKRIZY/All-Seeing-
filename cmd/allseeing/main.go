// Command allseeing is the All-Seeing VPS monitoring agent.
//
//	allseeing serve  [-config /etc/allseeing/config.json]   run the agent (systemd)
//	allseeing bridge [-socket /run/allseeing/agent.sock]    relay an SSH session to the agent
//	allseeing check-config [-config ...]                    validate a config file
//	allseeing version
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"all-seeing/internal/agent"
	"all-seeing/internal/audit"
	"all-seeing/internal/bridge"
	"all-seeing/internal/config"
)

// version is set at build time: -ldflags "-X main.version=v0.1.0".
var version = "dev"

const defaultConfig = "/etc/allseeing/config.json"

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd, args := os.Args[1], os.Args[2:]
	switch cmd {
	case "serve":
		fs := flag.NewFlagSet("serve", flag.ExitOnError)
		cfgPath := fs.String("config", defaultConfig, "config file")
		fs.Parse(args)
		os.Exit(serve(*cfgPath))
	case "bridge":
		// Run by sshd's ForceCommand: any command the client asked for
		// (SSH_ORIGINAL_COMMAND) is ignored.
		fs := flag.NewFlagSet("bridge", flag.ExitOnError)
		sock := fs.String("socket", config.Default().Socket, "agent socket")
		fs.Parse(args)
		os.Exit(bridge.Run(*sock, os.Stdin, os.Stdout, os.Getenv))
	case "check-config":
		fs := flag.NewFlagSet("check-config", flag.ExitOnError)
		cfgPath := fs.String("config", defaultConfig, "config file")
		fs.Parse(args)
		if _, err := config.Load(*cfgPath); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("config OK")
	case "version":
		fmt.Println(version)
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: allseeing serve|bridge|check-config|version [flags]")
	os.Exit(2)
}

func serve(cfgPath string) int {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	cfg, err := config.Load(cfgPath)
	if err != nil {
		log.Error("invalid config", "err", err)
		return 1
	}
	auditLog, err := audit.Open(cfg.AuditLog)
	if err != nil {
		log.Error("cannot open audit log", "err", err)
		return 1
	}
	defer auditLog.Close()

	l, err := agent.Listen(cfg.Socket)
	if err != nil {
		log.Error("cannot listen", "socket", cfg.Socket, "err", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	a := agent.New(cfg, version, log, auditLog)
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.Run(ctx)
	}()
	log.Info("allseeing agent started", "version", version, "socket", cfg.Socket)
	err = a.Serve(ctx, l)
	stop()
	<-done // let Run save the history snapshot
	if err != nil {
		log.Error("server stopped", "err", err)
		return 1
	}
	log.Info("allseeing agent stopped")
	return 0
}
