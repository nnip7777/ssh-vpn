package channel

import (
	"sync"
	"sync/atomic"
)

// Provider is what the balancer and tunnel need from a channel source.
// *Manager serves single-manager users (mobile) and *Set aggregates the
// desktop client's main + extra-port managers so ALL live SSH connections
// carry tunnel traffic (before the Set, extra ports were warm but idle —
// multi-port redundancy was illusory for data).
type Provider interface {
	GetNextReadChannel() *Channel
	GetNextWriteChannel() *Channel
	GetReadChannels() []*Channel
	Drop(ch *Channel)
	GetStats() map[uint16]Stats
	// Flow-pinned selection: same packet flow → same channel.
	PickRead(flow uint32) *Channel
	PickWrite(flow uint32) *Channel
}

// Set is a thread-safe collection of Managers.
type Set struct {
	mu       sync.RWMutex
	managers []*Manager
	rr       uint64
}

func NewSet(managers ...*Manager) *Set {
	return &Set{managers: append([]*Manager{}, managers...)}
}

func (s *Set) Add(m *Manager) {
	if m == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.managers {
		if x == m {
			return
		}
	}
	s.managers = append(s.managers, m)
}

func (s *Set) Remove(m *Manager) {
	if m == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, x := range s.managers {
		if x == m {
			s.managers = append(s.managers[:i], s.managers[i+1:]...)
			return
		}
	}
}

func (s *Set) snapshot() []*Manager {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Manager, len(s.managers))
	copy(out, s.managers)
	return out
}

// GetReadChannels concatenates read channels of every manager. Channel IDs
// are only unique WITHIN one manager — callers must dedup by pointer.
func (s *Set) GetReadChannels() []*Channel {
	var out []*Channel
	for _, m := range s.snapshot() {
		out = append(out, m.GetReadChannels()...)
	}
	return out
}

// GetNextReadChannel round-robins across managers, then within a manager —
// a stalled manager is skipped, not fatal.
func (s *Set) GetNextReadChannel() *Channel {
	ms := s.snapshot()
	if len(ms) == 0 {
		return nil
	}
	n := uint64(len(ms))
	start := atomic.AddUint64(&s.rr, 1) - 1
	for i := uint64(0); i < n; i++ {
		if ch := ms[(start+i)%n].GetNextReadChannel(); ch != nil {
			return ch
		}
	}
	return nil
}

func (s *Set) GetNextWriteChannel() *Channel {
	ms := s.snapshot()
	if len(ms) == 0 {
		return nil
	}
	n := uint64(len(ms))
	start := atomic.AddUint64(&s.rr, 1) - 1
	for i := uint64(0); i < n; i++ {
		if ch := ms[(start+i)%n].GetNextWriteChannel(); ch != nil {
			return ch
		}
	}
	return nil
}

// Drop removes and closes ch from whichever manager owns it — matched by
// POINTER (IDs collide across managers).
func (s *Set) Drop(ch *Channel) {
	if ch == nil {
		return
	}
	for _, m := range s.snapshot() {
		m.Drop(ch)
	}
}

// ChannelCount sums read/write channels across all managers.
func (s *Set) ChannelCount() (int, int) {
	read, write := 0, 0
	for _, m := range s.snapshot() {
		r, w := m.ChannelCount()
		read += r
		write += w
	}
	return read, write
}

// AllChannels returns every read+write channel of every manager — the
// monitor's per-channel view across plain SSH and TLS transports.
func (s *Set) AllChannels() []*Channel {
	var out []*Channel
	for _, m := range s.snapshot() {
		out = append(out, m.GetReadChannels()...)
		out = append(out, m.GetWriteChannels()...)
	}
	return out
}

// PickRead/PickWrite: flow-pinned selection across managers — prefer the
// manager at flow%n, scan the rest if it has no usable channel.
func (s *Set) PickRead(flow uint32) *Channel {
	ms := s.snapshot()
	if len(ms) == 0 {
		return nil
	}
	start := int(flow % uint32(len(ms)))
	for i := 0; i < len(ms); i++ {
		if ch := ms[(start+i)%len(ms)].PickRead(flow); ch != nil {
			return ch
		}
	}
	return nil
}

func (s *Set) PickWrite(flow uint32) *Channel {
	ms := s.snapshot()
	if len(ms) == 0 {
		return nil
	}
	start := int(flow % uint32(len(ms)))
	for i := 0; i < len(ms); i++ {
		if ch := ms[(start+i)%len(ms)].PickWrite(flow); ch != nil {
			return ch
		}
	}
	return nil
}

// GetStats merges stats of all managers (IDs may collide across managers —
// used for monitoring aggregates, not identity).
func (s *Set) GetStats() map[uint16]Stats {
	out := map[uint16]Stats{}
	for _, m := range s.snapshot() {
		for id, st := range m.GetStats() {
			out[id] = st
		}
	}
	return out
}
