package ssh

import (
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nnip7777/ssh-vpn/internal/channel"
	"github.com/nnip7777/ssh-vpn/internal/tun"
	"go.uber.org/zap"
	"golang.org/x/crypto/ssh"
)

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
	config        *ssh.ClientConfig
	serverAddr    string
	conn          *ssh.Client
	mu            sync.RWMutex
	logger        *zap.Logger
	keepaliveStop chan struct{}
}

func NewTransport(serverAddr string, config *ssh.ClientConfig, logger *zap.Logger) *Transport {
	return &Transport{
		config:     config,
		serverAddr: serverAddr,
		logger:     logger,
	}
}

func (t *Transport) Connect() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	// A2: without a timeout a blackholed route (stale host-route after a
	// gateway change) blocked each reconnect attempt for the OS connect
	// timeout (~2 min on Darwin) while the client lock was held.
	tcpConn, err := net.DialTimeout("tcp", t.serverAddr, 10*time.Second)
	if err != nil {
		return fmt.Errorf("failed to dial TCP: %w", err)
	}

	if tc, ok := tcpConn.(*net.TCPConn); ok {
		tc.SetNoDelay(true)
		tc.SetKeepAlive(true)
		tc.SetKeepAlivePeriod(30 * time.Second)
	}

	sshConn, chans, reqs, err := ssh.NewClientConn(tcpConn, t.serverAddr, t.config)
	if err != nil {
		tcpConn.Close()
		return fmt.Errorf("failed to establish SSH connection: %w", err)
	}

	t.conn = ssh.NewClient(sshConn, chans, reqs)
	t.logger.Info("connected to SSH server", zap.String("addr", t.serverAddr))
	return nil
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

func (t *Transport) StartKeepalive(interval time.Duration) {
	t.StopKeepalive()
	t.keepaliveStop = make(chan struct{})

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-t.keepaliveStop:
				return
			case <-ticker.C:
				t.mu.RLock()
				conn := t.conn
				t.mu.RUnlock()
				if conn == nil {
					return
				}
				// C9: SendRequest waits for the reply with no timeout of its
				// own — on a blackholed connection it blocked forever and the
				// conn was never marked dead. Bound the wait to 5s.
				type kres struct {
					ok  bool
					err error
				}
				resCh := make(chan kres, 1)
				go func() {
					ok, _, err := conn.SendRequest("keepalive@openssh.com", true, nil)
					resCh <- kres{ok, err}
				}()
				select {
				case res := <-resCh:
					if res.err != nil || !res.ok {
						t.logger.Warn("SSH keepalive failed, connection may be dead",
							zap.Error(res.err), zap.Bool("reply", res.ok))
						t.dropConn()
						return
					}
				case <-time.After(5 * time.Second):
					t.logger.Warn("SSH keepalive reply timeout, dropping connection")
					t.dropConn()
					return
				case <-t.keepaliveStop:
					return
				}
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
	logger         *zap.Logger
	toTUN          chan []byte
	fromTUN        chan []byte
	stopCh         chan struct{}
	running        bool
	stats          EventStats
	statsMu        sync.Mutex
	vpnUsers       map[string]bool
}

type ClientSession struct {
	conn       *ssh.ServerConn
	channels   map[uint16]ssh.Channel
	types      map[uint16]string
	writeCh    chan []byte
	stopCh     chan struct{}
	readChs    []ssh.Channel
	channelsVer int
	isVPN      bool
	mu         sync.RWMutex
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
		toTUN:    make(chan []byte, 8192),
		fromTUN:  make(chan []byte, 8192),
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
		select {
		case s.fromTUN <- pkt:
		default:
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

func (s *Server) BroadcastToClients() {
	for {
		select {
		case <-s.stopCh:
			return
		case pkt := <-s.fromTUN:
			s.mu.RLock()
			for _, client := range s.clients {
				select {
				case client.writeCh <- pkt:
				default:
				}
			}
			s.mu.RUnlock()
		}
	}
}

func (s *Server) clientWriter(client *ClientSession) {
	defer close(client.stopCh)
	var rrIndex uint64
	var lastVer int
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
				client.readChs = client.readChs[:0]
				for id, ch := range client.channels {
					if client.types[id] == "vpn-read" {
						client.readChs = append(client.readChs, ch)
					}
				}
				lastVer = ver
			}
			readChs := client.readChs
			client.mu.RUnlock()

			if len(readChs) > 0 {
				idx := atomic.AddUint64(&rrIndex, 1) % uint64(len(readChs))
				readChs[idx].Write(data)
			}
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
	}

	sshConn, chans, reqs, err := ssh.NewServerConn(netConn, s.config)
	if err != nil {
		s.incStat("sshd_fails")
		netConn.Close()
		return
	}

	defer sshConn.Close()

	client := &ClientSession{
		conn:     sshConn,
		channels: make(map[uint16]ssh.Channel),
		types:    make(map[uint16]string),
		writeCh:  make(chan []byte, 4096),
		stopCh:   make(chan struct{}),
		isVPN:    s.vpnUsers[sshConn.User()],
	}

	s.mu.Lock()
	s.clients[sshConn.RemoteAddr().String()] = client
	s.mu.Unlock()

	go s.clientWriter(client)

	defer func() {
		s.mu.Lock()
		delete(s.clients, sshConn.RemoteAddr().String())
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

	if channelType == "vpn-write" {
		go s.handleChannelData(client, id, ch)
	}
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

	buf := make([]byte, 32*1024)
	for {
		n, err := ch.Read(buf)
		if err != nil {
			if err != io.EOF {
				s.incStat("ch_errors")
			}
			s.incStat("ch_closed")
			return
		}

		if n > 0 {
			pkt := make([]byte, n)
			copy(pkt, buf[:n])
			select {
			case s.toTUN <- pkt:
			default:
			}
		}
	}
}

func (s *Server) Close() error {
	s.Stop()

	s.mu.Lock()
	defer s.mu.Unlock()

	for addr, client := range s.clients {
		client.conn.Close()
		delete(s.clients, addr)
	}

	return s.listener.Close()
}

func (s *Server) GetClientCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.clients)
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
