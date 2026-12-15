package config

import (
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Server   ServerConfig   `yaml:"server"`
	Client   ClientConfig   `yaml:"client"`
	Channels ChannelsConfig `yaml:"channels"`
	Security SecurityConfig `yaml:"security"`
	Monitor  MonitorConfig  `yaml:"monitor"`
	Tuning   TuningConfig   `yaml:"tuning"`
}

// TuningConfig: buffer/queue sizes — no client rebuild needed, edit yaml
// or fetch from server (Settings → «Конфиг с сервера»). Zero = built-in default.
type TuningConfig struct {
	// SSH channel receive window (per channel). Kernel of the pipe:
	// too small → Write stalls; too big → bufferbloat. KB units.
	SSHWindowKB int `yaml:"ssh_window_kb"`
	// Client download/upload queue depths (tun.Tunnel).
	DownloadQueue int `yaml:"download_queue"`
	UploadQueue   int `yaml:"upload_queue"`
	// Server download ingress queues.
	FromTUNQueue int `yaml:"from_tun_queue"`
	WriteChQueue int `yaml:"write_ch_queue"`
	PerChanQueue int `yaml:"per_chan_queue"`
	// TCP socket buffers on SSH conns (bytes).
	TCPReadBuf  int `yaml:"tcp_read_buf"`
	TCPWriteBuf int `yaml:"tcp_write_buf"`
	// Kernel TUN txqueuelen (pkts).
	TxQLen int `yaml:"txqueuelen"`
}

type ServerConfig struct {
	ListenAddr string   `yaml:"listen_addr"`
	ListenPort int      `yaml:"listen_port"`
	ExtraPorts []int    `yaml:"extra_ports"`
	MaxClients int      `yaml:"max_clients"`
	Password   string   `yaml:"password"`
	TUNName    string   `yaml:"tun_name"`
	TUNAddr    string   `yaml:"tun_addr"`
	TUNNetmask string   `yaml:"tun_netmask"`
	MTU        int      `yaml:"mtu"`
	VPNUsers   []string `yaml:"vpn_users"`
	// TLS listener (F): >0 enables SSH-over-TLS on this port. Can be added
	// to a RUNNING server via server.yaml (mtime watcher) — no restart.
	// Cert/key files are auto-generated on first enable when missing.
	TLSPort  int    `yaml:"tls_port"`  // legacy single port
	TLSPorts []int  `yaml:"tls_ports"` // several TLS ports (all listened at once)
	TLSCert  string `yaml:"tls_cert"`
	TLSKey   string `yaml:"tls_key"`
}

type ClientConfig struct {
	ServerAddr     string `yaml:"server_addr"`
	ServerPort     int    `yaml:"server_port"`
	ExtraPorts     []int  `yaml:"extra_ports"`
	Username       string `yaml:"username"`
	Password       string `yaml:"password"`
	PrivateKeyPath string `yaml:"private_key_path"`
	TUNName        string `yaml:"tun_name"`
	TUNAddr        string `yaml:"tun_addr"`
	TUNNetmask     string `yaml:"tun_netmask"`
	MTU            int    `yaml:"mtu"`
	AutoConnect    bool   `yaml:"auto_connect"`
	// LockPath is the single-instance lock file. Read at startup; empty =
	// per-user default (note: under sudo HOME=/var/root, so the default
	// lands in root's profile — set an explicit path to pin it).
	LockPath string `yaml:"lock_path"`
	// RotateMinutes: planned reconnection period (0 = off). Each transport
	// (main + every extra port) restarts on its OWN randomized schedule
	// (rotate_jitter), so session durations never line up — long-lived
	// flows are less obvious to ISP DPI.
	RotateMinutes int     `yaml:"rotate_minutes"`
	RotateJitter  float64 `yaml:"rotate_jitter"`
	// RotateRandomPort: on each planned rotation the main transport dials a
	// RANDOM port from [server_port]+extra_ports (default true) — the dst
	// port a DPI might pin to keeps changing.
	RotateRandomPort bool `yaml:"rotate_random_port"`
	// KeepaliveJitter: ±fraction applied to the SSH keepalive interval
	// (default 0.5 → 15s ±7.5s instead of a metronome) plus random payload
	// sizes (0-63 bytes) so timing/size signatures vary.
	KeepaliveJitter float64 `yaml:"keepalive_jitter"`
	// RefreshJitter: ±fraction applied to the channel ProactiveRefresh
	// interval (default 0.3).
	RefreshJitter float64 `yaml:"refresh_jitter"`
	// TLSPort >0: dial the server over TLS on this port (0 = plain SSH).
	// TLSFingerprint (sha256 hex of the server cert) is TOFU-pinned on the
	// first connect and then verified.
	TLSEnabled     bool   `yaml:"tls_enabled"` // master switch (Settings checkbox)
	TLSPort        int    `yaml:"tls_port"`    // legacy single port
	TLSPorts       []int  `yaml:"tls_ports"`
	TLSFingerprint string `yaml:"tls_fingerprint"`
	// TLSMimicry (F2): ClientHello shaped like Chrome via utls + ServerName
	// = a whitelisted popular domain (TLSSNI) — DPI sees "ordinary browser
	// HTTPS". F1 (mimicry off) uses Go's standard TLS hello.
	TLSMimicry bool   `yaml:"tls_mimicry"`
	TLSSNI     string `yaml:"tls_sni"`
	// MonitorFontSize: caption font under each gauge (label = size+1).
	MonitorFontSize int `yaml:"monitor_font_size"`
}

type ChannelsConfig struct {
	MinRead     int           `yaml:"min_read"`
	MaxRead     int           `yaml:"max_read"`
	MinWrite    int           `yaml:"min_write"`
	MaxWrite    int           `yaml:"max_write"`
	ReadRatio   float64       `yaml:"read_ratio"`
	WriteRatio  float64       `yaml:"write_ratio"`
	HealthCheck time.Duration `yaml:"health_check"`
	Timeout     time.Duration `yaml:"timeout"`
}

type SecurityConfig struct {
	Encryption  string `yaml:"encryption"`
	Compression string `yaml:"compression"`
}

type MonitorConfig struct {
	Enabled    bool   `yaml:"enabled"`
	ListenAddr string `yaml:"listen_addr"`
	ListenPort int    `yaml:"listen_port"`
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	cfg := DefaultConfig()
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, err
	}

	return cfg, nil
}

// Save writes cfg back to path as YAML — the GUI Settings page persists all
// settings here (client.yaml remains the manual fallback).
func Save(path string, cfg *Config) error {
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func DefaultConfig() *Config {
	return &Config{
		Server: ServerConfig{
			ListenAddr: "0.0.0.0",
			ListenPort: 2222,
			ExtraPorts: []int{2223, 2224, 2225, 2226, 2227, 2228, 2229},
			MaxClients: 100,
			TUNName:    "ssh-vpn0",
			TUNAddr:    "10.8.0.1",
			TUNNetmask: "255.255.255.0",
			MTU:        1280,
			VPNUsers:   []string{"vpnuser"},
		},
		Client: ClientConfig{
			ServerAddr:       "localhost",
			ServerPort:       2222,
			ExtraPorts:       []int{2223, 2224, 2225, 2226, 2227, 2228, 2229},
			TUNName:          "ssh-vpn0",
			TUNAddr:          "10.8.0.2",
			TUNNetmask:       "255.255.255.0",
			MTU:              1280,
			AutoConnect:      true,
			RotateJitter:     0.3,
			RotateRandomPort: true,
			KeepaliveJitter:  0.5,
			RefreshJitter:    0.3,
			MonitorFontSize:  11,
			TLSEnabled:       true,
		},
		Channels: ChannelsConfig{
			MinRead:     2,
			MaxRead:     8,
			MinWrite:    1,
			MaxWrite:    4,
			ReadRatio:   0.8,
			WriteRatio:  0.2,
			HealthCheck: 5 * time.Second,
			Timeout:     30 * time.Second,
		},
		Security: SecurityConfig{
			Encryption:  "aes256-gcm",
			Compression: "lz4",
		},
		Tuning: TuningConfig{
			SSHWindowKB:   128,
			DownloadQueue: 32,
			UploadQueue:   512,
			FromTUNQueue:  32,
			WriteChQueue:  16,
			PerChanQueue:  16,
			TCPReadBuf:    256 << 10,
			TCPWriteBuf:   256 << 10,
			TxQLen:        100,
		},
		Monitor: MonitorConfig{
			Enabled:    true,
			ListenAddr: "127.0.0.1",
			ListenPort: 9090,
		},
	}
}

// TuningOr returns cfg.Tuning with zero fields replaced by DefaultConfig values.
func (c *Config) TuningOr() TuningConfig {
	t := c.Tuning
	d := DefaultConfig().Tuning
	if t.SSHWindowKB <= 0 {
		t.SSHWindowKB = d.SSHWindowKB
	}
	if t.DownloadQueue <= 0 {
		t.DownloadQueue = d.DownloadQueue
	}
	if t.UploadQueue <= 0 {
		t.UploadQueue = d.UploadQueue
	}
	if t.FromTUNQueue <= 0 {
		t.FromTUNQueue = d.FromTUNQueue
	}
	if t.WriteChQueue <= 0 {
		t.WriteChQueue = d.WriteChQueue
	}
	if t.PerChanQueue <= 0 {
		t.PerChanQueue = d.PerChanQueue
	}
	if t.TCPReadBuf <= 0 {
		t.TCPReadBuf = d.TCPReadBuf
	}
	if t.TCPWriteBuf <= 0 {
		t.TCPWriteBuf = d.TCPWriteBuf
	}
	if t.TxQLen <= 0 {
		t.TxQLen = d.TxQLen
	}
	return t
}
