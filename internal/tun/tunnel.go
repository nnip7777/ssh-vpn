package tun

import (
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nnip7777/ssh-vpn/internal/balancer"
	"github.com/nnip7777/ssh-vpn/internal/channel"
	"github.com/nnip7777/ssh-vpn/internal/compress"
	"go.uber.org/zap"
)

var bufPool = sync.Pool{
	New: func() interface{} {
		b := make([]byte, 0, 1600)
		return &b
	},
}

func getBuf() *[]byte {
	return bufPool.Get().(*[]byte)
}

func putBuf(b *[]byte) {
	if cap(*b) <= 1600 {
		*b = (*b)[:0]
		bufPool.Put(b)
	}
}

type Tunnel struct {
	iface      *Interface
	channels   channel.Provider
	balancer   *balancer.Balancer
	compressor compress.Compressor
	mtu        int
	logger     *zap.Logger
	mu         sync.RWMutex
	running    bool
	stopCh     chan struct{}

	toChannels   chan []byte
	fromChannels chan []byte
	dlQ          int // download queue depth (for worker split)

	droppedIn  uint64 // local TUN → tunnel queue full (upload)
	droppedOut uint64 // tunnel → channel write errors (upload)
	// Split DROP_OUT so the next diagnosis is exact:
	droppedQueue uint64 // download: fromChannels overflow (drain too slow)
	tunWriteDrop uint64 // download: TUN write failed even after retries
}

// Packet-queue depths. Download (fromChannels) is the video stall cushion:
// a ~1s path hiccup at8 Mbit ≈1 MB ≈700 packets —16k slots absorb bursts
// after a dip without dropping (player keeps getting fed from the queue).
const (
	downloadQueueDepth = 32
	uploadQueueDepth   = 512
)

// NewTunnel takes a channel.Provider — *channel.Set (desktop: main +
// extra-port + TLS transports) or a bare *channel.Manager (mobile).
// dlQ/ulQ = download/upload queue depths (0 = built-in default).
func NewTunnel(iface *Interface, channels channel.Provider, compressor compress.Compressor, mtu int, dlQ, ulQ int, logger *zap.Logger) *Tunnel {
	if dlQ <= 0 {
		dlQ = downloadQueueDepth
	}
	if ulQ <= 0 {
		ulQ = uploadQueueDepth
	}
	bal := balancer.NewBalancer(channels, balancer.StrategyWeightedRoundRobin, logger)
	return &Tunnel{
		iface:        iface,
		channels:     channels,
		balancer:     bal,
		compressor:   compressor,
		mtu:          mtu,
		logger:       logger,
		stopCh:       make(chan struct{}),
		toChannels:   make(chan []byte, ulQ),
		fromChannels: make(chan []byte, dlQ),
		dlQ:          dlQ,
	}
}

func (t *Tunnel) Start() error {
	t.mu.Lock()
	t.running = true
	t.mu.Unlock()

	t.logger.Info("starting tunnel",
		zap.String("tun", t.iface.Name()),
		zap.Int("mtu", t.mtu))

	go t.readFromTUN()
	go t.writeToTUN()
	go t.readFromChannels()
	go t.writeToChannels()

	return nil
}

func (t *Tunnel) Stop() {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.running {
		return
	}

	t.running = false
	close(t.stopCh)
	t.logger.Info("tunnel stopped")
}

func (t *Tunnel) readFromTUN() {
	for {
		select {
		case <-t.stopCh:
			return
		default:
		}

		bufp := getBuf()
		buf := (*bufp)[:t.mtu+100]
		n, err := t.iface.Read(buf)
		if err != nil {
			putBuf(bufp)
			if err != io.EOF {
				t.logger.Error("failed to read from TUN", zap.Error(err))
			}
			// C12: a broken TUN used to `continue` immediately — hot loop at
			// 100% CPU with log spam (same pattern as the server-side "fd in
			// bad state" flood). Back off, but stay stoppable.
			select {
			case <-t.stopCh:
				return
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}

		if n == 0 {
			putBuf(bufp)
			continue
		}

		pkt := make([]byte, n)
		copy(pkt, buf[:n])
		putBuf(bufp)
		select {
		case t.toChannels <- pkt:
		default:
			atomic.AddUint64(&t.droppedIn, 1)
		}
	}
}

func (t *Tunnel) writeToTUN() {
	// Parallel drain: a single utun writer serializes all download packets
	// and back-pressures the whole SSH window (server drop_q climbs, inner
	// TCP retransmits). N workers, flow-pinned so one TCP stream stays in
	// order; different flows go in parallel.
	const workers = 4
	queues := make([]chan []byte, workers)
	for i := range queues {
		queues[i] = make(chan []byte, t.dlQ/workers)
		go t.tunWriter(queues[i])
	}

	var rr uint64
	for {
		select {
		case <-t.stopCh:
			for _, q := range queues {
				close(q)
			}
			return
		case pkt := <-t.fromChannels:
			idx := int(atomic.AddUint64(&rr, 1) % workers)
			if flow, ok := channel.HashPacketFlow(pkt); ok {
				idx = int(flow % workers)
			}
			select {
			case queues[idx] <- pkt:
			case <-t.stopCh:
				return
			}
		}
	}
}

func (t *Tunnel) tunWriter(q <-chan []byte) {
	for pkt := range q {
		var err error
		for attempt := 0; attempt < 3; attempt++ {
			if _, err = t.iface.Write(pkt); err == nil {
				break
			}
			select {
			case <-t.stopCh:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
		if err != nil {
			atomic.AddUint64(&t.tunWriteDrop, 1)
			t.logger.Error("failed to write to TUN", zap.Error(err))
		}
	}
}

func (t *Tunnel) writeToChannels() {
	for {
		select {
		case <-t.stopCh:
			return
		case pkt := <-t.toChannels:
			n, err := t.balancer.Write(pkt)
			if err != nil {
				atomic.AddUint64(&t.droppedOut, 1)
			}
			_ = n
		}
	}
}

func (t *Tunnel) readFromChannels() {
	channels := t.channels.GetReadChannels()
	for _, ch := range channels {
		go t.readFromChannel(ch)
	}

	for {
		select {
		case <-t.stopCh:
			return
		case <-time.After(500 * time.Millisecond):
			newChannels := t.channels.GetReadChannels()
			for _, ch := range newChannels {
				found := false
				for _, existing := range channels {
					if existing == ch {
						found = true
						break
					}
				}
				if !found {
					channels = append(channels, ch)
					go t.readFromChannel(ch)
				}
			}

			alive := channels[:0]
			for _, ch := range channels {
				if ch.IsHealthy(60 * time.Second) {
					alive = append(alive, ch)
				}
			}
			channels = alive
		}
	}
}

func (t *Tunnel) readFromChannel(ch *channel.Channel) {
	// Remove the channel from the Set when the reader exits — otherwise
	// dead channels linger in the monitor until the next reconnect.
	defer t.channels.Drop(ch)
	for {
		bufp := getBuf()
		buf := (*bufp)[:t.mtu+100]
		n, err := ch.Read(buf)
		if err != nil {
			putBuf(bufp)
			if err != io.EOF {
				t.logger.Error("failed to read from channel",
					zap.Uint16("channel_id", ch.ID),
					zap.Error(err))
			}
			return
		}

		if n == 0 {
			putBuf(bufp)
			continue
		}

		pkt := make([]byte, n)
		copy(pkt, buf[:n])
		putBuf(bufp)
		// Blocking: backpressure to SSH channel window instead of dropping
		// (drops caused inner-TCP retransmit storms — queue=367 per test).
		select {
		case t.fromChannels <- pkt:
		case <-t.stopCh:
			return
		}
	}
}

func (t *Tunnel) IsRunning() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.running
}

func (t *Tunnel) GetDropped() (in, out uint64) {
	return atomic.LoadUint64(&t.droppedIn), atomic.LoadUint64(&t.droppedOut)
}

// GetDropDetails exposes the split download-side drop counters.
func (t *Tunnel) GetDropDetails() (queue, tunWrite uint64) {
	return atomic.LoadUint64(&t.droppedQueue), atomic.LoadUint64(&t.tunWriteDrop)
}

type TunnelPool struct {
	tunnels []*Tunnel
	mu      sync.RWMutex
	logger  *zap.Logger
}

func NewTunnelPool(logger *zap.Logger) *TunnelPool {
	return &TunnelPool{
		tunnels: make([]*Tunnel, 0),
		logger:  logger,
	}
}

func (p *TunnelPool) Add(tunnel *Tunnel) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tunnels = append(p.tunnels, tunnel)
}

func (p *TunnelPool) Remove(tunnel *Tunnel) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for i, t := range p.tunnels {
		if t == tunnel {
			t.Stop()
			p.tunnels = append(p.tunnels[:i], p.tunnels[i+1:]...)
			return
		}
	}
}

func (p *TunnelPool) StartAll() {
	p.mu.RLock()
	defer p.mu.RUnlock()

	for _, tunnel := range p.tunnels {
		if err := tunnel.Start(); err != nil {
			p.logger.Error("failed to start tunnel", zap.Error(err))
		}
	}
}

func (p *TunnelPool) StopAll() {
	p.mu.RLock()
	defer p.mu.RUnlock()

	for _, tunnel := range p.tunnels {
		tunnel.Stop()
	}
}

type RouteEntry struct {
	Dest    *net.IPNet
	Gateway net.IP
	Metric  int
}

type RouteTable struct {
	routes []RouteEntry
	mu     sync.RWMutex
}

func NewRouteTable() *RouteTable {
	return &RouteTable{
		routes: make([]RouteEntry, 0),
	}
}

func (rt *RouteTable) AddRoute(dest *net.IPNet, gateway net.IP, metric int) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.routes = append(rt.routes, RouteEntry{
		Dest:    dest,
		Gateway: gateway,
		Metric:  metric,
	})
}

func (rt *RouteTable) RemoveRoute(dest *net.IPNet) {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	for i, route := range rt.routes {
		if route.Dest.String() == dest.String() {
			rt.routes = append(rt.routes[:i], rt.routes[i+1:]...)
			return
		}
	}
}

func (rt *RouteTable) MatchRoute(dest net.IP) *RouteEntry {
	rt.mu.RLock()
	defer rt.mu.RUnlock()

	var best *RouteEntry
	for i := range rt.routes {
		if rt.routes[i].Dest.Contains(dest) {
			if best == nil || rt.routes[i].Metric < best.Metric {
				best = &rt.routes[i]
			}
		}
	}
	return best
}

func (rt *RouteTable) GetRoutes() []RouteEntry {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	routes := make([]RouteEntry, len(rt.routes))
	copy(routes, rt.routes)
	return routes
}
