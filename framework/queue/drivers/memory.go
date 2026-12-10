package drivers

import (
	"context"
	"sync"
	"time"

	"github.com/onipixel/oniworks/framework/queue"
)

// DefaultVisibility is how long a popped payload may stay unacknowledged
// before the driver assumes the worker died and requeues it. It must exceed
// the manager's per-job timeout (5 minutes) so a slow-but-alive job is not
// delivered twice.
const DefaultVisibility = 10 * time.Minute

// maxDead caps the dead-letter list; the oldest entries are dropped beyond it.
const maxDead = 10000

// reservation tracks one in-flight payload.
type reservation struct {
	p        *queue.Payload
	deadline time.Time
}

// Memory is a non-durable in-process queue driver. Suitable for development.
//
// Pop reserves rather than removes: a popped payload is tracked in-flight and
// requeued if neither Ack, Release, nor Dead is called before its visibility
// timeout expires (at-least-once delivery).
type Memory struct {
	mu       sync.Mutex
	queues   map[string][]*queue.Payload
	inflight map[string]reservation // payload ID → reservation
	dead     []*queue.Payload

	// Visibility overrides DefaultVisibility when set (useful in tests).
	Visibility time.Duration
}

// NewMemory creates an in-memory queue driver.
func NewMemory() *Memory {
	return &Memory{
		queues:   make(map[string][]*queue.Payload),
		inflight: make(map[string]reservation),
	}
}

func (m *Memory) visibility() time.Duration {
	if m.Visibility > 0 {
		return m.Visibility
	}
	return DefaultVisibility
}

func (m *Memory) Push(_ context.Context, q string, p *queue.Payload) error {
	m.mu.Lock()
	m.queues[q] = append(m.queues[q], p)
	m.mu.Unlock()
	return nil
}

func (m *Memory) Pop(ctx context.Context, q string) (*queue.Payload, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now()
	m.reapLocked(now)

	items := m.queues[q]
	for i, p := range items {
		if !p.AvailableAt.After(now) {
			m.queues[q] = append(items[:i], items[i+1:]...)
			p.Attempts++ // the reaper requeues this same pointer, so the count survives a hung worker
			m.inflight[p.ID] = reservation{p: p, deadline: now.Add(m.visibility())}
			return p, nil
		}
	}
	return nil, nil
}

// reapLocked requeues in-flight payloads whose visibility timeout has expired
// (worker crashed or hung past the deadline). Caller holds m.mu.
func (m *Memory) reapLocked(now time.Time) {
	for id, res := range m.inflight {
		if now.After(res.deadline) {
			delete(m.inflight, id)
			m.queues[res.p.Queue] = append(m.queues[res.p.Queue], res.p)
		}
	}
}

func (m *Memory) Ack(_ context.Context, p *queue.Payload) error {
	m.mu.Lock()
	delete(m.inflight, p.ID)
	m.mu.Unlock()
	return nil
}

func (m *Memory) Dead(_ context.Context, p *queue.Payload) error {
	m.mu.Lock()
	delete(m.inflight, p.ID)
	m.dead = append(m.dead, p)
	if len(m.dead) > maxDead {
		m.dead = m.dead[len(m.dead)-maxDead:]
	}
	m.mu.Unlock()
	return nil
}

func (m *Memory) Release(_ context.Context, p *queue.Payload, delay time.Duration) error {
	p.AvailableAt = time.Now().Add(delay)
	m.mu.Lock()
	delete(m.inflight, p.ID)
	m.queues[p.Queue] = append(m.queues[p.Queue], p)
	m.mu.Unlock()
	return nil
}

// DeadLetters returns the dead-lettered payloads, oldest first, up to the
// newest maxDead (for testing/inspection).
func (m *Memory) DeadLetters() []*queue.Payload {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*queue.Payload, len(m.dead))
	copy(out, m.dead)
	return out
}

// Size returns the number of pending jobs in a queue (excludes in-flight).
func (m *Memory) Size(q string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.queues[q])
}

// InFlight returns the number of reserved (popped, unacknowledged) payloads.
func (m *Memory) InFlight() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.inflight)
}
