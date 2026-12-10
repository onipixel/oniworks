package scheduler_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/onipixel/oniworks/framework/scheduler"
)

// Two schedulers (two "nodes") sharing one lock run the job once per tick.
func TestWithLockRunsOncePerTickAcrossNodes(t *testing.T) {
	var mu sync.Mutex
	held := map[string]bool{}
	var tries atomic.Int32
	lock := func(_ context.Context, key string, _ time.Duration) (bool, error) {
		tries.Add(1)
		mu.Lock()
		defer mu.Unlock()
		if held[key] {
			return false, nil
		}
		held[key] = true
		return true, nil
	}

	var runs atomic.Int32
	nodes := []*scheduler.Scheduler{scheduler.New().WithLock(lock), scheduler.New().WithLock(lock)}
	for _, s := range nodes {
		s.Every("* * * * * *", "tick", func(context.Context) error { runs.Add(1); return nil })
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(2500 * time.Millisecond)
	for _, s := range nodes {
		<-s.Stop().Done() // let in-flight runs finish before counting
	}

	mu.Lock()
	ticks := len(held)
	mu.Unlock()
	if ticks == 0 || int(runs.Load()) != ticks {
		t.Fatalf("runs=%d distinct ticks=%d, want equal and >0", runs.Load(), ticks)
	}
	if int(tries.Load()) < 2*ticks-1 { // both nodes contended (a Stop may race the last tick)
		t.Fatalf("lock tries=%d for %d ticks: second node never contended", tries.Load(), ticks)
	}
}
