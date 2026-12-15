package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nnip7777/ssh-vpn/internal/channel"
	"github.com/nnip7777/ssh-vpn/internal/config"
	"github.com/nnip7777/ssh-vpn/internal/logutil"
	"github.com/nnip7777/ssh-vpn/internal/speedtest"
	"github.com/nnip7777/ssh-vpn/internal/ssh"
	"github.com/nnip7777/ssh-vpn/internal/tun"
	"github.com/nnip7777/ssh-vpn/internal/version"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// speedtestPort matches internal/client speedtestPort — VPS-side bench listener.
const speedtestPort = 19999

func main() {
	configPath := flag.String("config", "server.yaml", "path to config file")
	showVersion := flag.Bool("version", false, "show version and exit")
	generateKey := flag.Bool("generate-key", false, "generate host key")
	flag.Parse()

	if *showVersion {
		fmt.Println(version.String())
		return
	}

	logger, logWriter := logutil.NewLogger("log", "ssh-vpn-server", zapcore.InfoLevel)
	defer logger.Sync()
	defer logWriter.Close()

	logger.Info("starting", zap.String("version", version.Short()))

	if *generateKey {
		if err := ssh.GenerateHostKey("host_key"); err != nil {
			logger.Fatal("failed to generate host key", zap.Error(err))
		}
		logger.Info("host key generated: host_key")
		return
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		logger.Fatal("failed to load config", zap.Error(err))
	}

	logger.Info("starting SSH VPN server",
		zap.String("listen", fmt.Sprintf("%s:%d", cfg.Server.ListenAddr, cfg.Server.ListenPort)))

	sshServerConfig, err := ssh.NewSSHServerConfig(&ssh.ServerConfig{
		HostKeyPath:        "host_key",
		AuthorizedKeysPath: "authorized_keys",
		MaxAuthTries:       3,
		Password:           cfg.Server.Password,
		Encryption:         cfg.Security.Encryption,
	}, logger)
	if err != nil {
		logger.Fatal("failed to create SSH config", zap.Error(err))
	}

	ssh.ApplyTuning(cfg.TuningOr())
	// Payload clients pull over "config-req" (Settings → «Конфиг с сервера»).
	{
		t := cfg.TuningOr()
		ssh.SetRemoteConfig(ssh.RemoteConfig{
			ExtraPorts: cfg.Server.ExtraPorts,
			TLSPorts:   cfg.Server.TLSPorts,
			MTU:        cfg.Server.MTU,
			Channels: &ssh.ChannelsSnapshot{
				MinRead: cfg.Channels.MinRead, MaxRead: cfg.Channels.MaxRead,
				MinWrite: cfg.Channels.MinWrite, MaxWrite: cfg.Channels.MaxWrite,
				ReadRatio: cfg.Channels.ReadRatio, WriteRatio: cfg.Channels.WriteRatio,
			},
			Security: &ssh.SecuritySnapshot{
				Encryption: cfg.Security.Encryption, Compression: cfg.Security.Compression,
			},
			Tuning: &t,
		})
	}
	tunIface, err := tun.New(tun.Config{
		Name:    cfg.Server.TUNName,
		Addr:    cfg.Server.TUNAddr,
		Netmask: cfg.Server.TUNNetmask,
		MTU:     cfg.Server.MTU,
		TxQLen:  cfg.TuningOr().TxQLen,
	}, logger)
	if err != nil {
		logger.Fatal("failed to create TUN interface", zap.Error(err))
	}
	defer tunIface.Close()

	channelMgr := channel.NewManager(
		cfg.Channels.MinRead,
		cfg.Channels.MaxRead,
		cfg.Channels.MinWrite,
		cfg.Channels.MaxWrite,
		cfg.Channels.ReadRatio,
		cfg.Channels.WriteRatio,
		cfg.Channels.HealthCheck,
		cfg.Channels.Timeout,
		logger,
	)

	addr := fmt.Sprintf("%s:%d", cfg.Server.ListenAddr, cfg.Server.ListenPort)
	server, err := ssh.NewServer(addr, sshServerConfig, channelMgr, tunIface, cfg.Server.VPNUsers, logger)
	if err != nil {
		logger.Fatal("failed to create SSH server", zap.Error(err))
	}
	defer server.Close()

	for _, extraPort := range cfg.Server.ExtraPorts {
		extraAddr := fmt.Sprintf("%s:%d", cfg.Server.ListenAddr, extraPort)
		if err := server.AddListener(extraAddr); err != nil {
			logger.Fatal("failed to add extra listener", zap.Error(err))
		}
	}

	server.Start()
	go server.BroadcastToClients()

	// Plain-TCP benchmark listener (channel speed test through the tunnel).
	go func() {
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", speedtestPort))
		if err != nil {
			logger.Warn("speedtest listener failed", zap.Error(err))
			return
		}
		logger.Info("speedtest listener", zap.Int("port", speedtestPort))
		speedtest.Serve(ln)
	}()

	// Control HTTP on localhost:9091 — trigger benchmarks from the VPS shell.
	go startControlHTTP(server, logger)

	// F: SSH-over-TLS listener — enabled now if configured, and hot-applied
	// when server.yaml changes (tls_port added/removed) without a restart.
	applyTLS(server, cfg, logger)
	go watchConfigTLS(*configPath, server, logger)

	go func() {
		if err := server.Accept(); err != nil {
			logger.Error("server accept error", zap.Error(err))
		}
	}()

	logger.Info("server started",
		zap.String("addr", addr),
		zap.Ints("extra_ports", cfg.Server.ExtraPorts),
		zap.String("tun", cfg.Server.TUNName),
		zap.Int("max_clients", cfg.Server.MaxClients))

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	<-sigCh
	logger.Info("shutting down...")

	if err := server.WaitForShutdown(30); err != nil {
		logger.Warn("shutdown timeout", zap.Error(err))
	}

	logger.Info("server stopped")
}

// applyTLS reconciles ALL SSH-over-TLS listeners (tls_ports + legacy
// tls_port) with cfg — ports can be added/removed while running.
func applyTLS(server *ssh.Server, cfg *config.Config, logger *zap.Logger) {
	ports := append([]int{}, cfg.Server.TLSPorts...)
	if cfg.Server.TLSPort > 0 {
		dup := false
		for _, p := range ports {
			if p == cfg.Server.TLSPort {
				dup = true
				break
			}
		}
		if !dup {
			ports = append(ports, cfg.Server.TLSPort)
		}
	}
	if len(ports) == 0 {
		server.SyncTLS("", nil, nil)
		return
	}
	tlsCfg, err := ssh.ServerTLSConfig(cfg.Server.TLSCert, cfg.Server.TLSKey)
	if err != nil {
		logger.Error("TLS config failed", zap.Error(err))
		return
	}
	if err := server.SyncTLS(cfg.Server.ListenAddr, ports, tlsCfg); err != nil {
		logger.Error("TLS sync failed", zap.Error(err))
	}
}

// watchConfigTLS re-applies the TLS listener when server.yaml changes on disk
// (mtime) — adding/removing tls_port takes effect without restarting.
func watchConfigTLS(configPath string, server *ssh.Server, logger *zap.Logger) {
	var lastMod time.Time
	if st, err := os.Stat(configPath); err == nil {
		lastMod = st.ModTime()
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		st, err := os.Stat(configPath)
		if err != nil {
			continue
		}
		if !st.ModTime().After(lastMod) {
			continue
		}
		lastMod = st.ModTime()
		cfg, err := config.Load(configPath)
		if err != nil {
			logger.Warn("config reload failed", zap.Error(err))
			continue
		}
		logger.Info("server.yaml changed — re-applying TLS listener")
		applyTLS(server, cfg, logger)
	}
}

func statsReporter(server *ssh.Server, mgr *channel.Manager, logger *zap.Logger, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var prevTotalIn, prevTotalOut uint64
	prevTime := time.Now()

	for range ticker.C {
		clients := server.GetClientCount()
		stats := mgr.GetStats()
		readCount, writeCount := mgr.ChannelCount()

		var totalIn, totalOut, totalErrors uint64
		for _, s := range stats {
			totalIn += s.BytesRecv
			totalOut += s.BytesSent
			totalErrors += s.Errors
		}

		now := time.Now()
		elapsed := now.Sub(prevTime).Seconds()
		if elapsed < 1 {
			elapsed = 1
		}
		deltaIn := totalIn - prevTotalIn
		deltaOut := totalOut - prevTotalOut
		if totalIn < prevTotalIn {
			deltaIn = 0
		}
		if totalOut < prevTotalOut {
			deltaOut = 0
		}

		prevTotalIn = totalIn
		prevTotalOut = totalOut
		prevTime = now

		logger.Info("stats",
			zap.Int("clients", clients),
			zap.Int("read_ch", readCount),
			zap.Int("write_ch", writeCount),
			zap.String("throughput_in", fmtBytes(float64(deltaIn)/elapsed)),
			zap.String("throughput_out", fmtBytes(float64(deltaOut)/elapsed)),
			zap.Uint64("total_in", totalIn),
			zap.Uint64("total_out", totalOut),
			zap.Uint64("errors", totalErrors),
		)
	}
}

func fmtBytes(b float64) string {
	const (
		KB = 1024
		MB = KB * 1024
	)
	switch {
	case b >= MB:
		return fmt.Sprintf("%.1fMB/s", b/float64(MB))
	case b >= KB:
		return fmt.Sprintf("%.1fKB/s", b/float64(KB))
	default:
		return fmt.Sprintf("%.0fB/s", b)
	}
}

// startControlHTTP: POST /speedtest {"target":"tunnel|raw","conns":4,"bytes":16777216}
// → forwards to the connected VPN client via SSH global request, returns its JSON.
func startControlHTTP(server *ssh.Server, logger *zap.Logger) {
	mux := http.NewServeMux()
	mux.HandleFunc("/speedtest", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Target string `json:"target"`
			Conns  int    `json:"conns"`
			Bytes  uint64 `json:"bytes"`
			Dir    string `json:"dir"` // "" | "down" | "up"
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Target == "" {
			body.Target = "tunnel"
		}
		if body.Conns <= 0 {
			body.Conns = 4
		}
		if body.Bytes == 0 {
			body.Bytes = 16 << 20
		}
		payload, _ := json.Marshal(body)
		resp, err := server.RequestSpeedtest(payload, 300*time.Second)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(resp)
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "ok clients=%d\n", server.GetClientCount())
	})
	mux.HandleFunc("/stats", func(w http.ResponseWriter, r *http.Request) {
		avgMs, pkts := server.WriteStats()
		bcastMs, dispMs, bpkts, dpkts := server.StageStats()
		depths := server.QueueDepths()
		fmt.Fprintf(w, "drop_from_tun=%d drop_write_ch=%d drop_q=%d wr_avg_ms=%.2f wr_pkts=%d bcast_ms=%.3f bcast_pkts=%d disp_ms=%.3f disp_pkts=%d\n",
			server.DropFromTUN(), server.DropWriteCh(), server.DropQ(), avgMs, pkts, bcastMs, bpkts, dispMs, dpkts)
		for k, v := range depths {
			fmt.Fprintf(w, "depth_%s=%d\n", k, v)
		}
	})
	addr := "127.0.0.1:9091"
	logger.Info("control HTTP", zap.String("addr", addr))
	if err := http.ListenAndServe(addr, mux); err != nil {
		logger.Warn("control HTTP stopped", zap.Error(err))
	}
}
