package ssh

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nnip7777/ssh-vpn/internal/channel"
	"github.com/nnip7777/ssh-vpn/internal/config"
	"github.com/nnip7777/ssh-vpn/internal/protocol"
	"github.com/nnip7777/ssh-vpn/internal/tun"
	utls "github.com/refraction-networking/utls"
	"go.uber.org/zap"
	"golang.org/x/crypto/ssh"
)

// tuning holds runtime buffer sizes from config (0 = defaults applied at
// NewServer / dial time). Set once at startup via ApplyTuning.
var tuning = struct {
	fromTUN, writeCh, perChan int
	tcpRd, tcpWr              int
}{fromTUN: 32, writeCh: 16, perChan: 16, tcpRd: 256 << 10, tcpWr: 256 << 10}

// ApplyTuning sets buffer sizes from config.Tuning (call once at startup).
func ApplyTuning(t config.TuningConfig) {
	if t.FromTUNQueue > 0 {
		tuning.fromTUN = t.FromTUNQueue
	}
	if t.WriteChQueue > 0 {
		tuning.writeCh = t.WriteChQueue
	}
	if t.PerChanQueue > 0 {
		tuning.perChan = t.PerChanQueue
	}
	if t.TCPReadBuf > 0 {
		tuning.tcpRd = t.TCPReadBuf
	}
	if t.TCPWriteBuf > 0 {
		tuning.tcpWr = t.TCPWriteBuf
	}
	// SSH channel window (vendor var) — must be set before channels open.
	if t.SSHWindowKB > 0 {
		ssh.SetChannelWindowSize(t.SSHWindowKB << 10)
	}
}

var serverBufPool = sync.Pool{
	New: func() interface{} {
		b := make([]byte, 0, 1600)
		return &b
	},
}

func serverGetBuf() *[]byte {
	return serverBufPool.Get().(*[]byte)
}

func serverPutBuf(b *[]byte) {
	if cap(*b) <= 1600 {
		*b = (*b)[:0]
		serverBufPool.Put(b)
	}
}

type Transport struct {
	config          *ssh.ClientConfig
	serverAddr      string
	conn            *ssh.Client
	mu              sync.RWMutex
	logger          *zap.Logger
	keepaliveStop   chan struct{}
	keepaliveJitter float64
	// F: SSH-over-TLS. tlsPort>0 dials host:tlsPort and wraps the TCP in
	// TLS (F2 mimicry: utls Chrome ClientHello + whitelisted SNI).
	tlsPort        int
	tlsFingerprint string // pinned sha256 hex; "" = TOFU on first connect
	tlsMimicry     bool
	tlsSNI         string
	tlsComputed    string // fingerprint observed during Connect (for TOFU persist)
}

func NewTransport(serverAddr string, config *ssh.ClientConfig, logger *zap.Logger) *Transport {
	return &Transport{
		config:     config,
		serverAddr: serverAddr,
		logger:     logger,
	}
}

// SetTLS enables SSH-over-TLS for this transport (F). Call before Connect.
func (t *Transport) SetTLS(port int, fingerprint string, mimicry bool, sni string) {
	t.mu.Lock()
	t.tlsPort = port
	t.tlsFingerprint = fingerprint
	t.tlsMimicry = mimicry
	t.tlsSNI = sni
	t.mu.Unlock()
}

// Label identifies this transport for the monitor: "TLS:8443" when the
// TLS port is set, otherwise "SSH:<dial port>".
func (t *Transport) Label() string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.tlsPort > 0 {
		return fmt.Sprintf("TLS:%d", t.tlsPort)
	}
	_, port, err := net.SplitHostPort(t.serverAddr)
	if err != nil {
		return "SSH"
	}
	return "SSH:" + port
}

// Endpoint returns the actually dialed port and whether TLS was used —
// the client maps it to the port's single-channel role (R or W).
func (t *Transport) Endpoint() (int, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.tlsPort > 0 {
		return t.tlsPort, true
	}
	_, portStr, err := net.SplitHostPort(t.serverAddr)
	if err != nil {
		return 0, false
	}
	p, _ := strconv.Atoi(portStr)
	return p, false
}

// TLSFingerprint returns the sha256-hex fingerprint of the server certificate
// observed during Connect (set when TOFU-pinning an unknown cert).
func (t *Transport) TLSFingerprint() string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.tlsComputed
}

func (t *Transport) Connect() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	// F: TLS mode dials the TLS port on the same host instead of the SSH port.
	dialAddr := t.serverAddr
	if t.tlsPort > 0 {
		host, _, err := net.SplitHostPort(t.serverAddr)
		if err != nil {
			return fmt.Errorf("bad server address %q: %w", t.serverAddr, err)
		}
		dialAddr = net.JoinHostPort(host, strconv.Itoa(t.tlsPort))
	}

	// A2: without a timeout a blackholed route (stale host-route after a
	// gateway change) blocked each reconnect attempt for the OS connect
	// timeout (~2 min on Darwin) while the client lock was held.
	tcpConn, err := net.DialTimeout("tcp", dialAddr, 10*time.Second)
	if err != nil {
		return fmt.Errorf("failed to dial TCP: %w", err)
	}

	if tc, ok := tcpConn.(*net.TCPConn); ok {
		tc.SetNoDelay(true)
		tc.SetKeepAlive(true)
		tc.SetKeepAlivePeriod(30 * time.Second)
		// Kernel socket buffers:2MB each way — after a path dip the SSH
		// stream restarts from a full window instead of slow-start from tiny.
		_ = tc.SetReadBuffer(tuning.tcpRd)
		_ = tc.SetWriteBuffer(tuning.tcpWr)
	}

	sshTarget := t.serverAddr
	var upper net.Conn = tcpConn
	if t.tlsPort > 0 {
		wrapped, err := t.wrapTLS(tcpConn)
		if err != nil {
			tcpConn.Close()
			return fmt.Errorf("TLS setup failed: %w", err)
		}
		upper = wrapped
		sshTarget = dialAddr // log/ssh handshake against the TLS endpoint
	}

	// Bound the SSH handshake: a hung banner/KEX (blackholed path) used to
	// block dialExtra for minutes while holding the reconcile lock — that was
	// the "channels appear only after ~2 minutes" stall.
	upper.SetDeadline(time.Now().Add(15 * time.Second))
	sshConn, chans, reqs, err := ssh.NewClientConn(upper, sshTarget, t.config)
	upper.SetDeadline(time.Time{})
	if err != nil {
		upper.Close()
		return fmt.Errorf("failed to establish SSH connection: %w", err)
	}

	t.conn = ssh.NewClient(sshConn, chans, reqs)
	t.logger.Info("connected to SSH server",
		zap.String("addr", t.serverAddr),
		zap.Int("tlsPort", t.tlsPort),
		zap.Bool("mimicry", t.tlsMimicry))
	return nil
}

// wrapTLS wraps the TCP connection in TLS and enforces the pinned
// certificate fingerprint (TOFU when none is pinned yet).
// F1: standard Go ClientHello. F2: utls HelloChrome (browser fingerprint)
// with ServerName = the whitelisted SNI domain.
func (t *Transport) wrapTLS(conn net.Conn) (net.Conn, error) {
	host, _, err := net.SplitHostPort(t.serverAddr)
	if err != nil {
		return nil, err
	}
	sni := host
	if t.tlsMimicry && t.tlsSNI != "" {
		sni = t.tlsSNI
	}

	var leafRaw []byte
	var upper net.Conn
	if t.tlsMimicry {
		u := utls.UClient(conn, &utls.Config{
			ServerName:         sni,
			InsecureSkipVerify: true, // verified via pinned fingerprint below
			NextProtos:         []string{"h2", "http/1.1"},
		}, utls.HelloChrome_Auto)
		u.SetDeadline(time.Now().Add(10 * time.Second))
		if err := u.Handshake(); err != nil {
			return nil, fmt.Errorf("utls handshake: %w", err)
		}
		u.SetDeadline(time.Time{})
		certs := u.ConnectionState().PeerCertificates
		if len(certs) == 0 {
			return nil, fmt.Errorf("TLS server sent no certificate")
		}
		leafRaw = certs[0].Raw
		upper = u
	} else {
		c := tls.Client(conn, &tls.Config{
			ServerName:         sni,
			InsecureSkipVerify: true, // verified via pinned fingerprint below
		})
		c.SetDeadline(time.Now().Add(10 * time.Second))
		if err := c.Handshake(); err != nil {
			return nil, fmt.Errorf("tls handshake: %w", err)
		}
		c.SetDeadline(time.Time{})
		certs := c.ConnectionState().PeerCertificates
		if len(certs) == 0 {
			return nil, fmt.Errorf("TLS server sent no certificate")
		}
		leafRaw = certs[0].Raw
		upper = c
	}

	sum := sha256.Sum256(leafRaw)
	fp := hex.EncodeToString(sum[:])
	if t.tlsFingerprint != "" {
		if !strings.EqualFold(t.tlsFingerprint, fp) {
			return nil, fmt.Errorf("TLS certificate fingerprint mismatch: got %s want %s", fp, t.tlsFingerprint)
		}
		t.tlsComputed = t.tlsFingerprint
	} else {
		t.tlsComputed = fp
		t.logger.Warn("TOFU: pinned TLS server certificate fingerprint",
			zap.String("fingerprint", fp), zap.String("sni", sni))
	}
	return upper, nil
}

func (t *Transport) OpenChannel(channelType string) (ssh.Channel, <-chan *ssh.Request, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.conn == nil {
		return nil, nil, fmt.Errorf("not connected")
	}

	ch, reqs, err := t.conn.OpenChannel(channelType, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to open channel: %w", err)
	}

	t.logger.Debug("opened SSH channel", zap.String("type", channelType))

	return ch, reqs, nil
}

func (t *Transport) Close() error {
	t.StopKeepalive()

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.conn != nil {
		err := t.conn.Close()
		// C9: clear the field so IsConnected() is honest after Close —
		// callers used it as a "should I start" guard and a closed-but-
		// non-nil conn made a stopped client look connected.
		t.conn = nil
		return err
	}
	return nil
}

func (t *Transport) IsConnected() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.conn != nil
}

// SetKeepaliveJitter sets the ±fraction applied to the keepalive interval
// (B: breaks the 15s metronome DPI can lock onto). Call before StartKeepalive.
func (t *Transport) SetKeepaliveJitter(jitter float64) {
	t.mu.Lock()
	t.keepaliveJitter = jitter
	t.mu.Unlock()
}

func jitterDuration(base time.Duration, jitter float64) time.Duration {
	if jitter <= 0 {
		return base
	}
	if jitter > 0.9 {
		jitter = 0.9
	}
	return time.Duration(float64(base) * (1 + (rand.Float64()*2-1)*jitter))
}

func (t *Transport) StartKeepalive(interval time.Duration) {
	t.StopKeepalive()
	t.keepaliveStop = make(chan struct{})

	go func() {
		// C9: bound SendRequest wait; but a SLOW link must not be mistaken
		// for a dead one — require2 consecutive10s timeouts before drop
		// (one timeout on a congested evening link triggered full rebuild
		// loops: reconnect → slower → timeout → reconnect…).
		const replyTimeout = 10 * time.Second
		const strikesToDrop = 2
		strikes := 0
		for {
			// B: random interval each cycle (15s ± jitter) + random payload
			// size — kills the metronome timing/size signature.
			t.mu.RLock()
			jitter := t.keepaliveJitter
			t.mu.RUnlock()
			sleep := jitterDuration(interval, jitter)
			select {
			case <-t.keepaliveStop:
				return
			case <-time.After(sleep):
			}
			t.mu.RLock()
			conn := t.conn
			t.mu.RUnlock()
			if conn == nil {
				return
			}
			type kres struct {
				ok  bool
				err error
			}
			resCh := make(chan kres, 1)
			payload := make([]byte, rand.Intn(64))
			go func() {
				ok, _, err := conn.SendRequest("keepalive@openssh.com", true, payload)
				resCh <- kres{ok, err}
			}()
			select {
			case res := <-resCh:
				strikes = 0
				if res.err != nil || !res.ok {
					t.logger.Warn("SSH keepalive failed, connection may be dead",
						zap.Error(res.err), zap.Bool("reply", res.ok))
					t.dropConn()
					return
				}
			case <-time.After(replyTimeout):
				strikes++
				t.logger.Warn("SSH keepalive reply timeout",
					zap.Int("strikes", strikes), zap.Int("need", strikesToDrop))
				if strikes >= strikesToDrop {
					t.logger.Warn("keepalive timeout repeated — dropping connection")
					t.dropConn()
					return
				}
			case <-t.keepaliveStop:
				return
			}
		}
	}()
}

// dropConn closes the live connection and clears it so IsConnected() is
// honest. Safe to call multiple times.
func (t *Transport) dropConn() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.conn != nil {
		t.conn.Close()
		t.conn = nil
	}
}

func (t *Transport) StopKeepalive() {
	if t.keepaliveStop != nil {
		close(t.keepaliveStop)
		t.keepaliveStop = nil
	}
}

func (t *Transport) GetConnection() *ssh.Client {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.conn
}

type EventStats struct {
	channelsOpened uint64
	channelsClosed uint64
	channelErrors  uint64
	tunErrors      uint64
	tunWriteErrors uint64
	sshdConns      uint64
	sshdFails      uint64
	lastFlush      time.Time
}

type Server struct {
	addr           string
	config         *ssh.ServerConfig
	listener       net.Listener
	extraListeners []net.Listener
	manager        *channel.Manager
	tunIface       *tun.Interface
	clients        map[string]*ClientSession
	mu             sync.RWMutex
	// dlGroups = client IP → download-capable sessions (stable order).
	// Rebuilt under mu at session/channel membership changes; read by
	// BroadcastToClients. See hasRead on ClientSession.
	dlGroups map[string][]*ClientSession
	logger   *zap.Logger
	toTUN          chan []byte
	fromTUN        chan []byte
	stopCh         chan struct{}
	running        bool
	stats          EventStats
	statsMu        sync.Mutex
	vpnUsers       map[string]bool
	// Download-path drop counters (diagnosis: SSH wire ≠ speedtest payload).
	dropFromTUN atomic.Uint64 // fromTUN overflow
	dropWriteCh atomic.Uint64 // per-client writeCh overflow
	dropQ       atomic.Uint64 // per-channel queue overflow
	// DownloadWriter timing: total blocked in ch.Write vs packets written.
	wrNanos atomic.Uint64 // nanoseconds blocked in ch.Write
	wrPkts  atomic.Uint64 // packets written
	// Per-stage drain timing (ns) + counts — find which stage is slow.
	bcastNanos atomic.Uint64 // BroadcastToClients: fromTUN recv → writeCh send
	bcastPkts  atomic.Uint64
	dispNanos  atomic.Uint64 // dispatcher: writeCh recv → queue send
	dispPkts   atomic.Uint64
	// F: optional SSH-over-TLS listeners (several ports), enabled/disabled
	// at runtime (hot reload of server.yaml — no server restart).
	tlsMu        sync.Mutex
	tlsListeners map[int]net.Listener
	tlsPorts     []int
}

type ClientSession struct {
	conn        *ssh.ServerConn
	channels    map[uint16]ssh.Channel
	types       map[uint16]string
	writeCh     chan []byte
	stopCh      chan struct{}
	readChs     []ssh.Channel
	channelsVer int
	isVPN       bool
	mu          sync.RWMutex
	// addr = RemoteAddr (ip:port): stable sort key for IP-group ordering.
	addr string
	// hasRead = session holds a vpn-read channel (download-capable).
	// Broadcast sends one copy per client IP across these sessions only —
	// sending to EVERY session made one device with N R-connections
	// receive N copies of each packet (×4 wire waste, TCP dropped dups).
	hasRead atomic.Bool
	// Parallel download: dispatcher hashes flow → per-channel queue; each
	// channel has its own writer so a blocked SSH window only stalls that
	// channel's flows (not head-of-line across all of them).
	dispStop chan struct{}
}

func NewServer(addr string, config *ssh.ServerConfig, manager *channel.Manager, tunIface *tun.Interface, vpnUsers []string, logger *zap.Logger) (*Server, error) {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("failed to listen: %w", err)
	}

	users := make(map[string]bool)
	for _, u := range vpnUsers {
		users[u] = true
	}

	return &Server{
		addr:     addr,
		config:   config,
		listener: listener,
		manager:  manager,
		tunIface: tunIface,
		clients:  make(map[string]*ClientSession),
		logger:   logger,
		// fromTUN = download broadcast (internet → clients); deeper queue
		// absorbs post-stall bursts so video keeps a full writeCh.
		toTUN:    make(chan []byte, 64),
		fromTUN:  make(chan []byte, tuning.fromTUN),
		stopCh:   make(chan struct{}),
		vpnUsers: users,
	}, nil
}

func (s *Server) AddListener(addr string) error {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", addr, err)
	}
	s.extraListeners = append(s.extraListeners, listener)
	s.logger.Info("added extra listener", zap.String("addr", addr))
	return nil
}

// SyncTLS reconciles the set of SSH-over-TLS listeners with ports (nil/empty
// disables all) — add/remove个别 ports without restarting the server.
func (s *Server) SyncTLS(host string, ports []int, tlsCfg *tls.Config) error {
	s.tlsMu.Lock()
	defer s.tlsMu.Unlock()
	if s.tlsListeners == nil {
		s.tlsListeners = map[int]net.Listener{}
	}

	want := map[int]bool{}
	for _, p := range ports {
		if p > 0 && p < 65536 {
			want[p] = true
		}
	}

	// close removed ports
	for p, ln := range s.tlsListeners {
		if !want[p] {
			ln.Close()
			delete(s.tlsListeners, p)
			s.logger.Info("TLS listener disabled", zap.Int("port", p))
		}
	}

	// start missing ports
	for p := range want {
		if _, ok := s.tlsListeners[p]; ok {
			continue
		}
		if tlsCfg == nil {
			return fmt.Errorf("tls config required for port %d", p)
		}
		addr := net.JoinHostPort(host, strconv.Itoa(p))
		ln, err := tls.Listen("tcp", addr, tlsCfg)
		if err != nil {
			return fmt.Errorf("tls listen %s: %w", addr, err)
		}
		s.tlsListeners[p] = ln
		go s.acceptLoop(ln)
		s.logger.Info("TLS listener enabled", zap.String("addr", addr))
	}

	s.tlsPorts = s.tlsPorts[:0]
	for p := range want {
		s.tlsPorts = append(s.tlsPorts, p)
	}
	sort.Ints(s.tlsPorts)
	return nil
}

// TLSPorts returns the active TLS ports (sorted; empty = disabled).
func (s *Server) TLSPorts() []int {
	s.tlsMu.Lock()
	defer s.tlsMu.Unlock()
	out := make([]int, len(s.tlsPorts))
	copy(out, s.tlsPorts)
	return out
}

func (s *Server) Start() {
	s.mu.Lock()
	s.running = true
	s.mu.Unlock()

	go s.readFromTUN()
	go s.writeToTUN()
	go s.statsFlusher()

	s.logger.Info("server tunnel started")
}

const statsFlushInterval = 5 * time.Minute

func (s *Server) statsFlusher() {
	ticker := time.NewTicker(statsFlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			s.flushStats()
		}
	}
}

func (s *Server) flushStats() {
	s.statsMu.Lock()
	chOpen := s.stats.channelsOpened
	chClose := s.stats.channelsClosed
	chErr := s.stats.channelErrors
	tunErr := s.stats.tunErrors
	tunWrErr := s.stats.tunWriteErrors
	sshdConn := s.stats.sshdConns
	sshdFail := s.stats.sshdFails
	s.stats = EventStats{lastFlush: time.Now()}
	s.statsMu.Unlock()

	s.logger.Info("event stats",
		zap.Uint64("ch_opened", chOpen),
		zap.Uint64("ch_closed", chClose),
		zap.Uint64("ch_errors", chErr),
		zap.Uint64("tun_errors", tunErr),
		zap.Uint64("tun_write_errors", tunWrErr),
		zap.Uint64("sshd_conns", sshdConn),
		zap.Uint64("sshd_fails", sshdFail),
		zap.Uint64("drop_from_tun", s.dropFromTUN.Swap(0)),
		zap.Uint64("drop_write_ch", s.dropWriteCh.Swap(0)),
		zap.Uint64("drop_q", s.dropQ.Swap(0)),
	)
}

func (s *Server) incStat(field string) {
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	switch field {
	case "ch_opened":
		s.stats.channelsOpened++
	case "ch_closed":
		s.stats.channelsClosed++
	case "ch_errors":
		s.stats.channelErrors++
	case "tun_errors":
		s.stats.tunErrors++
	case "tun_write_errors":
		s.stats.tunWriteErrors++
	case "sshd_conns":
		s.stats.sshdConns++
	case "sshd_fails":
		s.stats.sshdFails++
	}
}

func (s *Server) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.running {
		return
	}

	s.running = false
	close(s.stopCh)
	s.logger.Info("server tunnel stopped")
}

func (s *Server) readFromTUN() {
	for {
		select {
		case <-s.stopCh:
			return
		default:
		}

		bufp := serverGetBuf()
		buf := (*bufp)[:1500]
		n, err := s.tunIface.Read(buf)
		if err != nil {
			serverPutBuf(bufp)
			if err != io.EOF {
				s.incStat("tun_errors")
			}
			// C12: back off on TUN errors instead of hot-looping (the old
			// "fd in bad state" flood was hundreds of errors per millisecond).
			select {
			case <-s.stopCh:
				return
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}

		if n == 0 {
			serverPutBuf(bufp)
			continue
		}

		pkt := make([]byte, n)
		copy(pkt, buf[:n])
		serverPutBuf(bufp)
		// Blocking send: backpressure propagates to the kernel TUN queue
		// (fq_codel there) instead of us dropping mid-stream — drops caused
		// an inner-TCP retransmit death spiral (drop_q ~50% of packets).
		select {
		case s.fromTUN <- pkt:
		case <-s.stopCh:
			return
		}
	}
}

func (s *Server) writeToTUN() {
	for {
		select {
		case <-s.stopCh:
			return
		case pkt := <-s.toTUN:
			if _, werr := s.tunIface.Write(pkt); werr != nil {
				s.incStat("tun_write_errors")
			}
		}
	}
}

// rebuildDLGroupsLocked recomputes client IP → download-capable sessions.
// Each slice is sorted by session addr so flow-hash picks stay sticky
// across rebuilds. Call with s.mu held for writing.
func (s *Server) rebuildDLGroupsLocked() {
	g := make(map[string][]*ClientSession, len(s.clients))
	for addr, c := range s.clients {
		if !c.hasRead.Load() {
			continue
		}
		ip, _, err := net.SplitHostPort(addr)
		if err != nil {
			ip = addr
		}
		g[ip] = append(g[ip], c)
	}
	for _, list := range g {
		sort.Slice(list, func(i, j int) bool { return list[i].addr < list[j].addr })
	}
	s.dlGroups = g
}

// BroadcastToClients: one copy of each TUN packet per client DEVICE (IP),
// spread flow-pinned across that device's download sessions. Sending to
// every session (old behavior) made a single device with N R-connections
// receive N identical copies — N× wire waste, TCP silently dropped dups.
func (s *Server) BroadcastToClients() {
	var rr uint64
	for {
		select {
		case <-s.stopCh:
			return
		case pkt := <-s.fromTUN:
			t0 := time.Now()
			flow, hasFlow := channel.HashPacketFlow(pkt)
			s.mu.RLock()
			for _, sessions := range s.dlGroups {
				if len(sessions) == 0 {
					continue
				}
				idx := 0
				if len(sessions) > 1 {
					if hasFlow {
						idx = int(flow % uint32(len(sessions)))
					} else {
						idx = int(atomic.AddUint64(&rr, 1) % uint64(len(sessions)))
					}
				}
				select {
				case sessions[idx].writeCh <- pkt:
				case <-s.stopCh:
					s.mu.RUnlock()
					return
				}
			}
			s.mu.RUnlock()
			s.bcastNanos.Add(uint64(time.Since(t0)))
			s.bcastPkts.Add(1)
		}
	}
}

// framePool recycles download frames (12B header + ≤1500B payload).
var framePool = sync.Pool{
	New: func() any {
		b := make([]byte, protocol.HeaderSize+1600)
		return &b
	},
}

// downloadWriter owns ONE ssh.Channel's download path: drains its queue,
// frames, writes. A blocked channel stalls only its own flows.
func (s *Server) downloadWriter(ch ssh.Channel, q <-chan []byte, done chan<- struct{}) {
	defer close(done)
	for data := range q {
		bufp := framePool.Get().(*[]byte)
		framed := (*bufp)[:protocol.HeaderSize+len(data)]
		framed[2] = protocol.ChannelTypeRead
		framed[3] = protocol.MsgData
		binary.BigEndian.PutUint32(framed[4:8], uint32(time.Now().UnixNano()))
		binary.BigEndian.PutUint32(framed[8:12], uint32(len(data)))
		copy(framed[protocol.HeaderSize:], data)
		t0 := time.Now()
		_, err := ch.Write(framed)
		s.wrNanos.Add(uint64(time.Since(t0)))
		s.wrPkts.Add(1)
		framePool.Put(bufp)
		if err != nil {
			// Channel dead — drop remaining queue, exit.
			for range q {
			}
			return
		}
	}
}

// clientDispatcher: read writeCh once, hash flow → channel queue.
// Replaces the old single-threaded clientWriter (head-of-line blocker).
func (s *Server) clientDispatcher(client *ClientSession) {
	defer close(client.stopCh)
	defer close(client.dispStop)

	var rrIndex uint64
	var lastVer int
	// Per-channel queues keyed by position in readChs (stable sort order).
	var queues []chan []byte
	var writersDone []chan struct{}

	stopWriters := func() {
		for _, q := range queues {
			close(q)
		}
		for _, d := range writersDone {
			<-d
		}
		queues = nil
		writersDone = nil
	}
	defer stopWriters()

	for {
		select {
		case <-s.stopCh:
			return
		case data, ok := <-client.writeCh:
			if !ok {
				return
			}

			client.mu.RLock()
			ver := len(client.channels)
			if ver != lastVer {
				type rc struct {
					id uint16
					ch ssh.Channel
				}
				var tmp []rc
				for id, ch := range client.channels {
					if client.types[id] == "vpn-read" {
						tmp = append(tmp, rc{id, ch})
					}
				}
				sort.Slice(tmp, func(i, j int) bool { return tmp[i].id < tmp[j].id })
				client.readChs = client.readChs[:0]
				for _, t := range tmp {
					client.readChs = append(client.readChs, t.ch)
				}
				lastVer = ver
				// Rebuild writer set: stop old, start one per channel.
				client.mu.RUnlock()
				stopWriters()
				client.mu.RLock()
				for _, ch := range client.readChs {
					q := make(chan []byte, tuning.perChan)
					done := make(chan struct{})
					go s.downloadWriter(ch, q, done)
					queues = append(queues, q)
					writersDone = append(writersDone, done)
				}
			}
			readChs := client.readChs
			n := len(queues)
			client.mu.RUnlock()

			if n == 0 || len(readChs) == 0 {
				continue
			}
			// Flow-pinned: same flow → same queue → same channel (no
			// cross-channel reorder); non-IP falls back to round-robin.
			idx := n - 1
			if flow, ok := channel.HashPacketFlow(data); ok {
				idx = int(flow % uint32(n))
			} else {
				idx = int(atomic.AddUint64(&rrIndex, 1) % uint64(n))
			}
			t0 := time.Now()
			select {
			case queues[idx] <- data:
			case <-s.stopCh:
				return
			}
			s.dispNanos.Add(uint64(time.Since(t0)))
			s.dispPkts.Add(1)
		}
	}
}

func (s *Server) Accept() error {
	go s.acceptLoop(s.listener)

	for _, listener := range s.extraListeners {
		go s.acceptLoop(listener)
	}

	select {}
}

func (s *Server) acceptLoop(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return // listener closed on purpose (shutdown / TLS disable)
			}
			s.mu.RLock()
			closed := s.listener == nil
			s.mu.RUnlock()
			if closed {
				return
			}
			s.logger.Error("failed to accept connection", zap.Error(err))
			return
		}

		go s.handleConnection(conn)
	}
}

func (s *Server) handleConnection(netConn net.Conn) {
	if tc, ok := netConn.(*net.TCPConn); ok {
		tc.SetNoDelay(true)
		_ = tc.SetReadBuffer(tuning.tcpRd)
		_ = tc.SetWriteBuffer(tuning.tcpWr)
	}

	sshConn, chans, reqs, err := ssh.NewServerConn(netConn, s.config)
	if err != nil {
		s.incStat("sshd_fails")
		// Log handshake failures (no-common-algorithm, auth, etc.) —
		// without this the counter incremented silently and the real
		// cause was invisible in logs.
		s.logger.Warn("SSH handshake failed",
			zap.String("remote", netConn.RemoteAddr().String()),
			zap.Error(err))
		netConn.Close()
		return
	}

	defer sshConn.Close()

	client := &ClientSession{
		conn:     sshConn,
		channels: make(map[uint16]ssh.Channel),
		types:    make(map[uint16]string),
		// Per-client download queue (video path):4096 →8192 packets.
		writeCh:  make(chan []byte, tuning.writeCh),
		stopCh:   make(chan struct{}),
		dispStop: make(chan struct{}),
		isVPN:    s.vpnUsers[sshConn.User()],
		addr:     sshConn.RemoteAddr().String(),
	}

	s.mu.Lock()
	s.clients[sshConn.RemoteAddr().String()] = client
	s.rebuildDLGroupsLocked()
	s.mu.Unlock()

	go s.clientDispatcher(client)

	defer func() {
		s.mu.Lock()
		delete(s.clients, sshConn.RemoteAddr().String())
		s.rebuildDLGroupsLocked()
		s.mu.Unlock()
		close(client.writeCh)
	}()

	s.incStat("sshd_conns")
	s.logger.Info("client connected",
		zap.String("addr", sshConn.RemoteAddr().String()),
		zap.String("user", sshConn.User()))

	go func() {
		for req := range reqs {
			switch req.Type {
			case "keepalive@openssh.com":
				if req.WantReply {
					req.Reply(true, nil)
				}
			case "query-tls-port":
				// F negotiation: reply with ALL offered TLS ports (2 bytes
				// each; empty = TLS disabled on this server).
				if req.WantReply {
					ports := s.TLSPorts()
					if len(ports) > 0 {
						buf := make([]byte, 2*len(ports))
						for i, p := range ports {
							binary.BigEndian.PutUint16(buf[2*i:], uint16(p))
						}
						req.Reply(true, buf)
					} else {
						req.Reply(false, nil)
					}
				}
			default:
				if req.WantReply {
					req.Reply(false, nil)
				}
			}
		}
	}()

	handshake := NewServerHandshake(sshConn, s.logger)
	if err := handshake.DoServerHandshake(); err != nil {
		s.logger.Error("handshake failed", zap.Error(err))
		return
	}

	for newChan := range chans {
		s.handleChannel(client, newChan)
	}
}

func (s *Server) handleChannel(client *ClientSession, newChan ssh.NewChannel) {
	ch, reqs, err := newChan.Accept()
	if err != nil {
		s.logger.Error("failed to accept channel", zap.Error(err))
		return
	}

	id := uint16(len(client.channels) + 1)
	channelType := newChan.ChannelType()
	client.mu.Lock()
	client.channels[id] = ch
	client.types[id] = channelType
	client.readChs = nil
	client.mu.Unlock()

	// Download-capable: enter the session into broadcast IP groups.
	if channelType == "vpn-read" {
		client.hasRead.Store(true)
		s.mu.Lock()
		s.rebuildDLGroupsLocked()
		s.mu.Unlock()
	}

	s.incStat("ch_opened")

	if !client.isVPN {
		go s.handleNormalSSH(ch, reqs)
		return
	}

	go func() {
		for req := range reqs {
			s.handleRequest(client, id, req)
		}
	}()

	switch channelType {
	case "vpn-write":
		go s.handleChannelData(client, id, ch)
	case "config-req":
		// Client pulls remote config (tuning/ports/channels) over SSH.
		go s.handleConfigReq(ch)
	}
}

// RemoteConfig is what the server pushes to clients over "config-req".
// JSON so the client can merge it into client.yaml without a rebuild.
type RemoteConfig struct {
	ExtraPorts []int                `json:"extra_ports,omitempty"`
	TLSPorts   []int                `json:"tls_ports,omitempty"`
	MTU        int                  `json:"mtu,omitempty"`
	Channels   *ChannelsSnapshot    `json:"channels,omitempty"`
	Security   *SecuritySnapshot    `json:"security,omitempty"`
	Tuning     *config.TuningConfig `json:"tuning,omitempty"`
}

type ChannelsSnapshot struct {
	MinRead    int     `yaml:"min_read" json:"min_read"`
	MaxRead    int     `yaml:"max_read" json:"max_read"`
	MinWrite   int     `yaml:"min_write" json:"min_write"`
	MaxWrite   int     `yaml:"max_write" json:"max_write"`
	ReadRatio  float64 `yaml:"read_ratio" json:"read_ratio"`
	WriteRatio float64 `yaml:"write_ratio" json:"write_ratio"`
}

type SecuritySnapshot struct {
	Encryption  string `yaml:"encryption" json:"encryption"`
	Compression string `yaml:"compression" json:"compression"`
}

// remoteConfig payload — set once at startup from the loaded server config.
var remoteConfigPayload []byte

// SetRemoteConfig builds the JSON payload clients pull via config-req.
func SetRemoteConfig(rc RemoteConfig) {
	b, err := json.Marshal(rc)
	if err != nil {
		return
	}
	remoteConfigPayload = b
}

func (s *Server) handleConfigReq(ch ssh.Channel) {
	defer ch.Close()
	if len(remoteConfigPayload) == 0 {
		ch.Write([]byte(`{"error":"not configured"}`))
		return
	}
	ch.Write(remoteConfigPayload)
}

func (s *Server) handleRequest(client *ClientSession, channelID uint16, req *ssh.Request) {
	if req.WantReply {
		req.Reply(true, nil)
	}
}

func (s *Server) handleNormalSSH(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()

	for req := range reqs {
		switch req.Type {
		case "shell", "exec":
			if req.WantReply {
				ch.Write([]byte("Permission denied.\r\n"))
				req.Reply(false, nil)
			}
		case "keepalive@openssh.com":
			if req.WantReply {
				req.Reply(true, nil)
			}
		default:
			if req.WantReply {
				req.Reply(false, nil)
			}
		}
	}
}

func (s *Server) handleChannelData(client *ClientSession, channelID uint16, ch ssh.Channel) {
	defer func() {
		client.mu.Lock()
		delete(client.channels, channelID)
		client.readChs = nil
		client.mu.Unlock()
		ch.Close()
	}()

	s.incStat("ch_opened")

	// Framed read: exact IP packet boundaries (raw stream reads coalesced
	// two packets under load → invalid frames → TCP retransmit storms).
	for {
		pkt, err := protocol.ReadPacket(ch)
		if err != nil {
			if err != io.EOF {
				s.incStat("ch_errors")
			}
			s.incStat("ch_closed")
			return
		}
		if pkt.MsgType != protocol.MsgData {
			continue
		}
		select {
		case s.toTUN <- pkt.Data:
		default:
		}
	}
}

func (s *Server) Close() error {
	s.Stop()
	s.SyncTLS("", nil, nil)

	s.mu.Lock()
	defer s.mu.Unlock()

	for addr, client := range s.clients {
		client.conn.Close()
		delete(s.clients, addr)
	}
	s.rebuildDLGroupsLocked()

	return s.listener.Close()
}

func (s *Server) GetClientCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.clients)
}

// Drop accessors for /stats (monotonic; caller diffs or reads absolute).
func (s *Server) DropFromTUN() uint64 { return s.dropFromTUN.Load() }
func (s *Server) DropWriteCh() uint64 { return s.dropWriteCh.Load() }
func (s *Server) DropQ() uint64       { return s.dropQ.Load() }

// DepthFromTUN = current backlog in the download ingress queue (bufferbloat gauge).
func (s *Server) DepthFromTUN() int { return len(s.fromTUN) }

// WriteStats returns avg milliseconds blocked in ch.Write and packet count.
func (s *Server) WriteStats() (avgMs float64, pkts uint64) {
	n := s.wrPkts.Load()
	if n == 0 {
		return 0, 0
	}
	return float64(s.wrNanos.Load()) / float64(n) / 1e6, n
}

// StageStats: avg ms for broadcast (fromTUN→writeCh) and dispatcher (writeCh→queue).
func (s *Server) StageStats() (bcastMs, dispMs float64, bpkts, dpkts uint64) {
	bpkts = s.bcastPkts.Load()
	dpkts = s.dispPkts.Load()
	if bpkts > 0 {
		bcastMs = float64(s.bcastNanos.Load()) / float64(bpkts) / 1e6
	}
	if dpkts > 0 {
		dispMs = float64(s.dispNanos.Load()) / float64(dpkts) / 1e6
	}
	return
}

// QueueDepths: live fill levels for every download-path queue (the
// «наполненность» gauge — full queue = drain slower than ingress).
func (s *Server) QueueDepths() map[string]int {
	d := map[string]int{
		"from_tun": len(s.fromTUN),
		"to_tun":   len(s.toTUN),
	}
	s.mu.RLock()
	i := 0
	for _, c := range s.clients {
		d[fmt.Sprintf("write_ch_%d", i)] = len(c.writeCh)
		i++
	}
	s.mu.RUnlock()
	return d
}

// RequestSpeedtest opens a "speedtest-ctrl" channel to a VPN client
// (payload = JSON request in ExtraData) and reads its JSON reply until EOF.
// Client runs the actual TCP test against the speedtest listener.
// Each TCP connection is a separate ssh.ServerConn; the speedtest handler
// may only be registered on some of them — try every VPN conn until one
// accepts the channel type.
func (s *Server) RequestSpeedtest(payload []byte, timeout time.Duration) ([]byte, error) {
	s.mu.RLock()
	var targets []*ClientSession
	for _, c := range s.clients {
		if c.isVPN && c.conn != nil {
			targets = append(targets, c)
		}
	}
	s.mu.RUnlock()
	if len(targets) == 0 {
		return nil, fmt.Errorf("no VPN client connected")
	}

	type res struct {
		data []byte
		err  error
	}
	var lastErr error
	for i, target := range targets {
		done := make(chan res, 1)
		go func(conn *ssh.ServerConn) {
			ch, reqs, err := conn.OpenChannel("speedtest-ctrl", payload)
			if err != nil {
				done <- res{nil, fmt.Errorf("open speedtest channel: %w", err)}
				return
			}
			go ssh.DiscardRequests(reqs)
			defer ch.Close()
			data, err := io.ReadAll(ch)
			done <- res{data, err}
		}(target.conn)

		select {
		case r := <-done:
			if r.err != nil {
				lastErr = r.err
				s.logger.Warn("speedtest-ctrl try failed",
					zap.Int("i", i), zap.String("addr", target.conn.RemoteAddr().String()),
					zap.Error(r.err))
				continue // unknown channel type on this conn — try next
			}
			if len(r.data) == 0 {
				lastErr = fmt.Errorf("empty speedtest reply")
				continue
			}
			s.logger.Info("speedtest-ctrl ok", zap.Int("i", i),
				zap.String("addr", target.conn.RemoteAddr().String()),
				zap.Int("bytes", len(r.data)))
			return r.data, nil
		case <-time.After(timeout):
			return nil, fmt.Errorf("speedtest request timeout")
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no VPN client accepted speedtest-ctrl")
	}
	return nil, lastErr
}

func (s *Server) WaitForShutdown(timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		select {
		case <-timer.C:
			return fmt.Errorf("shutdown timeout")
		default:
			if s.GetClientCount() == 0 {
				return nil
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
}
