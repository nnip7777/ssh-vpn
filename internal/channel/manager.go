package channel

import (
	"encoding/binary"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nnip7777/ssh-vpn/internal/protocol"

	"go.uber.org/zap"
)

type ChannelType uint8

const (
	ChannelRead    ChannelType = 0x01
	ChannelWrite   ChannelType = 0x02
	ChannelControl ChannelType = 0x03
)

type State int32

const (
	StateIdle     State = 0
	StateActive   State = 1
	StateDegraded State = 2
	StateFailed   State = 3
)

type Stats struct {
	Type         ChannelType
	BytesSent    uint64
	BytesRecv    uint64
	PacketsSent  uint64
	PacketsRecv  uint64
	Errors       uint64
	Retransmits  uint64
	Dropped      uint64
	Latency      time.Duration
	PacketLoss   float64
	LastActivity time.Time
}

type Channel struct {
	ID     uint16
	Type   ChannelType
	Reader io.ReadCloser
	Writer io.WriteCloser
	State  State
	Weight float64
	Stats  Stats
	// Label identifies the owning transport ("SSH:2223", "TLS:8443") —
	// shown in the monitor so SSH and TLS channels are distinguishable.
	Label string
	// CreatedAt is the channel lifetime start (monitor shows uptime).
	CreatedAt time.Time

	writeSeq uint32 // framed-packet sequence (debug/telemetry)

	mu     sync.RWMutex
	closed bool
	logger *zap.Logger
}

func NewChannel(id uint16, channelType ChannelType, reader io.ReadCloser, writer io.WriteCloser, logger *zap.Logger) *Channel {
	return &Channel{
		ID:        id,
		Type:      channelType,
		Reader:    reader,
		Writer:    writer,
		State:     StateIdle,
		Weight:    1.0,
		CreatedAt: time.Now(),
		logger:    logger,
		Stats: Stats{
			LastActivity: time.Now(),
		},
	}
}

// Read returns EXACTLY one framed payload. SSH channels are byte streams:
// a raw Read can coalesce two IP packets into one buffer (or truncate one),
// corrupting the TUN stream → mass TCP retransmits. protocol.ReadPacket
// restores packet boundaries regardless of how the stream chunks arrive.
func (c *Channel) Read(p []byte) (int, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.closed {
		return 0, io.ErrClosedPipe
	}

	for {
		pkt, err := protocol.ReadPacket(c.Reader)
		if err != nil {
			if err != io.EOF && err != io.ErrClosedPipe {
				atomic.AddUint64(&c.Stats.Errors, 1)
			}
			return 0, err
		}
		if pkt.MsgType != protocol.MsgData {
			continue // ignore unknown in-band types
		}
		n := copy(p, pkt.Data)
		atomic.AddUint64(&c.Stats.BytesRecv, uint64(len(pkt.Data)))
		atomic.AddUint64(&c.Stats.PacketsRecv, 1)
		c.Stats.LastActivity = time.Now()
		return n, nil
	}
}

// Write frames the payload (12-byte protocol header + data) in a SINGLE
// write so the peer's ReadPacket sees exact packet boundaries. On ANY
// short/failed write the framed stream is corrupt — the channel must be
// dropped (caller must NOT resend: a duplicate prefix would corrupt the
// stream far worse than one lost packet, which TCP recovers cleanly).
func (c *Channel) Write(p []byte) (int, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.closed {
		return 0, io.ErrClosedPipe
	}

	framed := make([]byte, protocol.HeaderSize+len(p))
	binary.BigEndian.PutUint16(framed[0:2], c.ID)
	framed[2] = uint8(c.Type)
	framed[3] = protocol.MsgData
	binary.BigEndian.PutUint32(framed[4:8], atomic.AddUint32(&c.writeSeq, 1))
	binary.BigEndian.PutUint32(framed[8:12], uint32(len(p)))
	copy(framed[protocol.HeaderSize:], p)

	n, err := c.Writer.Write(framed)
	if err != nil || n < len(framed) {
		atomic.AddUint64(&c.Stats.Errors, 1)
		if err == nil {
			err = io.ErrShortWrite
		}
		return 0, err
	}
	atomic.AddUint64(&c.Stats.BytesSent, uint64(len(p)))
	atomic.AddUint64(&c.Stats.PacketsSent, 1)
	c.Stats.LastActivity = time.Now()
	return len(p), nil
}

func (c *Channel) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return nil
	}

	c.closed = true
	c.State = StateFailed

	var errs []error
	if err := c.Reader.Close(); err != nil {
		errs = append(errs, err)
	}
	if err := c.Writer.Close(); err != nil {
		errs = append(errs, err)
	}

	if len(errs) > 0 {
		return errs[0]
	}
	return nil
}

// IsHealthy: idle ≠ dead. A VPN channel may legitimately carry no packets
// for minutes (paused video, write-leg quiet) — killing it after timeout
// (was30s) mid-session collapsed throughput and made TV show «плохая сеть»
// ~30s after start. Dead transports are detected by SSH keepalive + Read
// errors → Drop; this only reports closed/failed wrappers.
// timeout is kept for call-site compatibility and ignored.
func (c *Channel) IsHealthy(timeout time.Duration) bool {
	_ = timeout
	c.mu.RLock()
	defer c.mu.RUnlock()
	return !c.closed && c.State != StateFailed
}

func (c *Channel) GetStats() Stats {
	return Stats{
		BytesSent:    atomic.LoadUint64(&c.Stats.BytesSent),
		BytesRecv:    atomic.LoadUint64(&c.Stats.BytesRecv),
		PacketsSent:  atomic.LoadUint64(&c.Stats.PacketsSent),
		PacketsRecv:  atomic.LoadUint64(&c.Stats.PacketsRecv),
		Errors:       atomic.LoadUint64(&c.Stats.Errors),
		Retransmits:  atomic.LoadUint64(&c.Stats.Retransmits),
		Dropped:      atomic.LoadUint64(&c.Stats.Dropped),
		Latency:      c.Stats.Latency,
		PacketLoss:   c.Stats.PacketLoss,
		LastActivity: c.Stats.LastActivity,
	}
}

type Manager struct {
	ReadChannels   []*Channel
	WriteChannels  []*Channel
	ControlChannel *Channel

	readMu    sync.RWMutex
	writeMu   sync.RWMutex
	controlMu sync.RWMutex

	readIndex  uint64
	writeIndex uint64

	MinRead    int
	MaxRead    int
	MinWrite   int
	MaxWrite   int
	ReadRatio  float64
	WriteRatio float64

	HealthCheck time.Duration
	Timeout     time.Duration
	logger      *zap.Logger

	TotalCreated uint64
	TotalClosed  uint64
	CreatedAt    time.Time
}

func NewManager(minRead, maxRead, minWrite, maxWrite int, readRatio, writeRatio float64, healthCheck, timeout time.Duration, logger *zap.Logger) *Manager {
	return &Manager{
		ReadChannels:  make([]*Channel, 0, maxRead),
		WriteChannels: make([]*Channel, 0, maxWrite),
		MinRead:       minRead,
		MaxRead:       maxRead,
		MinWrite:      minWrite,
		MaxWrite:      maxWrite,
		ReadRatio:     readRatio,
		WriteRatio:    writeRatio,
		HealthCheck:   healthCheck,
		Timeout:       timeout,
		logger:        logger,
		CreatedAt:     time.Now(),
	}
}

func (m *Manager) AddChannel(ch *Channel) {
	atomic.AddUint64(&m.TotalCreated, 1)
	switch ch.Type {
	case ChannelRead:
		m.readMu.Lock()
		m.ReadChannels = append(m.ReadChannels, ch)
		m.readMu.Unlock()
		m.logger.Info("added read channel",
			zap.Uint16("id", ch.ID),
			zap.Int("total", len(m.ReadChannels)))
	case ChannelWrite:
		m.writeMu.Lock()
		m.WriteChannels = append(m.WriteChannels, ch)
		m.writeMu.Unlock()
		m.logger.Info("added write channel",
			zap.Uint16("id", ch.ID),
			zap.Int("total", len(m.WriteChannels)))
	case ChannelControl:
		m.controlMu.Lock()
		m.ControlChannel = ch
		m.controlMu.Unlock()
		m.logger.Info("set control channel", zap.Uint16("id", ch.ID))
	}
}

func (m *Manager) RemoveChannel(id uint16) {
	atomic.AddUint64(&m.TotalClosed, 1)
	m.readMu.Lock()
	for i, ch := range m.ReadChannels {
		if ch.ID == id {
			m.ReadChannels = append(m.ReadChannels[:i], m.ReadChannels[i+1:]...)
			ch.Close()
			break
		}
	}
	m.readMu.Unlock()

	m.writeMu.Lock()
	for i, ch := range m.WriteChannels {
		if ch.ID == id {
			m.WriteChannels = append(m.WriteChannels[:i], m.WriteChannels[i+1:]...)
			ch.Close()
			break
		}
	}
	m.writeMu.Unlock()
}

// Drop removes and closes ch matched by POINTER — IDs are only unique
// within one manager, so a Set of managers must not remove by ID.
func (m *Manager) Drop(ch *Channel) {
	if ch == nil {
		return
	}
	atomic.AddUint64(&m.TotalClosed, 1)
	switch ch.Type {
	case ChannelRead:
		m.readMu.Lock()
		for i, x := range m.ReadChannels {
			if x == ch {
				m.ReadChannels = append(m.ReadChannels[:i], m.ReadChannels[i+1:]...)
				ch.Close()
				break
			}
		}
		m.readMu.Unlock()
	case ChannelWrite:
		m.writeMu.Lock()
		for i, x := range m.WriteChannels {
			if x == ch {
				m.WriteChannels = append(m.WriteChannels[:i], m.WriteChannels[i+1:]...)
				ch.Close()
				break
			}
		}
		m.writeMu.Unlock()
	}
}

func (m *Manager) GetNextReadChannel() *Channel {
	m.readMu.RLock()
	defer m.readMu.RUnlock()

	if len(m.ReadChannels) == 0 {
		return nil
	}

	for i := 0; i < len(m.ReadChannels); i++ {
		idx := atomic.AddUint64(&m.readIndex, 1) % uint64(len(m.ReadChannels))
		ch := m.ReadChannels[idx]
		if ch.IsHealthy(m.Timeout) {
			return ch
		}
	}

	// Fallback: an idle-but-open channel must stay selectable — otherwise it
	// never receives traffic, never becomes healthy again, and the pool
	// silently shrinks (starvation:4 read ports → only3 carrying data).
	// If it is truly dead, the read/write errors → Drop → plan top-up
	// replaces it with a fresh channel.
	idx := atomic.AddUint64(&m.readIndex, 1) % uint64(len(m.ReadChannels))
	return m.ReadChannels[idx]
}

func (m *Manager) GetReadChannels() []*Channel {
	m.readMu.RLock()
	defer m.readMu.RUnlock()

	result := make([]*Channel, len(m.ReadChannels))
	copy(result, m.ReadChannels)
	return result
}

func (m *Manager) GetWriteChannels() []*Channel {
	m.writeMu.RLock()
	defer m.writeMu.RUnlock()

	result := make([]*Channel, len(m.WriteChannels))
	copy(result, m.WriteChannels)
	return result
}

// PickRead/PickWrite choose a channel deterministically for a flow hash —
// same flow → same channel (no cross-channel reorder). Prefers a healthy
// channel starting at the hashed index; falls back to the hashed one even if
// "unhealthy" (starvation fix: an idle channel must stay usable).
func (m *Manager) PickRead(flow uint32) *Channel {
	m.readMu.RLock()
	defer m.readMu.RUnlock()
	if len(m.ReadChannels) == 0 {
		return nil
	}
	idx := int(flow % uint32(len(m.ReadChannels)))
	for i := 0; i < len(m.ReadChannels); i++ {
		ch := m.ReadChannels[(idx+i)%len(m.ReadChannels)]
		if ch.IsHealthy(m.Timeout) {
			return ch
		}
	}
	return m.ReadChannels[idx]
}

func (m *Manager) PickWrite(flow uint32) *Channel {
	m.writeMu.RLock()
	defer m.writeMu.RUnlock()
	if len(m.WriteChannels) == 0 {
		return nil
	}
	idx := int(flow % uint32(len(m.WriteChannels)))
	for i := 0; i < len(m.WriteChannels); i++ {
		ch := m.WriteChannels[(idx+i)%len(m.WriteChannels)]
		if ch.IsHealthy(m.Timeout) {
			return ch
		}
	}
	return m.WriteChannels[idx]
}

func (m *Manager) GetNextWriteChannel() *Channel {
	m.writeMu.RLock()
	defer m.writeMu.RUnlock()

	if len(m.WriteChannels) == 0 {
		return nil
	}

	for i := 0; i < len(m.WriteChannels); i++ {
		idx := atomic.AddUint64(&m.writeIndex, 1) % uint64(len(m.WriteChannels))
		ch := m.WriteChannels[idx]
		if ch.IsHealthy(m.Timeout) {
			return ch
		}
	}

	// Same starvation fix as reads — see GetNextReadChannel.
	idx := atomic.AddUint64(&m.writeIndex, 1) % uint64(len(m.WriteChannels))
	return m.WriteChannels[idx]
}

func (m *Manager) GetControlChannel() *Channel {
	m.controlMu.RLock()
	defer m.controlMu.RUnlock()
	return m.ControlChannel
}

func (m *Manager) HealthCheckLoop() {
	ticker := time.NewTicker(m.HealthCheck)
	defer ticker.Stop()

	for range ticker.C {
		m.checkChannelHealth()
	}
}

func (m *Manager) checkChannelHealth() {
	m.readMu.Lock()
	healthy := make([]*Channel, 0, len(m.ReadChannels))
	for _, ch := range m.ReadChannels {
		if ch.IsHealthy(m.Timeout) {
			healthy = append(healthy, ch)
		} else {
			m.logger.Warn("removing unhealthy read channel",
				zap.Uint16("id", ch.ID))
			ch.Close()
		}
	}
	m.ReadChannels = healthy
	m.readMu.Unlock()

	m.writeMu.Lock()
	healthy = make([]*Channel, 0, len(m.WriteChannels))
	for _, ch := range m.WriteChannels {
		if ch.IsHealthy(m.Timeout) {
			healthy = append(healthy, ch)
		} else {
			m.logger.Warn("removing unhealthy write channel",
				zap.Uint16("id", ch.ID))
			ch.Close()
		}
	}
	m.WriteChannels = healthy
	m.writeMu.Unlock()
}

func (m *Manager) GetStats() map[uint16]Stats {
	stats := make(map[uint16]Stats)

	m.readMu.RLock()
	for _, ch := range m.ReadChannels {
		s := ch.GetStats()
		s.Type = ChannelRead
		stats[ch.ID] = s
	}
	m.readMu.RUnlock()

	m.writeMu.RLock()
	for _, ch := range m.WriteChannels {
		s := ch.GetStats()
		s.Type = ChannelWrite
		stats[ch.ID] = s
	}
	m.writeMu.RUnlock()

	return stats
}

func (m *Manager) GetManagerStats() map[string]interface{} {
	m.readMu.RLock()
	activeRead := len(m.ReadChannels)
	m.readMu.RUnlock()

	m.writeMu.RLock()
	activeWrite := len(m.WriteChannels)
	m.writeMu.RUnlock()

	return map[string]interface{}{
		"active_read":   activeRead,
		"active_write":  activeWrite,
		"total_created": atomic.LoadUint64(&m.TotalCreated),
		"total_closed":  atomic.LoadUint64(&m.TotalClosed),
		"created_at":    m.CreatedAt,
		"min_read":      m.MinRead,
		"min_write":     m.MinWrite,
	}
}

func (m *Manager) ChannelCount() (read int, write int) {
	m.readMu.RLock()
	read = len(m.ReadChannels)
	m.readMu.RUnlock()

	m.writeMu.RLock()
	write = len(m.WriteChannels)
	m.writeMu.RUnlock()

	return
}

func (m *Manager) CloseAll() {
	m.readMu.Lock()
	for _, ch := range m.ReadChannels {
		ch.Close()
	}
	m.ReadChannels = m.ReadChannels[:0]
	m.readMu.Unlock()

	m.writeMu.Lock()
	for _, ch := range m.WriteChannels {
		ch.Close()
	}
	m.WriteChannels = m.WriteChannels[:0]
	m.writeMu.Unlock()

	m.controlMu.Lock()
	if m.ControlChannel != nil {
		m.ControlChannel.Close()
		m.ControlChannel = nil
	}
	m.controlMu.Unlock()
}
