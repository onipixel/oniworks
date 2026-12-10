// Package queue provides a lightweight job queue with in-memory, Oni Memory
// (shared across a cluster) and Redis drivers.
// Jobs are dispatched, stored in the driver, and processed by workers.
// Dead-letter handling and exponential back-off retries are built in.
package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"crypto/rand"
	"encoding/hex"
)

// Driver is the backend for storing and retrieving queue payloads.
//
// Delivery contract: Pop reserves a payload rather than discarding it. The
// driver keeps tracking a popped payload until exactly one of Ack, Release, or
// Dead is called for it; if the worker crashes before that, the driver's
// reaper re-queues the payload once its visibility timeout expires. This gives
// at-least-once semantics instead of losing jobs on crash.
//
// shortcut: reservations carry no per-pop token, so if a Handle ignores ctx
// and outlives the visibility timeout, the job is redelivered and the first
// worker's late Ack/Release/Dead clears the second worker's reservation.
// Jobs must honor ctx (the manager's 5-minute job timeout is below
// drivers.DefaultVisibility); add a token compare-and-clear if a driver needs
// to tolerate jobs that don't, or Visibility is set below the job timeout.
type Driver interface {
	// Push enqueues a payload on the named queue.
	Push(ctx context.Context, queue string, p *Payload) error
	// Pop reserves and returns the next ready payload, or nil if empty/not ready.
	// It increments the payload's Attempts, and that count must survive a
	// worker crash (reaper redelivery) so a job that kills its worker is
	// eventually dead-lettered instead of redelivered forever.
	Pop(ctx context.Context, queue string) (*Payload, error)
	// Ack marks a previously popped payload as successfully processed and
	// drops it from in-flight tracking.
	Ack(ctx context.Context, p *Payload) error
	// Dead moves a failed payload to the dead-letter queue (clearing its reservation).
	Dead(ctx context.Context, p *Payload) error
	// Release re-queues a payload with an updated AvailableAt for retry
	// (clearing its reservation). It stores p.Attempts as the attempt count,
	// so a caller that decrements it gives the attempt back.
	Release(ctx context.Context, p *Payload, delay time.Duration) error
}

// Options configures the Manager.
type Options struct {
	// Queues lists which queues to process and in priority order.
	Queues []string
	// Workers is the number of concurrent goroutines polling for jobs (default: 5).
	Workers int
	// PollInterval is how often workers poll for new jobs (default: 1s).
	PollInterval time.Duration
	// Logger (defaults to slog.Default).
	Logger *slog.Logger
}

// Manager dispatches and processes jobs.
type Manager struct {
	driver  Driver
	opts    Options
	logger  *slog.Logger
	wg      sync.WaitGroup
	ctx     context.Context
	cancel  context.CancelFunc
}

// NewManager creates a Manager backed by the given driver.
func NewManager(driver Driver, opts Options) *Manager {
	if opts.Workers <= 0 {
		opts.Workers = 5
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = time.Second
	}
	if len(opts.Queues) == 0 {
		opts.Queues = []string{"default"}
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		driver: driver,
		opts:   opts,
		logger: opts.Logger,
		ctx:    ctx,
		cancel: cancel,
	}
}

// Dispatch pushes a job onto the named queue with optional delay.
//
//	m.Dispatch(ctx, "default", &SendEmail{To: "user@example.com"}, 0)
//	m.Dispatch(ctx, "default", &SendEmail{...}, 5*time.Minute) // delayed
func (m *Manager) Dispatch(ctx context.Context, queue string, job Job, delay time.Duration, opts ...DispatchOpts) error {
	// Stamp the canonical (bare) class name so it matches how jobs Register.
	// fmt.Sprintf("%T", job) would produce "*pkg.Type" which never matches the
	// registry and dead-letters every job on Unmarshal.
	class := CanonicalName(job)
	data, err := json.Marshal(job)
	if err != nil {
		return fmt.Errorf("queue: marshal job: %w", err)
	}

	maxAttempts := 3
	if len(opts) > 0 && opts[0].MaxAttempts > 0 {
		maxAttempts = opts[0].MaxAttempts
	}

	p := &Payload{
		Class:       class,
		Data:        data,
		ID:          newID(),
		Queue:       queue,
		MaxAttempts: maxAttempts,
		AvailableAt: time.Now().Add(delay),
	}
	return m.driver.Push(ctx, queue, p)
}

// DispatchOpts customises job dispatch.
type DispatchOpts struct {
	MaxAttempts int
}

// Work starts the worker goroutines and blocks until Stop is called.
func (m *Manager) Work() {
	for i := 0; i < m.opts.Workers; i++ {
		m.wg.Add(1)
		go m.worker()
	}
	m.wg.Wait()
}

// Stop gracefully drains the workers.
func (m *Manager) Stop() {
	m.cancel()
	m.wg.Wait()
}

func (m *Manager) worker() {
	defer m.wg.Done()
	ticker := time.NewTicker(m.opts.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.processAll()
		}
	}
}

func (m *Manager) processAll() {
	for _, q := range m.opts.Queues {
		for {
			// Stop draining promptly once shutdown has begun so a canceled
			// worker doesn't keep pulling jobs it can't finish.
			if m.ctx.Err() != nil {
				return
			}
			p, err := m.driver.Pop(m.ctx, q)
			if err != nil {
				m.logger.Error("queue: pop failed", "queue", q, "error", err)
				break
			}
			if p == nil {
				break
			}
			m.process(p)
		}
	}
}

// graceContext returns a short-lived context for requeue/dead-letter writes so
// they survive Stop() cancelling m.ctx (otherwise an in-flight job's Release
// runs with a canceled context, errors, and the job is lost).
func graceContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 5*time.Second)
}

func (m *Manager) process(p *Payload) {
	// The driver's Pop counts attempts (durably, for Redis), so a job that
	// kills its worker still counts. Attempts can only exceed MaxAttempts that
	// way, since normal failures dead-letter at MaxAttempts.
	m.logger.Debug("queue: processing job", "id", p.ID, "class", p.Class, "attempt", p.Attempts)
	if p.MaxAttempts > 0 && p.Attempts > p.MaxAttempts {
		m.logger.Error("queue: job exceeded max attempts (worker crashed mid-job), dead-lettering", "id", p.ID)
		m.dead(p)
		return
	}

	// An unknown class is retried (counting toward MaxAttempts): during a
	// rolling deploy an old worker may pop a job class only new workers know.
	job, err := p.Unmarshal()
	if err != nil && !errors.Is(err, ErrUnknownClass) {
		m.logger.Error("queue: failed to unmarshal job, sending to dead-letter", "id", p.ID, "error", err)
		m.dead(p)
		return
	}
	if err == nil {
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Minute)
		err = safeHandle(ctx, job)
		cancel()
	}

	if err != nil {
		m.logger.Warn("queue: job failed", "id", p.ID, "class", p.Class, "attempt", p.Attempts, "error", err)

		// Stop cancelled the job's ctx: requeue it now and give the attempt
		// back, so redeploys don't back off and dead-letter a healthy job.
		if job != nil && m.ctx.Err() != nil {
			p.Attempts--
			m.release(p, 0)
			return
		}

		if p.Attempts >= p.MaxAttempts {
			m.logger.Error("queue: job exceeded max attempts, dead-lettering", "id", p.ID)
			m.dead(p)
			return
		}

		// Exponential backoff: 2^attempt seconds, capped so large MaxAttempts
		// can't overflow the shift or schedule an absurd delay.
		m.release(p, backoffFor(p.Attempts))
		return
	}

	// Acknowledge so the driver drops the reservation; otherwise the reaper
	// would redeliver the job after its visibility timeout.
	gctx, gcancel := graceContext()
	if aerr := m.driver.Ack(gctx, p); aerr != nil {
		m.logger.Error("queue: ack failed (job may be redelivered)", "id", p.ID, "error", aerr)
	}
	gcancel()

	m.logger.Debug("queue: job succeeded", "id", p.ID, "class", p.Class)
}

func (m *Manager) release(p *Payload, delay time.Duration) {
	gctx, gcancel := graceContext()
	defer gcancel()
	if rerr := m.driver.Release(gctx, p, delay); rerr != nil {
		m.logger.Error("queue: release (requeue) failed", "id", p.ID, "error", rerr)
	}
}

func (m *Manager) dead(p *Payload) {
	gctx, gcancel := graceContext()
	defer gcancel()
	if derr := m.driver.Dead(gctx, p); derr != nil {
		m.logger.Error("queue: dead-letter failed", "id", p.ID, "error", derr)
	}
}

// safeHandle runs a job's Handle, converting a panic into an error so a
// misbehaving job is retried/dead-lettered like any other failure instead of
// unwinding and killing the worker goroutine (which would drop the job and
// shrink the worker pool).
func safeHandle(ctx context.Context, job Job) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("queue: job panicked: %v", r)
		}
	}()
	return job.Handle(ctx)
}

// maxBackoff caps the exponential retry delay so a large attempt count can't
// overflow the 1<<attempts shift or schedule a job absurdly far in the future.
const maxBackoff = time.Hour

// backoffFor returns the exponential backoff (2^attempt seconds) for the given
// attempt number, saturating at maxBackoff. It never overflows regardless of
// how large attempt is.
func backoffFor(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	// 2^attempt seconds exceeds maxBackoff once attempt is past ~12; short-circuit
	// before the shift can overflow.
	if attempt >= 62 {
		return maxBackoff
	}
	d := time.Duration(uint64(1)<<uint(attempt)) * time.Second
	if d <= 0 || d > maxBackoff {
		return maxBackoff
	}
	return d
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
