package manager

import (
	"context"
	"fmt"

	"github.com/lilong555/agentbox/internal/protocol"
)

// A request owns a reservation until it is cancelled or publishes its creating
// entry. Thereafter the journaled entry owns capacity through its last retry.
type reservation struct{ limits protocol.Limits }

type Capacity struct {
	Slots, MaxSlots                int
	Pending, Creating, Concurrency int
	Reserved, Budget               protocol.Limits
	Rejected                       uint64
}

func (c *Capacity) add(r protocol.Limits) {
	c.Slots++
	c.Reserved.MemoryBytes += r.MemoryBytes
	c.Reserved.CPUMillis += r.CPUMillis
	c.Reserved.Pids += r.Pids
}

func (m *Manager) capacityLocked() Capacity {
	c := Capacity{
		MaxSlots: m.cfg.MaxSandboxes, Budget: m.cfg.MaxReserved, Rejected: m.rejected,
		Pending: len(m.pending), Creating: len(m.createGate), Concurrency: cap(m.createGate),
	}
	for r := range m.pending {
		c.add(r.limits)
	}
	for _, e := range m.boxes {
		if !terminal(e.view.State) {
			c.add(e.view.Limits)
		}
	}
	return c
}

func (m *Manager) Capacity() Capacity {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.capacityLocked()
}

func (m *Manager) reserve(ctx context.Context, limits protocol.Limits) (*reservation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.closed {
		return nil, ErrClosing
	}
	c := m.capacityLocked()
	var reason string
	switch {
	case c.Slots >= c.MaxSlots:
		reason = "max_sandboxes"
	case c.Budget.MemoryBytes > 0 && limits.MemoryBytes > c.Budget.MemoryBytes-c.Reserved.MemoryBytes:
		reason = "memory_bytes"
	case c.Budget.CPUMillis > 0 && limits.CPUMillis > c.Budget.CPUMillis-c.Reserved.CPUMillis:
		reason = "cpu_millis"
	case c.Budget.Pids > 0 && limits.Pids > c.Budget.Pids-c.Reserved.Pids:
		reason = "pids"
	}
	if reason != "" {
		m.rejected++
		return nil, fmt.Errorf("%w: %s", ErrCapacity, reason)
	}
	ticket := &reservation{limits}
	m.pending[ticket] = struct{}{}
	return ticket, nil
}

func (m *Manager) releasePending(ticket *reservation) {
	m.mu.Lock()
	delete(m.pending, ticket)
	m.mu.Unlock()
}
