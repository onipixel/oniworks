package drivers

import (
	"context"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/onipixel/oniworks/framework/queue"
)

// testCrashReap pushes a job, pops it and "crashes" (no ack), waits for the
// visibility timeout, and checks the redelivery carries attempts=2. Ack must
// then make the job gone for good.
func testCrashReap(t *testing.T, d queue.Driver, q string, wait time.Duration) {
	t.Helper()
	ctx := context.Background()
	id := "crash-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	if err := d.Push(ctx, q, &queue.Payload{ID: id, Queue: q, MaxAttempts: 3, AvailableAt: time.Now()}); err != nil {
		t.Fatalf("Push: %v", err)
	}

	p, err := d.Pop(ctx, q)
	if err != nil || p == nil || p.Attempts != 1 {
		t.Fatalf("first Pop: p=%+v err=%v, want attempts 1", p, err)
	}
	if p2, _ := d.Pop(ctx, q); p2 != nil {
		t.Fatal("reserved job redelivered before its visibility timeout")
	}

	time.Sleep(wait) // the worker "died": no Ack/Release/Dead
	p, err = d.Pop(ctx, q)
	if err != nil || p == nil || p.ID != id {
		t.Fatalf("Pop after reap: p=%+v err=%v", p, err)
	}
	if p.Attempts != 2 {
		t.Fatalf("attempts after crash redelivery = %d, want 2", p.Attempts)
	}

	if err := d.Ack(ctx, p); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	time.Sleep(wait)
	if p, _ := d.Pop(ctx, q); p != nil {
		t.Fatalf("acked job redelivered: %+v", p)
	}
}

func TestMemoryCrashReapCountsAttempts(t *testing.T) {
	d := NewMemory()
	d.Visibility = 30 * time.Millisecond
	testCrashReap(t, d, "default", 60*time.Millisecond)
	if d.InFlight() != 0 || d.Size("default") != 0 {
		t.Fatalf("after Ack: inflight=%d size=%d, want 0/0", d.InFlight(), d.Size("default"))
	}
}

func TestMemoryDeadLettersCapped(t *testing.T) {
	d := NewMemory()
	for i := 0; i < maxDead+5; i++ {
		_ = d.Dead(context.Background(), &queue.Payload{ID: strconv.Itoa(i)})
	}
	dl := d.DeadLetters()
	if len(dl) != maxDead || dl[0].ID != "5" || dl[len(dl)-1].ID != strconv.Itoa(maxDead+4) {
		t.Fatalf("len=%d first=%s last=%s, want the newest %d", len(dl), dl[0].ID, dl[len(dl)-1].ID, maxDead)
	}
}

type crashJob struct{}

var crashJobRan atomic.Bool

func (crashJob) Handle(context.Context) error { crashJobRan.Store(true); return nil }

// A job that killed its worker MaxAttempts times is dead-lettered on the next
// delivery instead of being run (and crashing the worker) again forever.
func TestManagerDeadLettersJobThatKeepsCrashingWorkers(t *testing.T) {
	queue.Register("crashJob", func() queue.Job { return crashJob{} })
	d := NewMemory()
	d.Visibility = time.Millisecond
	ctx := context.Background()
	_ = d.Push(ctx, "default", &queue.Payload{Class: "crashJob", Data: []byte(`{}`), ID: "poison", Queue: "default", MaxAttempts: 2, AvailableAt: time.Now()})
	for i := 0; i < 2; i++ { // two deliveries, each "crashing" its worker
		if p, _ := d.Pop(ctx, "default"); p == nil {
			t.Fatalf("delivery %d: nil", i+1)
		}
		time.Sleep(5 * time.Millisecond)
	}

	m := queue.NewManager(d, queue.Options{Workers: 1, PollInterval: time.Millisecond})
	go m.Work()
	deadline := time.Now().Add(2 * time.Second)
	for len(d.DeadLetters()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	m.Stop()

	if len(d.DeadLetters()) != 1 {
		t.Fatalf("dead letters = %d, want 1", len(d.DeadLetters()))
	}
	if crashJobRan.Load() {
		t.Fatal("job ran a third time despite MaxAttempts=2")
	}
}

// redisIntegration connects to the Redis at REDIS_URL, or skips (mirrors the
// session driver's integration tests).
func redisIntegration(t *testing.T) (*Redis, string) {
	t.Helper()
	url := os.Getenv("REDIS_URL")
	if url == "" {
		t.Skip("REDIS_URL not set; skipping Redis integration test")
	}
	r, err := NewRedis(url)
	if err != nil {
		t.Fatalf("NewRedis(%q): %v", url, err)
	}
	r.Visibility = time.Second
	q := "itest-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	t.Cleanup(func() {
		r.client.Del(context.Background(), redisKey(q), delayKey(q), processingKey(q), reservedKey(q), attemptsKey(q))
		_ = r.client.Close()
	})
	return r, q
}

func TestRedisCrashReapCountsAttempts(t *testing.T) {
	r, q := redisIntegration(t)
	testCrashReap(t, r, q, 2100*time.Millisecond) // deadlines have 1s resolution
	if n := r.client.HLen(context.Background(), attemptsKey(q)).Val(); n != 0 {
		t.Fatalf("attempts hash has %d entries after Ack, want 0", n)
	}
}

// Release must requeue and clear the reservation together, and keep the
// attempt counter so the next Pop continues it.
func TestRedisReleaseRequeuesAndKeepsAttempts(t *testing.T) {
	r, q := redisIntegration(t)
	ctx := context.Background()
	_ = r.Push(ctx, q, &queue.Payload{ID: "rel", Queue: q, MaxAttempts: 3, AvailableAt: time.Now()})

	p, err := r.Pop(ctx, q)
	if err != nil || p == nil {
		t.Fatalf("Pop: p=%v err=%v", p, err)
	}
	if err := r.Release(ctx, p, 0); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if n := r.client.ZCard(ctx, processingKey(q)).Val() + r.client.HLen(ctx, reservedKey(q)).Val(); n != 0 {
		t.Fatalf("reservation not cleared after Release (%d entries)", n)
	}
	if n := r.client.LLen(ctx, redisKey(q)).Val(); n != 1 {
		t.Fatalf("ready list len = %d after Release, want 1", n)
	}

	p, err = r.Pop(ctx, q)
	if err != nil || p == nil || p.Attempts != 2 {
		t.Fatalf("Pop after Release: p=%+v err=%v, want attempts 2", p, err)
	}
	if err := r.Ack(ctx, p); err != nil {
		t.Fatalf("Ack: %v", err)
	}
}
