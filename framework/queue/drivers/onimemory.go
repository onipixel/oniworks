package drivers

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/onipixel/oniworks/framework/memory"
	"github.com/onipixel/oniworks/framework/queue"
)

// OniMemory is a queue driver on Oni Memory's coordination log: one queue
// shared by every node of a cluster, with no external service.
//
// A Pop is a consensus command, so each job goes to exactly one worker
// cluster-wide; attempts are counted inside it (a job that kills its worker
// is still dead-lettered after MaxAttempts); a reservation that isn't settled
// within its visibility timeout comes back, as with the Redis driver. Each
// Pop's reservation carries a token, and Ack/Release/Dead only act on the
// reservation they belong to: a worker that overran its timeout gets
// memory.ErrReservationLost instead of clearing the next worker's
// reservation.
//
// Needs Peers with node IDs (or a single node, where it runs locally and in
// memory only). Idle polling is cheap: Pop goes through consensus only when
// the local state shows a job ready.
//
// A payload is limited to memory.MaxCommandBytes (4 MiB): Push returns
// memory.ErrTooLarge beyond it. The backlog is held in memory on every node
// and travels to a lagging node in the coordination snapshot (in chunks, up
// to 1 GiB).
type OniMemory struct {
	mem *memory.Store

	// Visibility overrides DefaultVisibility when set.
	Visibility time.Duration

	mu     sync.Mutex
	tokens map[*queue.Payload]*memory.QueueJob // reservations of popped payloads
}

var _ queue.Driver = (*OniMemory)(nil)

// NewOniMemory returns a queue driver on mem.
func NewOniMemory(mem *memory.Store) *OniMemory {
	return &OniMemory{mem: mem, tokens: map[*queue.Payload]*memory.QueueJob{}}
}

// popTimeout bounds one pop's consensus round. A pop that timed out but did
// commit leaves a reservation nobody holds; it comes back after Visibility.
const popTimeout = 5 * time.Second

func (o *OniMemory) visibility() time.Duration {
	if o.Visibility > 0 {
		return o.Visibility
	}
	return DefaultVisibility
}

func (o *OniMemory) Push(ctx context.Context, q string, p *queue.Payload) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return o.mem.QueuePush(ctx, q, p.ID, data, p.AvailableAt)
}

func (o *OniMemory) Pop(ctx context.Context, q string) (*queue.Payload, error) {
	// The worker's context has no deadline, and a pop forwarded to a leader
	// that then dies is never answered: without this the worker hangs for good.
	ctx, cancel := context.WithTimeout(ctx, popTimeout)
	defer cancel()
	j, err := o.mem.QueuePop(ctx, q, o.visibility())
	if err != nil || j == nil {
		return nil, err
	}
	var p queue.Payload
	if err := json.Unmarshal(j.Data, &p); err != nil {
		return nil, err
	}
	p.Attempts = j.Attempts
	o.mu.Lock()
	o.tokens[&p] = j
	o.mu.Unlock()
	return &p, nil
}

// take returns and forgets p's reservation.
func (o *OniMemory) take(p *queue.Payload) *memory.QueueJob {
	o.mu.Lock()
	defer o.mu.Unlock()
	j := o.tokens[p]
	delete(o.tokens, p)
	if j == nil {
		return &memory.QueueJob{ID: p.ID} // not popped here: token 0 matches nothing
	}
	return j
}

func (o *OniMemory) Ack(ctx context.Context, p *queue.Payload) error {
	return o.mem.QueueAck(ctx, p.Queue, o.take(p))
}

func (o *OniMemory) Release(ctx context.Context, p *queue.Payload, delay time.Duration) error {
	j := o.take(p)
	p.AvailableAt = time.Now().Add(delay)
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return o.mem.QueueRelease(ctx, p.Queue, j, data, p.Attempts, p.AvailableAt)
}

func (o *OniMemory) Dead(ctx context.Context, p *queue.Payload) error {
	j := o.take(p)
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return o.mem.QueueDead(ctx, p.Queue, j, data)
}

// DeadLetters returns the queue's dead-lettered payloads, oldest first.
func (o *OniMemory) DeadLetters(q string) []*queue.Payload {
	var out []*queue.Payload
	for _, data := range o.mem.QueueDeadLetters(q) {
		var p queue.Payload
		if json.Unmarshal(data, &p) == nil {
			out = append(out, &p)
		}
	}
	return out
}
