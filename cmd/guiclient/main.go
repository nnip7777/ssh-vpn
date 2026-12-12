package main

import (
	"flag"
	"os"
	"os/signal"
	"syscall"

	"github.com/nnip7777/ssh-vpn/internal/config"
	"github.com/nnip7777/ssh-vpn/internal/gui"
	"github.com/nnip7777/ssh-vpn/internal/logutil"
	"github.com/nnip7777/ssh-vpn/internal/singlerun"
	"github.com/nnip7777/ssh-vpn/internal/version"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

func main() {
	configPath := flag.String("config", "client.yaml", "path to config file")
	showVersion := flag.Bool("version", false, "show version and exit")
	flag.Parse()

	if *showVersion {
		println(version.String())
		return
	}

	logger, logWriter := logutil.NewLogger("log", "ssh-vpn-gui", zapcore.InfoLevel)
	defer logger.Sync()
	defer logWriter.Close()

	logger.Info("starting", zap.String("version", version.Short()))

	// Single instance: a second client would fight over utun/routes and its
	// `route add` would fail with "File exists" (traffic blackholes into the
	// first instance's tunnel — looks like "only a reboot helps").
	if release, err := singlerun.Acquire(singlerun.DefaultPath()); err != nil {
		logger.Fatal("cannot start", zap.Error(err))
	} else {
		defer release()
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		logger.Fatal("failed to load config", zap.Error(err))
	}

	a := gui.New(cfg, logger)

	if cfg.Client.AutoConnect {
		go a.StartClient()
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		<-sigCh
		logger.Info("shutting down...")
		a.StopClient()
		os.Exit(0)
	}()

	a.Run()
}
