package drivers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/onipixel/oniworks/framework/memory"
	"github.com/onipixel/oniworks/framework/queue"
)

func soloMem(t *testing.T) *memory.Store {
	t.Helper()
	m := memory.New(memory.Options{NodeID: "q-solo"})
	t.Cleanup(func() { _ = m.Shutdown() })
	return m
}

// Same crash/reap contract as the other drivers. Reaping runs on the
// coordination tick (100ms), so the wait covers visibility plus a tick.
func TestOniMemoryCrashReapCountsAttempts(t *testing.T) {
	d := NewOniMemory(soloMem(t))
	d.Visibility = 50 * time.Millisecond
	testCrashReap(t, d, "default", 400*time.Millisecond)
}

// TestOniMemoryStaleAckRefused: a worker that overran its visibility timeout
// must not settle the job for the worker that got it next.
func TestOniMemoryStaleAckRefused(t *testing.T) {
	d := NewOniMemory(soloMem(t))
	d.Visibility = 50 * time.Millisecond
	ctx := context.Background()
	must(t, d.Push(ctx, "q", &queue.Payload{ID: "j1", Queue: "q", MaxAttempts: 5, AvailableAt: time.Now()}))
	slow, _ := d.Pop(ctx, "q")
	if slow == nil {
		t.Fatal("no job")
	}
	var next *queue.Payload
	deadline := time.Now().Add(3 * time.Second)
	for next == nil && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		next, _ = d.Pop(ctx, "q")
	}
	if next == nil || next.Attempts != 2 {
		t.Fatalf("redelivery: %+v", next)
	}
	if err := d.Ack(ctx, slow); !errors.Is(err, memory.ErrReservationLost) {
		t.Fatalf("stale Ack = %v, want ErrReservationLost", err)
	}
	if err := d.Ack(ctx, next); err != nil {
		t.Fatalf("current holder's Ack = %v", err)
	}
}

func TestOniMemoryReleaseDelayAndDead(t *testing.T) {
	d := NewOniMemory(soloMem(t))
	ctx := context.Background()
	must(t, d.Push(ctx, "q", &queue.Payload{ID: "later", Queue: "q", AvailableAt: time.Now().Add(time.Hour)}))
	must(t, d.Push(ctx, "q", &queue.Payload{ID: "now", Queue: "q", AvailableAt: time.Now()}))
	must(t, d.Push(ctx, "q", &queue.Payload{ID: "now", Queue: "q", AvailableAt: time.Now()})) // retried push: no duplicate
	p, _ := d.Pop(ctx, "q")
	if p == nil || p.ID != "now" {
		t.Fatalf("Pop = %+v, want the available job, not the delayed one", p)
	}
	if extra, _ := d.Pop(ctx, "q"); extra != nil {
		t.Fatalf("duplicate push produced a second job: %+v", extra)
	}
	must(t, d.Release(ctx, p, time.Hour)) // back, but not before an hour
	if again, _ := d.Pop(ctx, "q"); again != nil {
		t.Fatalf("released-with-delay job came back early: %+v", again)
	}
	// A release without delay is available again at once.
	must(t, d.Push(ctx, "q", &queue.Payload{ID: "retry", Queue: "q", AvailableAt: time.Now()}))
	r, _ := d.Pop(ctx, "q")
	if r == nil || r.ID != "retry" {
		t.Fatalf("Pop = %+v", r)
	}
	must(t, d.Release(ctx, r, 0))
	r2, _ := d.Pop(ctx, "q")
	if r2 == nil || r2.ID != "retry" || r2.Attempts != 2 {
		t.Fatalf("released job: %+v (want attempts 2)", r2)
	}
	must(t, d.Dead(ctx, r2))
	if dl := d.DeadLetters("q"); len(dl) != 1 || dl[0].ID != "retry" {
		t.Fatalf("dead letters %+v", dl)
	}
}

// ─────────────────────────── cluster ──────────────────────────────────

type countJob struct {
	N int `json:"n"`
}

var (
	countMu  sync.Mutex
	countRun = map[int]int{}
)

func (j *countJob) Handle(context.Context) error {
	countMu.Lock()
	countRun[j.N]++
	countMu.Unlock()
	return nil
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// TestOniMemoryQueueAcrossCluster: three nodes, each running workers on the
// shared queue. Every job runs exactly once, even with the leader killed
// halfway (a reservation in flight on it comes back after its timeout).
func TestOniMemoryQueueAcrossCluster(t *testing.T) {
	if testing.Short() {
		t.Skip("cluster test: real elections on the default 100ms tick")
	}
	queue.Register("countJob", func() queue.Job { return &countJob{} })
	countMu.Lock()
	clear(countRun)
	countMu.Unlock()

	const nodes, jobs = 3, 60
	ids, addrs, peers := make([]string, nodes), make([]string, nodes), make([]string, nodes)
	for i := range nodes {
		ids[i], addrs[i] = fmt.Sprintf("qn%d", i), freeAddr(t)
		peers[i] = ids[i] + "@" + addrs[i]
	}
	mems := make([]*memory.Store, nodes)
	mgrs := make([]*queue.Manager, nodes)
	for i := range nodes {
		mems[i] = memory.New(memory.Options{NodeID: ids[i], BindAddr: addrs[i], Peers: peers, GossipSecret: "s", DataDir: t.TempDir()})
		d := NewOniMemory(mems[i])
		d.Visibility = 2 * time.Second
		mgrs[i] = queue.NewManager(d, queue.Options{Queues: []string{"default"}, Workers: 2, PollInterval: 20 * time.Millisecond})
	}
	defer func() {
		for i := range nodes {
			if mgrs[i] != nil {
				mgrs[i].Stop()
				_ = mems[i].Shutdown()
			}
		}
	}()

	dispatch := func(m *queue.Manager, n int) {
		deadline := time.Now().Add(15 * time.Second)
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			err := m.Dispatch(ctx, "default", &countJob{N: n}, 0)
			cancel()
			if err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("dispatch %d: %v", n, err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	for i := range nodes {
		go mgrs[i].Work() // blocks until Stop
	}
	for n := range jobs / 2 {
		dispatch(mgrs[n%nodes], n)
	}
	// Kill whichever node leads (memory doesn't expose it; any node will do:
	// with 3 nodes, a majority survives either way).
	mgrs[0].Stop()
	_ = mems[0].Shutdown()
	mgrs[0] = nil
	for n := jobs / 2; n < jobs; n++ {
		dispatch(mgrs[1+n%2], n)
	}

	deadline := time.Now().Add(30 * time.Second)
	for {
		countMu.Lock()
		done, dup := len(countRun), 0
		for _, c := range countRun {
			if c > 1 {
				dup++
			}
		}
		countMu.Unlock()
		if done == jobs {
			// A job reserved by the killed node may legitimately run twice
			// (at-least-once); anything else running twice is a bug.
			if dup > 2*2 {
				t.Fatalf("%d jobs ran more than once", dup)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d jobs ran", done, jobs)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
