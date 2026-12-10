package memory

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Coordinated operations: locks with leases and fencing tokens, versioned
// compare-and-swap, and linearizable reads. In a cluster configured with
// node IDs they go through the consensus log: correct across nodes and
// partitions, and they need a majority (ErrNoQuorum otherwise). On a single
// node they run on the same state machine locally, so app code doesn't
// change when nodes are added. These keys live apart from Set/Get: a key
// written with Set is not visible to CGet and vice versa.

var (
	// ErrLocked: the lock is held by someone else.
	ErrLocked = errors.New("memory: lock is held")
	// ErrLeaseLost: the lease expired (or was never held) before Renew or
	// Unlock; work done under it may have overlapped with another holder.
	ErrLeaseLost = errors.New("memory: lease lost")
	// ErrNotClustered: the store syncs with peers but without node IDs (or
	// through Redis), so there is no consensus log; a node-local lock would
	// silently protect nothing. Give every Peers entry an ID.
	ErrNotClustered = errors.New("memory: coordinated operations need Peers with node IDs (\"id@host:port\")")
	// ErrTooLarge: one coordinated command (a value, a queued job) is over
	// MaxCommandBytes. Every command crosses the network in one message, so
	// a larger one could never replicate; store big blobs elsewhere and
	// coordinate on a reference to them.
	ErrTooLarge = fmt.Errorf("memory: coordinated command over %d bytes", MaxCommandBytes)
)

// MaxCommandBytes is the largest coordinated command (value or queued job
// payload plus a few bytes of framing).
const MaxCommandBytes = 4 << 20

// coordOps is the consensus log (a cluster) or the local stand-in (one node).
type coordOps interface {
	Propose(ctx context.Context, cmd []byte) (any, error)
	Read(ctx context.Context) error
}

func (s *Store) coordOps() (coordOps, error) {
	switch {
	case s.coord != nil:
		return s.coord, nil
	case s.local != nil:
		return s.local, nil
	}
	return nil, ErrNotClustered
}

func (s *Store) runCmd(ctx context.Context, c coordCmd) (coordResult, error) {
	ops, err := s.coordOps()
	if err != nil {
		return coordResult{}, err
	}
	data, err := encodeCmd(c)
	if err != nil {
		return coordResult{}, fmt.Errorf("memory: value of type %T can't be encoded (gob.Register it): %w", c.Value, err)
	}
	if len(data) > MaxCommandBytes {
		return coordResult{}, ErrTooLarge
	}
	res, err := ops.Propose(ctx, data)
	if err != nil {
		return coordResult{}, err
	}
	r, _ := res.(coordResult)
	return r, nil
}

// Lease is a held lock. Token is its fencing token: it increases with every
// grant of any lock, so pass it to whatever the lock protects and reject
// writes carrying an older one (e.g. UPDATE ... WHERE fence < $token). A
// holder that paused past its TTL then can't corrupt anything.
type Lease struct {
	s      *Store
	key    string
	holder string
	token  uint64
}

// Key returns the lock's name.
func (l *Lease) Key() string { return l.key }

// Token returns the fencing token.
func (l *Lease) Token() uint64 { return l.token }

// Lock takes the named lock for ttl. It doesn't wait: if someone holds it,
// it returns ErrLocked. The lock frees itself ttl after the last grant or
// Renew if the holder dies; ttl must be positive.
func (s *Store) Lock(ctx context.Context, key string, ttl time.Duration) (*Lease, error) {
	if ttl <= 0 {
		return nil, errors.New("memory: Lock needs a positive TTL (a dead holder must not hold it forever)")
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	holder := s.nodeID + "/" + hex.EncodeToString(b[:])
	r, err := s.runCmd(ctx, coordCmd{Op: opLock, Key: key, TTL: ttl, Holder: holder})
	if err != nil {
		return nil, err
	}
	if !r.OK {
		return nil, ErrLocked
	}
	return &Lease{s: s, key: key, holder: holder, token: r.Version}, nil
}

// Renew extends the lease to ttl from now. ErrLeaseLost if it already ended.
func (l *Lease) Renew(ctx context.Context, ttl time.Duration) error {
	if ttl <= 0 {
		return errors.New("memory: Renew needs a positive TTL")
	}
	r, err := l.s.runCmd(ctx, coordCmd{Op: opRenew, Key: l.key, TTL: ttl, Holder: l.holder, Token: l.token})
	if err != nil {
		return err
	}
	if !r.OK {
		return ErrLeaseLost
	}
	return nil
}

// Unlock releases the lease. ErrLeaseLost if it had already expired.
func (l *Lease) Unlock(ctx context.Context) error {
	r, err := l.s.runCmd(ctx, coordCmd{Op: opUnlock, Key: l.key, Holder: l.holder, Token: l.token})
	if err != nil {
		return err
	}
	if !r.OK {
		return ErrLeaseLost
	}
	return nil
}

// CompareAndSwapCtx sets key to value if its current version is
// expectVersion (0: the key must not exist), with an optional ttl (0 = none).
// It returns whether it swapped and the key's version afterwards (on a
// failed swap, the current version, so the caller can retry). Unlike the
// node-local CompareAndSwap, it is correct across the cluster and reports
// ErrNoQuorum instead of guessing. A key held by Lock is never swapped.
func (s *Store) CompareAndSwapCtx(ctx context.Context, key string, expectVersion uint64, value any, ttl time.Duration) (bool, uint64, error) {
	r, err := s.runCmd(ctx, coordCmd{Op: opCAS, Key: key, Value: value, TTL: ttl, Expect: expectVersion})
	return r.OK, r.Version, err
}

// CDelete removes a coordinated key (value or lock) unconditionally.
func (s *Store) CDelete(ctx context.Context, key string) error {
	_, err := s.runCmd(ctx, coordCmd{Op: opDelete, Key: key})
	return err
}

// CGet reads a coordinated key linearizably: the result reflects every write
// committed anywhere in the cluster before the call. For a held lock the
// value is nil and the version is its fencing token. Don't modify the
// returned value; it is shared with the store.
func (s *Store) CGet(ctx context.Context, key string) (value any, version uint64, ok bool, err error) {
	ops, err := s.coordOps()
	if err != nil {
		return nil, 0, false, err
	}
	if err := ops.Read(ctx); err != nil {
		return nil, 0, false, err
	}
	e, ok := s.csm.get(key)
	return e.Value, e.Version, ok, nil
}

// SchedulerLock adapts Lock for scheduler.WithLock: each scheduled tick is
// claimed by exactly one node. The lock is left to expire (its TTL is the
// job's timeout), so a node whose clock fires late can't run the tick again.
//
//	sched.WithLock(mem.SchedulerLock())
func (s *Store) SchedulerLock() func(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	return func(ctx context.Context, key string, ttl time.Duration) (bool, error) {
		_, err := s.Lock(ctx, "oni:sched:"+key, ttl)
		if errors.Is(err, ErrLocked) {
			return false, nil
		}
		return err == nil, err
	}
}

// ─────────────────────────── single node ─────────────────────────────

// localCoord runs the coordination state machine directly on a single node:
// same commands, same results, no consensus. State is in memory only.
type localCoord struct {
	sm    *coordSM
	mu    sync.Mutex
	index uint64
	stop  chan struct{}
	done  chan struct{}
	once  sync.Once
}

func newLocalCoord(sm *coordSM) *localCoord {
	l := &localCoord{sm: sm, stop: make(chan struct{}), done: make(chan struct{})}
	go l.expireLoop()
	return l
}

func (l *localCoord) Propose(_ context.Context, cmd []byte) (any, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.index++
	return l.sm.apply(l.index, cmd), nil
}

func (l *localCoord) Read(context.Context) error { return nil }

func (l *localCoord) expireLoop() {
	defer close(l.done)
	t := time.NewTicker(defaultCoordTick)
	defer t.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-t.C:
			for _, c := range l.sm.expired(coordNow()) {
				if data, err := encodeCmd(c); err == nil {
					_, _ = l.Propose(context.Background(), data)
				}
			}
		}
	}
}

func (l *localCoord) close() {
	l.once.Do(func() { close(l.stop) }) // Shutdown may run twice (signal + explicit)
	<-l.done
}

// ─────────────────────────── queues ───────────────────────────────────

// ErrReservationLost: a queue job's reservation ended before Ack, Release or
// Dead (its visibility timeout passed and it was handed to another worker),
// so this worker's outcome is not recorded. The job ran (or is running)
// twice: handlers must be idempotent, as with any at-least-once queue.
var ErrReservationLost = errors.New("memory: queue reservation lost (visibility timeout passed)")

// QueueJob is a job reserved by QueuePop. Token identifies the reservation.
type QueueJob struct {
	ID       string
	Data     []byte
	Attempts int // including this delivery
	Token    uint64
}

// QueuePush adds a job (ID unique per queue) that becomes available at at.
// Pushing an ID that is already queued or reserved is a no-op, so a push
// retried after an ambiguous timeout can't duplicate the job. These are the
// primitives of the queue driver (queue/drivers.NewOniMemory); most apps use
// that instead.
func (s *Store) QueuePush(ctx context.Context, queue, id string, data []byte, at time.Time) error {
	_, err := s.runCmd(ctx, coordCmd{Op: opQPush, Key: queue, ID: id, Data: data, At: at})
	return err
}

// QueuePop reserves the next available job for vis, counting the attempt.
// It returns nil when nothing is available. If the reservation isn't settled
// (QueueAck, QueueRelease, QueueDead) within vis, the job becomes available
// again with its attempt count kept.
func (s *Store) QueuePop(ctx context.Context, queue string, vis time.Duration) (*QueueJob, error) {
	now := coordNow()
	if !s.csm.queueReady(queue, now) {
		return nil, nil // nothing locally visible: skip a consensus round
	}
	r, err := s.runCmd(ctx, coordCmd{Op: opQPop, Key: queue, At: now, Vis: vis})
	if err != nil || r.Item == nil {
		return nil, err
	}
	return &QueueJob{ID: r.Item.ID, Data: r.Item.Data, Attempts: r.Item.Attempts, Token: r.Item.Token}, nil
}

// QueueAck finishes a reserved job.
func (s *Store) QueueAck(ctx context.Context, queue string, j *QueueJob) error {
	return s.settle(ctx, coordCmd{Op: opQAck, Key: queue, ID: j.ID, Token: j.Token})
}

// QueueRelease puts a reserved job back, available at at, storing data and
// attempts (a caller may give an attempt back).
func (s *Store) QueueRelease(ctx context.Context, queue string, j *QueueJob, data []byte, attempts int, at time.Time) error {
	return s.settle(ctx, coordCmd{Op: opQRelease, Key: queue, ID: j.ID, Token: j.Token, Data: data, Attempts: attempts, At: at})
}

// QueueDead moves a reserved job to the queue's dead-letter list (the newest
// 10,000 are kept).
func (s *Store) QueueDead(ctx context.Context, queue string, j *QueueJob, data []byte) error {
	return s.settle(ctx, coordCmd{Op: opQDead, Key: queue, ID: j.ID, Token: j.Token, Data: data})
}

// QueueDeadLetters returns the queue's dead-lettered job data, oldest first,
// from this node's (possibly slightly behind) state.
func (s *Store) QueueDeadLetters(queue string) [][]byte {
	var out [][]byte
	for _, it := range s.csm.deadLetters(queue) {
		out = append(out, it.Data)
	}
	return out
}

func (s *Store) settle(ctx context.Context, c coordCmd) error {
	r, err := s.runCmd(ctx, c)
	if err != nil {
		return err
	}
	if !r.OK {
		return ErrReservationLost
	}
	return nil
}
