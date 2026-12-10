package queue_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/onipixel/oniworks/framework/queue"
	"github.com/onipixel/oniworks/framework/queue/drivers"
)

// WelcomeEmailJob mirrors the example/stub naming so the class-name derivation
// is exercised end-to-end.
type WelcomeEmailJob struct {
	Email string `json:"email"`
	ran   *bool
	wg    *sync.WaitGroup
}

func (j *WelcomeEmailJob) Handle(ctx context.Context) error {
	if j.ran != nil {
		*j.ran = true
	}
	if j.wg != nil {
		j.wg.Done()
	}
	return nil
}

// TestCanonicalNameMatchesRegistration is the crux of CRITICAL #1: the name
// Dispatch stamps must equal the bare name used at registration.
func TestCanonicalNameMatchesRegistration(t *testing.T) {
	if got := queue.CanonicalName(&WelcomeEmailJob{}); got != "WelcomeEmailJob" {
		t.Fatalf("CanonicalName = %q, want %q", got, "WelcomeEmailJob")
	}
}

// TestDispatchWorkerRunsHandle is the end-to-end regression test for CRITICAL #1.
// Before the fix, Dispatch stamped "*queue_test.WelcomeEmailJob" (from %T) which
// never matched the registry, so the job dead-lettered on Unmarshal instead of
// running. This asserts the job's Handle actually runs and nothing is dead-lettered.
func TestDispatchWorkerRunsHandle(t *testing.T) {
	var ran bool
	var wg sync.WaitGroup
	wg.Add(1)

	// Register under the bare (canonical) name and inject the probe via the factory.
	queue.Register("WelcomeEmailJob", func() queue.Job {
		return &WelcomeEmailJob{ran: &ran, wg: &wg}
	})

	d := drivers.NewMemory()
	m := queue.NewManager(d, queue.Options{
		Queues:       []string{"default"},
		Workers:      1,
		PollInterval: 5 * time.Millisecond,
	})

	if err := m.Dispatch(context.Background(), "default", &WelcomeEmailJob{Email: "a@b.com"}, 0); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	go m.Work()
	defer m.Stop()

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("job Handle never ran (likely dead-lettered on class mismatch)")
	}

	if !ran {
		t.Fatal("job did not run")
	}
	if dl := d.DeadLetters(); len(dl) != 0 {
		t.Fatalf("expected no dead letters, got %d (class=%q)", len(dl), dl[0].Class)
	}
}

// blockingJob blocks in Handle until released, then returns a preset error so
// the manager must requeue it. It lets a test hold a job "in flight" across Stop().
type blockingJob struct {
	Marker string `json:"marker"`
}

var (
	blockStarted  = make(chan struct{}, 1)
	blockRelease  = make(chan struct{})
	blockHandleFn func(ctx context.Context) error
)

func (j *blockingJob) Handle(ctx context.Context) error {
	return blockHandleFn(ctx)
}

// TestJobRequeuedOnGracefulShutdown is the regression test for CRITICAL #3.
// A job is in flight (its Handle running) when Stop() cancels the manager ctx.
// The job then fails; its Release must use a live grace context so it is
// requeued rather than lost.
func TestJobRequeuedOnGracefulShutdown(t *testing.T) {
	blockStarted = make(chan struct{}, 1)
	blockRelease = make(chan struct{})
	blockHandleFn = func(ctx context.Context) error {
		blockStarted <- struct{}{}
		<-blockRelease
		return errors.New("failed after shutdown began")
	}

	queue.Register("blockingJob", func() queue.Job { return &blockingJob{} })

	d := drivers.NewMemory()
	m := queue.NewManager(d, queue.Options{
		Queues:       []string{"default"},
		Workers:      1,
		PollInterval: 5 * time.Millisecond,
	})

	if err := m.Dispatch(context.Background(), "default", &blockingJob{Marker: "x"}, 0, queue.DispatchOpts{MaxAttempts: 5}); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	go m.Work()

	// Wait until the worker has popped and is executing Handle.
	select {
	case <-blockStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("job never started")
	}

	// Begin graceful shutdown while the job is in flight, then let Handle finish.
	stopped := make(chan struct{})
	go func() { m.Stop(); close(stopped) }()
	// Give Stop() a moment to cancel m.ctx before the job returns its error.
	time.Sleep(20 * time.Millisecond)
	close(blockRelease)

	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not return")
	}

	// The job failed (attempt 1 of 5) during shutdown; it must be requeued, not lost.
	if d.Size("default") != 1 {
		t.Fatalf("expected job to be requeued (size 1), got size %d; dead=%d",
			d.Size("default"), len(d.DeadLetters()))
	}
	if len(d.DeadLetters()) != 0 {
		t.Fatalf("job should not be dead-lettered on first failure, got %d", len(d.DeadLetters()))
	}
	// Stop caused the failure: no backoff, and the attempt was given back.
	p, _ := d.Pop(context.Background(), "default")
	if p == nil || p.Attempts != 1 {
		t.Fatalf("after shutdown requeue: p=%+v, want immediately ready with attempts 1", p)
	}
}

// An unknown class (e.g. a newer worker's job seen by an old worker mid-deploy)
// is retried with backoff; only undecodable data is dead-lettered at once.
func TestUnknownClassRetriedBadDataDead(t *testing.T) {
	d := drivers.NewMemory()
	ctx := context.Background()
	_ = d.Push(ctx, "default", &queue.Payload{Class: "NoSuchJob", Data: []byte(`{}`), ID: "unknown", Queue: "default", MaxAttempts: 3, AvailableAt: time.Now()})
	_ = d.Push(ctx, "default", &queue.Payload{Class: "EchoJob", Data: []byte(`{bad`), ID: "bad", Queue: "default", MaxAttempts: 3, AvailableAt: time.Now()})

	m := queue.NewManager(d, queue.Options{Workers: 1, PollInterval: time.Millisecond})
	go m.Work()
	deadline := time.Now().Add(2 * time.Second)
	for (len(d.DeadLetters()) == 0 || d.InFlight() != 0) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	m.Stop()

	if dl := d.DeadLetters(); len(dl) != 1 || dl[0].ID != "bad" {
		t.Fatalf("dead letters = %+v, want only the undecodable job", dl)
	}
	if d.Size("default") != 1 || d.InFlight() != 0 {
		t.Fatalf("size=%d inflight=%d, want the unknown-class job requeued", d.Size("default"), d.InFlight())
	}
	if p, _ := d.Pop(ctx, "default"); p != nil {
		t.Fatalf("unknown-class job requeued without backoff: %+v", p)
	}
}

// TestBackoffCapped verifies the exponential backoff saturates instead of
// overflowing for large attempt counts (CRITICAL/MEDIUM #11).
func TestBackoffCapped(t *testing.T) {
	// Small attempts grow exponentially.
	if got := queue.BackoffForTest(3); got != 8*time.Second {
		t.Errorf("attempt 3: got %v, want 8s", got)
	}
	// Large attempts saturate at the cap rather than overflowing to a negative
	// or absurd duration.
	for _, a := range []int{40, 62, 63, 100, 1000} {
		if got := queue.BackoffForTest(a); got != time.Hour {
			t.Errorf("attempt %d: got %v, want capped 1h", a, got)
		}
	}
}
