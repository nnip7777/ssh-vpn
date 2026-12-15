package client

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"sort"
	"sync"
	"time"

	"github.com/nnip7777/ssh-vpn/internal/balancer"
	"github.com/nnip7777/ssh-vpn/internal/channel"
	"github.com/nnip7777/ssh-vpn/internal/compress"
	"github.com/nnip7777/ssh-vpn/internal/config"
	"github.com/nnip7777/ssh-vpn/internal/speedtest"
	sshtransport "github.com/nnip7777/ssh-vpn/internal/ssh"
	"github.com/nnip7777/ssh-vpn/internal/tun"
	"go.uber.org/zap"
	"golang.org/x/crypto/ssh"
)

// speedtestPort is the VPS-side plain-TCP benchmark listener (cmd/server).
const speedtestPort = 19999

type extraConn struct {
	transport   *sshtransport.Transport
	negotiator  *sshtransport.ChannelNegotiator
	channelMgr  *channel.Manager
	refreshStop chan struct{}
	port        int
	tls         bool // dialed over TLS (data-plane connection)
}

type Client struct {
	config       *config.Config
	sshConfig    *sshtransport.ClientConfig
	transport    *sshtransport.Transport
	handshake    *sshtransport.Handshake
	negotiator   *sshtransport.ChannelNegotiator
	channelMgr   *channel.Manager
	balancer     *balancer.Balancer
	tunIface     *tun.Interface
	tunnel       *tun.Tunnel
	compressor   compress.Compressor
	routeManager *tun.RouteManager
	logger       *zap.Logger
	mu           sync.RWMutex
	running      bool
	stopCh       chan struct{}
	refreshStop  chan struct{}

	// tun lifecycle: Stop() closes the interface; Start() recreates it so a
	// Stop→Start cycle on the same Client works (was broken: dead stopCh +
	// closed tun reused as-is).
	tunCfg      tun.Config
	routeSubnet string
	tunClosed   bool

	// reconnectMu serializes reconnect attempts WITHOUT holding mu — dials and
	// sleeps in reconnect must never block Quit/Stop/IsConnected (was a
	// permanent self-deadlock: reconnect held mu and called Stop()).
	reconnectMu sync.Mutex

	// extraMu guards extraConns only (appended from Connect/reconnect, read
	// from Stop) — kept separate so extra-port dials don't hold c.mu.
	extraMu    sync.Mutex
	extraConns []*extraConn

	// reconcileMu serializes reconcileDataConns passes (timer + async calls).
	reconcileMu sync.Mutex

	// Planned-rotation bookkeeping (guarded by mu): one main loop and one
	// loop per extra port per client generation — reset on Stop.
	rotMainStarted bool
	rotExtras      map[string]bool

	// chanSet aggregates main + extra-port (+ TLS) channel managers so ALL
	// transports carry tunnel traffic (Provider for balancer/tunnel).
	chanSet *channel.Set

	// configPath (when set) lets the client persist TOFU/TLS-adoption
	// decisions back to client.yaml.
	configPath string

	// noticeFn surfaces human-readable connection events to the UI
	// (reconnect start/fallback/give-up) without spamming popups.
	noticeFn func(string)
}

func New(cfg *config.Config, logger *zap.Logger) (*Client, error) {
	sshCfg := &sshtransport.ClientConfig{
		ServerAddr:     fmt.Sprintf("%s:%d", cfg.Client.ServerAddr, cfg.Client.ServerPort),
		Username:       cfg.Client.Username,
		Password:       cfg.Client.Password,
		PrivateKeyPath: cfg.Client.PrivateKeyPath,
		Encryption:     cfg.Security.Encryption,
	}

	var comp compress.Compressor
	var err error
	switch cfg.Security.Compression {
	case "lz4":
		comp, err = compress.NewLZ4Compressor(logger)
		if err != nil {
			return nil, fmt.Errorf("failed to create compressor: %w", err)
		}
	default:
		comp = compress.NewNoopCompressor()
	}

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

	tunIface, err := tun.New(tun.Config{
		Name:    cfg.Client.TUNName,
		Addr:    cfg.Client.TUNAddr,
		Peer:    computePeerAddr(cfg.Client.TUNAddr),
		Netmask: cfg.Client.TUNNetmask,
		MTU:     cfg.Client.MTU,
		TxQLen:  cfg.TuningOr().TxQLen,
	}, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to create TUN interface: %w", err)
	}

	chanSet := channel.NewSet(channelMgr)
	bal := balancer.NewBalancer(chanSet, balancer.StrategyWeightedRoundRobin, logger)

	tunCfg := cfg.TuningOr()
	tunnel := tun.NewTunnel(tunIface, chanSet, comp, cfg.Client.MTU, tunCfg.DownloadQueue, tunCfg.UploadQueue, logger)

	routeSubnet := fmt.Sprintf("%s/24", cfg.Client.TUNAddr)
	routeManager := tun.NewRouteManager(
		tunIface.Name(),
		routeSubnet,
		cfg.Client.ServerAddr,
		logger,
	)

	return &Client{
		config:       cfg,
		sshConfig:    sshCfg,
		channelMgr:   channelMgr,
		balancer:     bal,
		tunIface:     tunIface,
		tunnel:       tunnel,
		compressor:   comp,
		routeManager: routeManager,
		logger:       logger,
		chanSet:      chanSet,
		stopCh:       make(chan struct{}),
		tunCfg: tun.Config{
			Name:    cfg.Client.TUNName,
			Addr:    cfg.Client.TUNAddr,
			Peer:    computePeerAddr(cfg.Client.TUNAddr),
			Netmask: cfg.Client.TUNNetmask,
			MTU:     cfg.Client.MTU,
			TxQLen:  cfg.TuningOr().TxQLen,
		},
		routeSubnet: routeSubnet,
	}, nil
}

// SetConfigPath records where client.yaml lives so TLS TOFU fingerprints and
// adopted tls_port can be persisted (empty = in-memory only).
func (c *Client) SetConfigPath(path string) {
	c.mu.Lock()
	c.configPath = path
	c.mu.Unlock()
}

// SetNoticeHook registers a UI callback for connection notices (nil-safe).
func (c *Client) SetNoticeHook(fn func(string)) {
	c.mu.Lock()
	c.noticeFn = fn
	c.mu.Unlock()
}

func (c *Client) notify(msg string) {
	c.mu.Lock()
	fn := c.noticeFn
	c.mu.Unlock()
	if fn != nil {
		fn(msg)
	}
}

// extrasAliveLocked reports whether any extra-port transport still carries
// traffic. c.mu must be held.
func (c *Client) extrasAliveLocked() bool {
	c.extraMu.Lock()
	defer c.extraMu.Unlock()
	for _, ec := range c.extraConns {
		if ec.transport != nil && ec.transport.IsConnected() {
			return true
		}
	}
	return false
}

func (c *Client) persistConfig() {
	c.mu.Lock()
	path := c.configPath
	c.mu.Unlock()
	if path == "" {
		return
	}
	if err := config.Save(path, c.config); err != nil {
		c.logger.Warn("failed to persist config", zap.Error(err))
	}
}

// rebuildSSHConfig refreshes credentials/endpoints from the live config —
// Settings edits (password, server, …) must apply on the next connect or
// ReconnectNow without restarting the process.
func (c *Client) rebuildSSHConfig() {
	c.sshConfig = &sshtransport.ClientConfig{
		ServerAddr:     fmt.Sprintf("%s:%d", c.config.Client.ServerAddr, c.config.Client.ServerPort),
		Username:       c.config.Client.Username,
		Password:       c.config.Client.Password,
		PrivateKeyPath: c.config.Client.PrivateKeyPath,
		Encryption:     c.config.Security.Encryption,
	}
}

// ReconnectNow tears down and rebuilds all transports with the CURRENT
// config — used by the Settings page to apply changes without an app restart.
func (c *Client) ReconnectNow() {
	if !c.IsRunning() {
		return
	}
	c.reconnect()
}

// tlsPortList merges the legacy single tls_port with tls_ports (deduped).
// tlsPortListRaw returns configured TLS ports regardless of the on/off
// switch — used for ROLE mapping (a lingering TLS conn must still be
// classified correctly even while TLS is off).
func (c *Client) tlsPortListRaw() []int {
	var out []int
	add := func(p int) {
		if p <= 0 {
			return
		}
		for _, x := range out {
			if x == p {
				return
			}
		}
		out = append(out, p)
	}
	add(c.config.Client.TLSPort)
	for _, p := range c.config.Client.TLSPorts {
		add(p)
	}
	return out
}

// tlsPortList is the gated view: empty when TLS is switched off in Settings.
func (c *Client) tlsPortList() []int {
	if !c.config.Client.TLSEnabled {
		return nil
	}
	return c.tlsPortListRaw()
}

// prepareTLS picks a RANDOM TLS port from the pool for this connection —
// successive (re)connects wander across 8443/9443/10443 ("разнобой").
func (c *Client) prepareTLS(transport *sshtransport.Transport) {
	list := c.tlsPortList()
	if len(list) == 0 {
		return
	}
	p := list[rand.Intn(len(list))]
	transport.SetTLS(p, c.config.Client.TLSFingerprint,
		c.config.Client.TLSMimicry, c.config.Client.TLSSNI)
}

// negotiateTLS runs after the SSH transport is up: pins a TOFU certificate
// fingerprint and exchanges the TLS port with the server (query-tls-port) —
// the client adopts the server's tls_port when it has none configured.
func (c *Client) negotiateTLS(transport *sshtransport.Transport) {
	if tp := c.config.Client.TLSPort; tp > 0 && c.config.Client.TLSFingerprint == "" {
		if fp := transport.TLSFingerprint(); fp != "" {
			c.config.Client.TLSFingerprint = fp
			c.logger.Info("pinned TLS fingerprint to config", zap.String("fingerprint", fp))
			c.persistConfig()
		}
	}
	conn := transport.GetConnection()
	if conn == nil {
		return
	}
	ok, resp, err := conn.SendRequest("query-tls-port", true, nil)
	if err != nil || !ok || len(resp) < 2 {
		return // old server / TLS disabled there
	}
	var offered []int
	for i := 0; i+2 <= len(resp); i += 2 {
		offered = append(offered, int(binary.BigEndian.Uint16(resp[i:i+2])))
	}
	if len(offered) == 0 {
		return
	}
	if c.config.Client.TLSEnabled && len(c.tlsPortList()) == 0 {
		c.config.Client.TLSPorts = offered
		c.logger.Info("server offers SSH-over-TLS — adopting tls_ports",
			zap.Ints("ports", offered))
		c.persistConfig()
		return
	}
	if !c.config.Client.TLSEnabled {
		return // TLS switch is off — ignore the server's offer
	}
	have := c.tlsPortList()
	for _, p := range offered {
		found := false
		for _, h := range have {
			if h == p {
				found = true
				break
			}
		}
		if !found {
			c.logger.Warn("server offers extra TLS port not configured",
				zap.Int("port", p))
		}
	}
	c.logger.Info("SSH-over-TLS agreed with server", zap.Ints("ports", have))
}

// serveSpeedtestCtrl accepts "speedtest-ctrl" channels opened by the server.
// Request JSON rides in ExtraData; reply JSON is written to the channel.
// tunnel → dial VPS tun IP (through VPN); raw → dial public IP (no VPN).
func (c *Client) serveSpeedtestCtrl(sc *ssh.Client) {
	chans := sc.HandleChannelOpen("speedtest-ctrl")
	if chans == nil {
		return
	}
	for nc := range chans {
		go c.handleSpeedtestCtrl(nc)
	}
}

func (c *Client) handleSpeedtestCtrl(nc ssh.NewChannel) {
	var p struct {
		Target string `json:"target"`
		Conns  int    `json:"conns"`
		Bytes  uint64 `json:"bytes"`
		Dir    string `json:"dir"` // "" | "down" | "up"
	}
	if err := json.Unmarshal(nc.ExtraData(), &p); err != nil {
		_ = nc.Reject(ssh.ConnectionFailed, "bad payload")
		return
	}
	ch, reqs, err := nc.Accept()
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	defer ch.Close()

	if p.Conns <= 0 {
		p.Conns = 4
	}
	if p.Bytes == 0 {
		p.Bytes = 16 << 20
	}
	host := c.config.Client.ServerAddr
	if p.Target == "tunnel" {
		host = "10.8.0.1" // server TUN addr — traffic goes through the VPN
	}
	target := fmt.Sprintf("%s:%d", host, speedtestPort)
	down, up := speedtest.Run(target, p.Conns, p.Bytes, p.Dir)
	out := map[string]any{
		"target": p.Target,
		"conns":  p.Conns,
		"dir":    p.Dir,
		"down":   down,
		"up":     up,
	}
	// Client-side drops explain wire≫payload (packets lost after SSH recv).
	if c.tunnel != nil {
		di, do := c.tunnel.GetDropped()
		dq, dt := c.tunnel.GetDropDetails()
		out["drops"] = map[string]uint64{
			"tun_in": di, "tun_out": do, "queue": dq, "tun_write": dt,
		}
	}
	buf, _ := json.Marshal(out)
	_, _ = ch.Write(buf)
}

func (c *Client) Connect() error {
	c.mu.Lock()

	// Apply buffer/window tuning from client.yaml before any channel opens.
	sshtransport.ApplyTuning(c.config.TuningOr())
	c.rebuildSSHConfig()

	c.logger.Info("connecting to server",
		zap.String("addr", fmt.Sprintf("%s:%d", c.config.Client.ServerAddr, c.config.Client.ServerPort)))

	sshCfg, err := sshtransport.NewSSHClientConfig(c.sshConfig, c.logger)
	if err != nil {
		c.mu.Unlock()
		return fmt.Errorf("failed to create SSH client config: %w", err)
	}

	transport := sshtransport.NewTransport(
		fmt.Sprintf("%s:%d", c.config.Client.ServerAddr, c.config.Client.ServerPort),
		sshCfg,
		c.logger,
	)
	c.prepareTLS(transport)

	err = transport.Connect()
	if err != nil && len(c.tlsPortList()) > 0 {
		// Initial TLS dial failed — try plain SSH before giving up.
		transport = sshtransport.NewTransport(
			fmt.Sprintf("%s:%d", c.config.Client.ServerAddr, c.config.Client.ServerPort),
			sshCfg, c.logger,
		)
		err = transport.Connect()
	}
	if err != nil {
		c.mu.Unlock()
		return fmt.Errorf("failed to connect: %w", err)
	}

	c.transport = transport

	// Benchmark hook: server opens a "speedtest-ctrl" channel; we run a TCP
	// speed test to the VPS listener (tunnel = VPN path, raw = public IP)
	// and write JSON back on the same channel.
	if sc := transport.GetConnection(); sc != nil {
		go c.serveSpeedtestCtrl(sc)
	}

	handshake := sshtransport.NewClientHandshake(transport.GetConnection(), c.logger)
	handshake.SetChannelRatios(c.config.Channels.ReadRatio, c.config.Channels.WriteRatio)
	handshake.SetChannelLimits(uint32(c.config.Channels.MinRead), uint32(c.config.Channels.MaxRead))

	if err := handshake.DoClientHandshake(); err != nil {
		transport.Close()
		c.mu.Unlock()
		return fmt.Errorf("handshake failed: %w", err)
	}

	c.handshake = handshake

	negotiator := sshtransport.NewChannelNegotiator(handshake, c.channelMgr, c.config.Channels.MinWrite, c.logger)
	negotiator.SetRefreshJitter(c.config.Client.RefreshJitter)
	negotiator.SetLabel(transport.Label())
	{
		ep, isTLS := transport.Endpoint()
		pr, pw := c.channelPlanFor(ep, isTLS)
		negotiator.SetChannelPlan(pr, pw)
	}
	if err := negotiator.NegotiateChannels(); err != nil {
		transport.Close()
		c.mu.Unlock()
		return fmt.Errorf("channel negotiation failed: %w", err)
	}

	c.negotiator = negotiator

	if c.refreshStop != nil {
		close(c.refreshStop)
	}
	c.refreshStop = make(chan struct{})
	negotiator.SetMonitorStop(c.refreshStop)
	go negotiator.MonitorChannels(c.config.Channels.HealthCheck)
	go negotiator.ProactiveRefresh(c.refreshStop)

	transport.SetKeepaliveJitter(c.config.Client.KeepaliveJitter)
	transport.StartKeepalive(15 * time.Second)

	// Release mu before extra-port dials — connectExtraPort takes mu for its
	// own stop-check (deadlock under the old defer-unlock). negotiateTLS runs
	// unlocked too: it may persistConfig() which takes mu.
	c.mu.Unlock()

	c.negotiateTLS(transport)

	// Planned rotation for the main transport (once per client generation).
	if mins := c.config.Client.RotateMinutes; mins > 0 {
		c.mu.Lock()
		spawnMain := !c.rotMainStarted
		c.rotMainStarted = true
		c.mu.Unlock()
		if spawnMain {
			base := time.Duration(mins) * time.Minute
			go c.rotateLoopMain(base, c.config.Client.RotateJitter)
			c.logger.Info("connection rotation enabled",
				zap.Duration("base", base),
				zap.Float64("jitter", c.config.Client.RotateJitter))
		}
	}

	// Data connections are reconciled ASYNC: main connects in ~1-2s, Start()
	// runs immediately (monitor shows the first channel right away), extras
	// and TLS data conns fill in over the next seconds — blocking here made
	// the window empty for15-60s (serial dials, TLS timeouts).
	go func() {
		c.reconcileDataConns()
		c.reconcileLoop()
	}()

	c.logger.Info("connected to server")
	return nil
}

// dialExtra builds a fully negotiated extra connection (no side effects on
// client state). useTLS dials the given port over TLS (data-plane TLS
// connections pool with plain SSH in the chanSet).
func (c *Client) dialExtra(port int, useTLS bool) (*extraConn, error) {
	addr := fmt.Sprintf("%s:%d", c.config.Client.ServerAddr, port)
	c.logger.Info("connecting to extra port",
		zap.String("addr", addr), zap.Bool("tls", useTLS))

	sshCfg, err := sshtransport.NewSSHClientConfig(c.sshConfig, c.logger)
	if err != nil {
		c.logger.Warn("failed to create SSH config for extra port", zap.Error(err))
		return nil, err
	}

	transport := sshtransport.NewTransport(addr, sshCfg, c.logger)
	if useTLS {
		transport.SetTLS(port, c.config.Client.TLSFingerprint,
			c.config.Client.TLSMimicry, c.config.Client.TLSSNI)
	}
	if err := transport.Connect(); err != nil {
		c.logger.Warn("failed to connect to extra port", zap.Error(err))
		return nil, err
	}
	// Same speedtest hook as main — server may open speedtest-ctrl on ANY
	// of the N TCP connections (it does not know which is "main").
	if sc := transport.GetConnection(); sc != nil {
		go c.serveSpeedtestCtrl(sc)
	}
	if useTLS && c.config.Client.TLSFingerprint == "" {
		if fp := transport.TLSFingerprint(); fp != "" {
			c.config.Client.TLSFingerprint = fp
			c.persistConfig()
		}
	}

	handshake := sshtransport.NewClientHandshake(transport.GetConnection(), c.logger)
	handshake.SetChannelRatios(c.config.Channels.ReadRatio, c.config.Channels.WriteRatio)
	handshake.SetChannelLimits(uint32(c.config.Channels.MinRead), uint32(c.config.Channels.MaxRead))

	if err := handshake.DoClientHandshake(); err != nil {
		transport.Close()
		c.logger.Warn("handshake failed on extra port", zap.Error(err))
		return nil, err
	}

	extraMgr := channel.NewManager(
		c.config.Channels.MinRead, c.config.Channels.MaxRead,
		c.config.Channels.MinWrite, c.config.Channels.MaxWrite,
		c.config.Channels.ReadRatio, c.config.Channels.WriteRatio,
		c.config.Channels.HealthCheck, c.config.Channels.Timeout,
		c.logger,
	)

	negotiator := sshtransport.NewChannelNegotiator(handshake, extraMgr, c.config.Channels.MinWrite, c.logger)
	negotiator.SetRefreshJitter(c.config.Client.RefreshJitter)
	negotiator.SetLabel(transport.Label())
	{
		ep, isTLS := transport.Endpoint()
		pr, pw := c.channelPlanFor(ep, isTLS)
		negotiator.SetChannelPlan(pr, pw)
	}
	if err := negotiator.NegotiateChannels(); err != nil {
		transport.Close()
		c.logger.Warn("channel negotiation failed on extra port", zap.Error(err))
		return nil, err
	}

	refreshStop := make(chan struct{})
	negotiator.SetMonitorStop(refreshStop)
	go negotiator.MonitorChannels(c.config.Channels.HealthCheck)
	go negotiator.ProactiveRefresh(refreshStop)

	transport.SetKeepaliveJitter(c.config.Client.KeepaliveJitter)
	transport.StartKeepalive(15 * time.Second)

	return &extraConn{
		transport:   transport,
		negotiator:  negotiator,
		channelMgr:  extraMgr,
		refreshStop: refreshStop,
		port:        port,
		tls:         useTLS,
	}, nil
}

func (c *Client) connectExtraPort(port int) {
	c.connectOneExtra(port, false)
}

// connectTLSDataPort opens a data-plane SSH-over-TLS connection on a TLS
// port — its channels join the same Set, so load balancing spans ALL
// plain SSH and TLS transports.
func (c *Client) connectTLSDataPort(port int) {
	c.connectOneExtra(port, true)
}

func (c *Client) connectOneExtra(port int, useTLS bool) {
	ec, err := c.dialExtra(port, useTLS)
	if err != nil {
		return // dialExtra already logged
	}
	// Abort if Stop() won the race while we were dialing — never leak an
	// extra connection past shutdown.
	c.mu.Lock()
	stopped := c.stopChClosedLocked()
	c.mu.Unlock()
	if stopped {
		close(ec.refreshStop)
		ec.transport.Close()
		return
	}
	c.extraMu.Lock()
	for _, x := range c.extraConns {
		if x.port == ec.port && x.tls == ec.tls && x.transport.IsConnected() {
			// reconcile ↔ rotation race: a live conn for this port already exists
			c.extraMu.Unlock()
			close(ec.refreshStop)
			ec.transport.Close()
			c.logger.Info("skip duplicate extra conn",
				zap.Int("port", port), zap.Bool("tls", useTLS))
			return
		}
	}
	c.extraConns = append(c.extraConns, ec)
	c.extraMu.Unlock()
	c.chanSet.Add(ec.channelMgr)
	c.logger.Info("connected to extra port",
		zap.Int("port", port), zap.Bool("tls", useTLS))

	// Planned rotation for this port (once per client generation).
	if mins := c.config.Client.RotateMinutes; mins > 0 {
		key := fmt.Sprintf("%d:tls=%v", port, useTLS)
		c.mu.Lock()
		if c.rotExtras == nil {
			c.rotExtras = map[string]bool{}
		}
		spawn := !c.rotExtras[key]
		c.rotExtras[key] = true
		c.mu.Unlock()
		if spawn {
			go c.rotateLoopExtra(port, useTLS,
				time.Duration(mins)*time.Minute, c.config.Client.RotateJitter)
		}
	}
}

// pickRotationPort returns a random port from [server_port]+extra_ports for
// the next planned rotation (0 = keep the configured main port).
func (c *Client) pickRotationPort() int {
	if len(c.tlsPortList()) > 0 {
		return 0 // main dials TLS; prepareTLS picks a random TLS port
	}
	if !c.config.Client.RotateRandomPort {
		return 0
	}
	ports := append([]int{c.config.Client.ServerPort}, c.config.Client.ExtraPorts...)
	ports = ports[:len(ports):len(ports)]
	if len(ports) <= 1 {
		return 0
	}
	return ports[rand.Intn(len(ports))]
}

// randJittered returns base scaled by a random factor in [1-jitter, 1+jitter].
func randJittered(base time.Duration, jitter float64) time.Duration {
	if jitter <= 0 {
		return base
	}
	if jitter > 0.9 {
		jitter = 0.9
	}
	return time.Duration(float64(base) * (1 + (rand.Float64()*2-1)*jitter))
}

// removeExtra closes and forgets one extra connection (used by reconcile).
func (c *Client) removeExtra(ec *extraConn) {
	c.extraMu.Lock()
	for i, x := range c.extraConns {
		if x == ec {
			c.extraConns = append(c.extraConns[:i], c.extraConns[i+1:]...)
			break
		}
	}
	c.extraMu.Unlock()
	c.chanSet.Remove(ec.channelMgr)
	close(ec.refreshStop)
	ec.transport.Close()
}

// mainOwnsPort reports whether the MAIN transport currently carries the
// given TLS port (its channel lives on the main connection — no data conn
// may exist for that port, or the port would show two channels).
func (c *Client) mainOwnsPort(port int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.transport == nil {
		return false
	}
	p, isTLS := c.transport.Endpoint()
	return isTLS && p == port
}

// reconcileDataConns makes the set of data connections match the config:
// every plain ExtraPorts and every TLS port (except the one main currently
// owns) must have ONE live connection; dead ones are redialed, duplicates
// evicted. Called at connect, after every reconnect/rotation, and every30s —
// this is what self-heals a DOWN port within ≤30s.
func (c *Client) reconcileDataConns() {
	c.reconcileMu.Lock()
	defer c.reconcileMu.Unlock()

	c.mu.Lock()
	// Only stopCh — NOT c.running: Connect() kicks reconcile BEFORE Start()
	// sets running=true. Checking running made the first pass a no-op and
	// extras waited the full30s reconcileLoop tick («каналы поднимаются
	// полминуты»). stopCh alone still aborts after Stop().
	if c.stopChClosedLocked() {
		c.mu.Unlock()
		return
	}
	var mainPort int
	var mainTLS bool
	if c.transport != nil {
		mainPort, mainTLS = c.transport.Endpoint()
	}
	c.mu.Unlock()

	c.extraMu.Lock()
	extras := append([]*extraConn{}, c.extraConns...)
	c.extraMu.Unlock()
	have := map[string]*extraConn{}
	for _, ec := range extras {
		have[fmt.Sprintf("%d/%v", ec.port, ec.tls)] = ec
	}

	ensure := func(port int, useTLS bool) {
		key := fmt.Sprintf("%d/%v", port, useTLS)
		ec := have[key]
		if ec != nil && ec.transport.IsConnected() {
			return
		}
		if ec != nil {
			c.logger.Warn("data connection dead — redialing",
				zap.Int("port", port), zap.Bool("tls", useTLS))
			c.removeExtra(ec)
		}
		if useTLS {
			c.connectTLSDataPort(port)
		} else {
			c.connectExtraPort(port)
		}
	}

	for _, p := range c.config.Client.ExtraPorts {
		ensure(p, false)
	}
	tlsPorts := c.tlsPortList()
	if len(tlsPorts) == 0 {
		// TLS switched off in Settings — lingering TLS data conns survive a
		// gentle reconnect; close them (monitor must not show TLS rows, and
		// no traffic should go over TLS the user disabled).
		for _, ec := range extras {
			if ec.tls {
				c.logger.Info("TLS disabled — closing TLS data conn",
					zap.Int("port", ec.port))
				c.removeExtra(ec)
			}
		}
		return
	}
	for _, p := range tlsPorts {
		if mainTLS && p == mainPort {
			// Main carries this port's single channel — evict the duplicate.
			if ec := have[fmt.Sprintf("%d/true", p)]; ec != nil {
				c.logger.Info("evicting duplicate data conn (main owns the port)",
					zap.Int("port", p))
				c.removeExtra(ec)
			}
			continue
		}
		ensure(p, true)
	}
}

// reconcileLoop runs reconcileDataConns every30s for this client generation.
func (c *Client) reconcileLoop() {
	c.mu.Lock()
	stopCh := c.stopCh
	c.mu.Unlock()
	for {
		select {
		case <-stopCh:
			return
		case <-time.After(30 * time.Second):
		}
		c.reconcileDataConns()
	}
}

// rotateLoopMain restarts the MAIN transport on a randomized schedule so
// session durations never line up across days/ports (ISP DPI sees flows of
// "random" lifetime instead of a metronome). Shares reconnectMu with the
// failure path — a planned rotation never collides with a real reconnect.
func (c *Client) rotateLoopMain(base time.Duration, jitter float64) {
	c.mu.Lock()
	stopCh := c.stopCh
	c.mu.Unlock()
	for {
		d := randJittered(base, jitter)
		select {
		case <-stopCh:
			return
		case <-time.After(d):
		}
		c.mu.Lock()
		alive := c.running && !c.stopChClosedLocked()
		c.mu.Unlock()
		if !alive {
			return
		}
		port := c.pickRotationPort()
		c.logger.Info("planned main connection rotation",
			zap.Duration("nextIn", d), zap.Int("port", port))
		c.reconnectEx(false, false, port)
	}
}

// rotateLoopExtra restarts ONE extra-port connection on its own randomized
// schedule (staggered against the main transport and other ports). On dial
// failure the old connection is kept — rotation never causes an outage.
func (c *Client) rotateLoopExtra(port int, useTLS bool, base time.Duration, jitter float64) {
	c.mu.Lock()
	stopCh := c.stopCh
	c.mu.Unlock()
	for {
		d := randJittered(base, jitter)
		select {
		case <-stopCh:
			return
		case <-time.After(d):
		}
		c.mu.Lock()
		alive := c.running && !c.stopChClosedLocked()
		c.mu.Unlock()
		if !alive {
			return
		}
		if useTLS && c.mainOwnsPort(port) {
			continue // main carries this port's channel — nothing to rotate
		}
		if !c.reconnectMu.TryLock() {
			continue // a reconnect/rotation is in flight — try next cycle
		}
		newEC, err := c.dialExtra(port, useTLS)
		if err != nil {
			c.reconnectMu.Unlock()
			c.logger.Warn("extra port rotation failed, keeping old connection",
				zap.Int("port", port), zap.Duration("nextIn", d), zap.Error(err))
			continue
		}
		// Swap under mu: refuse if Stop()/generation change won the race.
		c.mu.Lock()
		if !c.running || c.stopChClosedLocked() {
			c.mu.Unlock()
			close(newEC.refreshStop)
			newEC.transport.Close()
			c.reconnectMu.Unlock()
			return
		}
		var old *extraConn
		c.extraMu.Lock()
		for i, x := range c.extraConns {
			if x.port == port {
				old = x
				c.extraConns = append(c.extraConns[:i], c.extraConns[i+1:]...)
				break
			}
		}
		c.extraConns = append(c.extraConns, newEC)
		c.extraMu.Unlock()
		c.chanSet.Add(newEC.channelMgr)
		if old != nil {
			c.chanSet.Remove(old.channelMgr)
		}
		c.mu.Unlock()
		c.reconnectMu.Unlock()
		if old != nil {
			close(old.refreshStop)
			old.transport.Close()
		}
		c.logger.Info("extra port rotated",
			zap.Int("port", port), zap.Bool("tls", useTLS), zap.Duration("interval", d))
	}
}

// stopChClosedLocked reports whether stopCh is already closed. c.mu must be held.
func (c *Client) stopChClosedLocked() bool {
	select {
	case <-c.stopCh:
		return true
	default:
		return false
	}
}

func (c *Client) Start() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.running {
		return fmt.Errorf("client already running")
	}

	// Recreate state destroyed by a previous Stop() so Stop→Start works.
	if c.stopChClosedLocked() {
		c.stopCh = make(chan struct{})
	}
	if c.tunClosed {
		tunIface, err := tun.New(c.tunCfg, c.logger)
		if err != nil {
			return fmt.Errorf("failed to recreate TUN interface: %w", err)
		}
		c.tunIface = tunIface
		c.routeManager = tun.NewRouteManager(
			tunIface.Name(), c.routeSubnet, c.config.Client.ServerAddr, c.logger)
		tc := c.config.TuningOr()
		c.tunnel = tun.NewTunnel(tunIface, c.chanSet, c.compressor, c.config.Client.MTU, tc.DownloadQueue, tc.UploadQueue, c.logger)
		c.tunClosed = false
		c.logger.Info("TUN interface recreated", zap.String("name", tunIface.Name()))
	}

	c.running = true

	if c.routeManager != nil {
		if err := c.routeManager.SaveAndSetup(); err != nil {
			c.logger.Warn("route setup failed", zap.Error(err))
		}
	}

	if err := c.tunnel.Start(); err != nil {
		return fmt.Errorf("failed to start tunnel: %w", err)
	}

	go c.monitorConnection()

	c.logger.Info("client started")
	return nil
}

func (c *Client) monitorConnection() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	// Wake detection: monotonic clocks pause during system sleep, wall-clock
	// does not. wall−mono drift > 25s means the Mac slept (or the clock
	// jumped) — routes/gateway may be stale, force a reconnect (which now
	// re-runs SaveAndSetup).
	wallLast := time.Now().UnixNano()
	monoLast := time.Now()

	for {
		select {
		case <-c.stopCh:
			return
		case <-ticker.C:
			now := time.Now()
			wallGap := time.Duration(now.UnixNano() - wallLast)
			monoGap := now.Sub(monoLast)
			wallLast, monoLast = now.UnixNano(), now
			if drift := wallGap - monoGap; drift > 25*time.Second {
				c.logger.Warn("system sleep/clock jump detected — refreshing connection",
					zap.Duration("drift", drift))
				c.reconnect()
				continue
			}
			c.checkConnection()
		}
	}
}

func (c *Client) checkConnection() {
	c.mu.RLock()
	running := c.running
	transport := c.transport
	c.mu.RUnlock()

	if !running {
		return
	}

	if transport != nil && !transport.IsConnected() {
		c.logger.Warn("connection lost, attempting to reconnect")
		c.reconnect()
	}
}

func (c *Client) reconnect() {
	// Failure path: rebuild the MAIN transport and refresh routes, but keep
	// still-alive extras (closeExtras=false) — reconcileDataConns redials the
	// dead ones. Tearing down healthy extras on every main blip caused
	// rebuild storms: reconnect → slower → keepalive timeout → reconnect…
	c.reconnectEx(false, true, 0)
}

// reconnectEx rebuilds the main transport. closeExtras also rebuilds the
// extra-port connections (failure recovery); planned rotation passes false so
// extras stay on their own staggered schedules. refreshRoutes re-runs
// SaveAndSetup (gateway may have changed) — rotation skips it: routes do not
// depend on the SSH transport.
func (c *Client) reconnectEx(closeExtras, refreshRoutes bool, dialPort int) {
	// Serialize reconnects/rotations without holding c.mu — Quit/Stop/
	// IsConnected must stay responsive while dials/sleeps run (was a
	// permanent self-deadlock: mu held across attempts and Stop() re-locking).
	if !c.reconnectMu.TryLock() {
		return
	}
	defer c.reconnectMu.Unlock()

	if closeExtras {
		c.logger.Warn("connection lost, attempting to reconnect")
		c.notify("connection lost — reconnecting…")
	}

	// Capture stopCh generation for abort checks during this attempt cycle.
	// Deliberately NOT torn down here: the tunnel and the extra-port
	// transports — with the Set data path they keep carrying traffic while
	// the main transport is rebuilt (ISP kills TLS → SSH extras stay live).
	c.mu.Lock()
	if !c.running {
		c.mu.Unlock()
		return
	}
	stopCh := c.stopCh
	c.rebuildSSHConfig() // Settings edits apply on every reconnect
	if c.transport != nil {
		c.transport.Close()
	}
	c.channelMgr.CloseAll()
	c.mu.Unlock()

	// C: planned rotation may target a random port from the pool.
	targetPort := dialPort
	if targetPort == 0 {
		targetPort = c.config.Client.ServerPort
	}

	sleepOrStop := func(d time.Duration) bool {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-stopCh:
			return false
		case <-t.C:
			return true
		}
	}
	fail := func() {
		c.logger.Error("failed to reconnect after 5 attempts")
		c.mu.Lock()
		if !c.running {
			c.mu.Unlock()
			return
		}
		if c.extrasAliveLocked() {
			// Main is down but extra ports still carry traffic — do NOT
			// stop; the monitor keeps retrying every tick.
			c.mu.Unlock()
			c.notify("main connection failed — traffic continues via extra ports; retrying")
			return
		}
		c.notify("connection failed — no live transports, giving up")
		c.stopLocked()
		c.mu.Unlock()
	}

	for i := 0; i < 5; i++ {
		select {
		case <-stopCh:
			return // Stop() won the race — nothing left to do
		default:
		}
		c.logger.Info("attempting to reconnect", zap.Int("attempt", i+1))

		sshCfg, err := sshtransport.NewSSHClientConfig(c.sshConfig, c.logger)
		if err != nil {
			c.logger.Warn("failed to create SSH config for reconnect", zap.Error(err))
			if i >= 3 && !sleepOrStop(time.Duration(i-2)*time.Second) {
				return
			}
			continue
		}

		transport := sshtransport.NewTransport(
			fmt.Sprintf("%s:%d", c.config.Client.ServerAddr, targetPort),
			sshCfg,
			c.logger,
		)
		c.prepareTLS(transport)

		err = transport.Connect()
		if err != nil && len(c.tlsPortList()) > 0 {
			// ISP may kill the TLS port specifically — fall back to plain
			// SSH on the same host so connectivity never dies completely.
			c.logger.Warn("TLS connect failed, falling back to plain SSH",
				zap.Int("port", targetPort), zap.Error(err))
			c.notify("TLS blocked — falling back to plain SSH")
			transport = sshtransport.NewTransport(
				fmt.Sprintf("%s:%d", c.config.Client.ServerAddr, targetPort),
				sshCfg,
				c.logger,
			)
			err = transport.Connect()
		}
		if err != nil {
			c.logger.Warn("reconnect failed", zap.Int("port", targetPort), zap.Error(err))
			if i >= 3 && !sleepOrStop(time.Duration(i-2)*time.Second) {
				return
			}
			continue
		}
		if sc := transport.GetConnection(); sc != nil {
			go c.serveSpeedtestCtrl(sc)
		}
		c.negotiateTLS(transport)

		handshake := sshtransport.NewClientHandshake(transport.GetConnection(), c.logger)
		handshake.SetChannelRatios(c.config.Channels.ReadRatio, c.config.Channels.WriteRatio)
		handshake.SetChannelLimits(uint32(c.config.Channels.MinRead), uint32(c.config.Channels.MaxRead))

		if err := handshake.DoClientHandshake(); err != nil {
			transport.Close()
			c.logger.Warn("handshake failed during reconnect", zap.Error(err))
			if i >= 3 && !sleepOrStop(time.Duration(i-2)*time.Second) {
				return
			}
			continue
		}

		negotiator := sshtransport.NewChannelNegotiator(handshake, c.channelMgr, c.config.Channels.MinWrite, c.logger)
		negotiator.SetRefreshJitter(c.config.Client.RefreshJitter)
		negotiator.SetLabel(transport.Label())
		{
			ep, isTLS := transport.Endpoint()
			pr, pw := c.channelPlanFor(ep, isTLS)
			negotiator.SetChannelPlan(pr, pw)
		}
		if err := negotiator.NegotiateChannels(); err != nil {
			transport.Close()
			c.logger.Warn("channel negotiation failed during reconnect", zap.Error(err))
			if i >= 3 && !sleepOrStop(time.Duration(i-2)*time.Second) {
				return
			}
			continue
		}

		// Commit new state under mu (fast — no dials/sleeps here).
		c.mu.Lock()
		if !c.running || c.stopChClosedLocked() {
			c.mu.Unlock()
			transport.Close()
			return
		}
		if c.refreshStop != nil {
			close(c.refreshStop)
		}
		c.refreshStop = make(chan struct{})
		refreshStop := c.refreshStop
		c.negotiator = negotiator
		c.transport = transport
		c.handshake = handshake
		// The tunnel is NOT recreated: it runs on the chanSet and survives
		// transport swaps (extras kept it pumping during the rebuild).
		c.mu.Unlock()

		negotiator.SetMonitorStop(refreshStop)
		go negotiator.MonitorChannels(c.config.Channels.HealthCheck)
		go negotiator.ProactiveRefresh(refreshStop)
		transport.SetKeepaliveJitter(c.config.Client.KeepaliveJitter)
		transport.StartKeepalive(15 * time.Second)

		if closeExtras {
			// Fresh sessions for every extra port after a full recovery.
			c.closeExtraConnsLocked()
		}
		// Reconcile around main's (possibly new) endpoint — async so the
		// recovered main transport starts carrying traffic immediately.
		go c.reconcileDataConns()

		// Refresh routes outside mu (netstat/route are slow): re-resolves the
		// host-route gateway — covers DHCP/gateway changes after sleep/roam.
		if refreshRoutes && c.routeManager != nil {
			if err := c.routeManager.SaveAndSetup(); err != nil {
				c.logger.Warn("route refresh after reconnect failed", zap.Error(err))
			}
		}

		c.logger.Info("reconnected successfully")
		c.notify("reconnected")
		return
	}

	fail()
}

// closeExtraConnsLocked closes all extra-port connections and clears the
// slice. c.mu must be held.
func (c *Client) closeExtraConnsLocked() {
	c.extraMu.Lock()
	extras := c.extraConns
	c.extraConns = nil
	c.extraMu.Unlock()
	for _, ec := range extras {
		c.chanSet.Remove(ec.channelMgr)
		close(ec.refreshStop)
		ec.transport.Close()
	}
}

func (c *Client) Stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopLocked()
}

// stopLocked runs the shutdown sequence. c.mu must be held — reconnect's
// failure path calls this while already holding the lock (was a self-deadlock
// when it called the public Stop()).
func (c *Client) stopLocked() {
	if !c.running {
		return
	}

	c.running = false
	close(c.stopCh)

	if c.refreshStop != nil {
		close(c.refreshStop)
		c.refreshStop = nil
	}

	c.closeExtraConnsLocked()

	if c.tunnel != nil {
		c.tunnel.Stop()
	}

	if c.transport != nil {
		c.transport.Close()
	}

	c.channelMgr.CloseAll()

	if c.routeManager != nil {
		c.routeManager.Restore()
	}

	if c.tunIface != nil && !c.tunClosed {
		c.tunIface.Close()
		c.tunClosed = true
	}

	// Rotation loops of this generation exit on the closed stopCh; reset the
	// bookkeeping so a Stop→Start cycle can spawn fresh ones.
	c.rotMainStarted = false
	c.rotExtras = nil

	c.logger.Info("client stopped")
}

// IsRunning reports whether the client is in the started state (as opposed to
// IsConnected which reflects the transport — do not use IsConnected as a
// "should I start" guard: a closed transport keeps conn non-nil in some
// paths and a wedged client would look "not connected" while still holding
// the TUN and routes).
func (c *Client) IsRunning() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.running
}

// channelPlanFor maps a dialed port to its SINGLE-channel role: the group is
// split in HALF — first half READ, second half WRITE → equal R/W budget
// (8 ports →4R+4W,6 ports →3R+3W,2 ports →1R+1W). One connection = one
// channel: an ISP cut kills exactly one channel.
func (c *Client) channelPlanFor(port int, useTLS bool) (reads, writes int) {
	var group []int
	if useTLS {
		group = c.tlsPortListRaw() // role must be correct even with TLS off
	} else {
		group = append([]int{c.config.Client.ServerPort}, c.config.Client.ExtraPorts...)
	}
	n := len(group)
	for i, p := range group {
		if p == port {
			if n <= 1 {
				return 1, 0
			}
			// Equal split: first⌈n/2⌉ READ, rest WRITE (8→4+4,6→3+3,4→2+2).
			half := (n + 1) / 2
			if i < half {
				return 1, 0
			}
			return 0, 1
		}
	}
	return 1, 0 // unknown port → read-only
}

// TransportStatus is the monitor's stable port list: rows exist as long as
// the transport object does (a port mid-rebuild shows red instead of
// vanishing from the list). Connecting = planned in config but not dialed
// yet (startup / async reconcile) — shown neutral, not red.
type TransportStatus struct {
	Label      string // "SSH:2223" / "TLS:8443"
	Alive      bool
	Role       string // "R" or "W" — this port's single channel type
	Connecting bool
}

// Transports lists main + every extra connection (deduped by label).
func (c *Client) Transports() []TransportStatus {
	c.mu.RLock()
	var out []TransportStatus
	if c.transport != nil {
		port, isTLS := c.transport.Endpoint()
		_, w := c.channelPlanFor(port, isTLS)
		role := "R"
		if w > 0 {
			role = "W"
		}
		out = append(out, TransportStatus{
			Label: c.transport.Label(), Alive: c.transport.IsConnected(), Role: role,
		})
	}
	c.mu.RUnlock()

	c.extraMu.Lock()
	extras := append([]*extraConn{}, c.extraConns...)
	c.extraMu.Unlock()
	for _, ec := range extras {
		port, isTLS := ec.transport.Endpoint()
		_, w := c.channelPlanFor(port, isTLS)
		role := "R"
		if w > 0 {
			role = "W"
		}
		st := TransportStatus{
			Label: ec.transport.Label(), Alive: ec.transport.IsConnected(), Role: role,
		}
		merged := false
		for i := range out {
			if out[i].Label == st.Label {
				out[i].Alive = out[i].Alive || st.Alive
				merged = true
				break
			}
		}
		if !merged {
			out = append(out, st)
		}
	}
	// Planned ports not yet dialed (startup, async reconcile) — so the
	// monitor shows the full12-row layout from the first tick instead of
	// an empty window.
	have := map[string]bool{}
	for _, st := range out {
		have[st.Label] = true
	}
	addPlanned := func(port int, useTLS bool) {
		lbl := fmt.Sprintf("SSH:%d", port)
		if useTLS {
			lbl = fmt.Sprintf("TLS:%d", port)
		}
		if have[lbl] {
			return
		}
		_, w := c.channelPlanFor(port, useTLS)
		role := "R"
		if w > 0 {
			role = "W"
		}
		out = append(out, TransportStatus{Label: lbl, Role: role, Connecting: true})
	}
	for _, p := range c.config.Client.ExtraPorts {
		addPlanned(p, false)
	}
	if len(c.tlsPortList()) == 0 {
		// TLS off → main dials the plain server port
		addPlanned(c.config.Client.ServerPort, false)
	}
	for _, p := range c.tlsPortList() {
		addPlanned(p, true)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	return out
}

// ChannelInfo is the monitor's per-channel view across ALL transports
// (plain SSH + TLS): identity, label and lifetime.
type ChannelInfo struct {
	Key       string // unique: label|type|id
	ID        uint16
	Label     string // "SSH:2223" / "TLS:8443"
	ChType    channel.ChannelType
	CreatedAt time.Time
	Stats     channel.Stats
}

// ChannelInfo returns a snapshot of every live channel in the Set.
func (c *Client) ChannelInfo() []ChannelInfo {
	c.mu.RLock()
	set := c.chanSet
	c.mu.RUnlock()
	if set == nil {
		return nil
	}
	chans := set.AllChannels()
	out := make([]ChannelInfo, 0, len(chans))
	for _, ch := range chans {
		lbl := ch.Label
		if lbl == "" {
			lbl = "?"
		}
		out = append(out, ChannelInfo{
			Key:       fmt.Sprintf("%s|%d|%d", lbl, ch.Type, ch.ID),
			ID:        ch.ID,
			Label:     lbl,
			ChType:    ch.Type,
			CreatedAt: ch.CreatedAt,
			Stats:     ch.Stats,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Label != out[j].Label {
			return out[i].Label < out[j].Label
		}
		if out[i].ChType != out[j].ChType {
			return out[i].ChType < out[j].ChType
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (c *Client) GetStats() map[string]interface{} {
	c.mu.RLock()
	defer c.mu.RUnlock()

	stats := make(map[string]interface{})

	if c.channelMgr != nil {
		channelStats := c.channelMgr.GetStats()
		readCount, writeCount := c.channelMgr.ChannelCount()
		stats["read_channels"] = readCount
		stats["write_channels"] = writeCount
		stats["channel_stats"] = channelStats
		stats["manager_stats"] = c.channelMgr.GetManagerStats()
	}

	if c.tunnel != nil {
		dropIn, dropOut := c.tunnel.GetDropped()
		stats["dropped_in"] = dropIn
		stats["dropped_out"] = dropOut
		dq, dt := c.tunnel.GetDropDetails()
		stats["dropped_queue"] = dq
		stats["dropped_tun"] = dt
	}

	stats["running"] = c.running
	stats["connected"] = c.transport != nil && c.transport.IsConnected()

	return stats
}

// IsConnected reports whether ANY transport carries traffic — main or an
// extra port (the statusbar must not scream DISCONNECTED while SSH extras
// keep the tunnel alive after the ISP kills TLS). The reconnect monitor
// watches the main transport directly, so a dead main still triggers
// recovery even while this returns true.
func (c *Client) IsConnected() bool {
	c.mu.RLock()
	if c.transport != nil && c.transport.IsConnected() {
		c.mu.RUnlock()
		return true
	}
	c.mu.RUnlock()

	c.extraMu.Lock()
	defer c.extraMu.Unlock()
	for _, ec := range c.extraConns {
		if ec.transport != nil && ec.transport.IsConnected() {
			return true
		}
	}
	return false
}

func computePeerAddr(addr string) string {
	parts := net.ParseIP(addr).To4()
	if parts == nil {
		return addr
	}
	parts[3] = 1
	return parts.String()
}

// FetchServerConfig opens a "config-req" channel to the server and reads
// back its RemoteConfig JSON. Returns the raw JSON (caller merges/saves).
func (c *Client) FetchServerConfig() ([]byte, error) {
	c.mu.RLock()
	tr := c.transport
	c.mu.RUnlock()
	if tr == nil || !tr.IsConnected() {
		return nil, fmt.Errorf("not connected")
	}
	sc := tr.GetConnection()
	if sc == nil {
		return nil, fmt.Errorf("no ssh connection")
	}
	ch, reqs, err := sc.OpenChannel("config-req", nil)
	if err != nil {
		return nil, fmt.Errorf("open config-req: %w", err)
	}
	go ssh.DiscardRequests(reqs)
	defer ch.Close()
	// No SetDeadline on ssh.Channel — rely on channel close / server reply.
	data, err := io.ReadAll(ch)
	if err != nil && len(data) == 0 {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return data, nil
}
