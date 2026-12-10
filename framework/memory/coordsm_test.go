package memory

import (
	"testing"
	"time"
)

// smRun applies cmd at index and returns the result.
func smRun(t *testing.T, sm *coordSM, index uint64, c coordCmd) coordResult {
	t.Helper()
	data, err := encodeCmd(c)
	if err != nil {
		t.Fatal(err)
	}
	r, _ := sm.apply(index, data).(coordResult)
	return r
}

func TestCoordSMLockLifecycle(t *testing.T) {
	sm := newCoordSM()
	if r := smRun(t, sm, 1, coordCmd{Op: opLock, Key: "k", Holder: "a", TTL: time.Minute}); !r.OK || r.Version != 1 {
		t.Fatalf("first lock: %+v", r)
	}
	if r := smRun(t, sm, 2, coordCmd{Op: opLock, Key: "k", Holder: "b", TTL: time.Minute}); r.OK || r.Holder != "a" {
		t.Fatalf("second lock must be refused and name the holder: %+v", r)
	}
	if r := smRun(t, sm, 3, coordCmd{Op: opUnlock, Key: "k", Holder: "b", Token: 1}); r.OK {
		t.Fatal("non-holder unlocked")
	}
	if r := smRun(t, sm, 4, coordCmd{Op: opUnlock, Key: "k", Holder: "a", Token: 1}); !r.OK {
		t.Fatal("holder could not unlock")
	}
	if r := smRun(t, sm, 5, coordCmd{Op: opLock, Key: "k", Holder: "b", TTL: time.Minute}); !r.OK || r.Version != 5 {
		t.Fatalf("relock: %+v (token must be the new grant's index)", r)
	}
}

// TestCoordSMRenewBeatsStaleExpire: an expire proposed for an arming that a
// renew has since replaced must not free the lock.
func TestCoordSMRenewBeatsStaleExpire(t *testing.T) {
	sm := newCoordSM()
	smRun(t, sm, 1, coordCmd{Op: opLock, Key: "k", Holder: "a", TTL: time.Minute})
	if r := smRun(t, sm, 2, coordCmd{Op: opRenew, Key: "k", Holder: "a", Token: 1, TTL: time.Minute}); !r.OK || r.Version != 1 {
		t.Fatalf("renew: %+v (token must stay 1)", r)
	}
	if r := smRun(t, sm, 3, coordCmd{Op: opExpire, Key: "k", Token: 1}); r.OK {
		t.Fatal("stale expire (armed at 1, renewed at 2) freed a live lease")
	}
	if r := smRun(t, sm, 4, coordCmd{Op: opExpire, Key: "k", Token: 2}); !r.OK {
		t.Fatal("expire for the current arming did not free the lock")
	}
	if _, ok := sm.get("k"); ok {
		t.Fatal("lock still present after expiry")
	}
}

func TestCoordSMCAS(t *testing.T) {
	sm := newCoordSM()
	if r := smRun(t, sm, 1, coordCmd{Op: opCAS, Key: "c", Value: "v1"}); !r.OK || r.Version != 1 {
		t.Fatalf("create: %+v", r)
	}
	if r := smRun(t, sm, 2, coordCmd{Op: opCAS, Key: "c", Value: "dup"}); r.OK || r.Version != 1 {
		t.Fatalf("create on an existing key must fail and report version 1: %+v", r)
	}
	if r := smRun(t, sm, 3, coordCmd{Op: opCAS, Key: "c", Expect: 1, Value: "v2"}); !r.OK || r.Version != 3 {
		t.Fatalf("swap: %+v", r)
	}
	if r := smRun(t, sm, 4, coordCmd{Op: opCAS, Key: "c", Expect: 1, Value: "stale"}); r.OK {
		t.Fatal("swap with a stale version succeeded")
	}
	smRun(t, sm, 5, coordCmd{Op: opLock, Key: "l", Holder: "a", TTL: time.Minute})
	if r := smRun(t, sm, 6, coordCmd{Op: opCAS, Key: "l", Expect: 5, Value: "steal"}); r.OK {
		t.Fatal("CAS overwrote a held lock")
	}
	if e, _ := sm.get("c"); e.Value != "v2" {
		t.Fatalf("value %v", e.Value)
	}
}

// TestCoordSMRestoreRestartsDeadlines: after a snapshot restore, deadlines
// run from now (long, never short), and state is identical.
func TestCoordSMRestoreRestartsDeadlines(t *testing.T) {
	a := newCoordSM()
	smRun(t, a, 1, coordCmd{Op: opLock, Key: "k", Holder: "h", TTL: 50 * time.Millisecond})
	smRun(t, a, 2, coordCmd{Op: opCAS, Key: "c", Value: int64(7)})
	time.Sleep(60 * time.Millisecond)
	if len(a.expired(time.Now())) != 1 {
		t.Fatal("setup: lock should be due")
	}
	b := newCoordSM()
	b.restore(a.snapshot())
	if len(b.expired(time.Now())) != 0 {
		t.Fatal("restored lease was due immediately: deadlines must restart from the restore")
	}
	if e, ok := b.get("c"); !ok || e.Value != int64(7) || e.Version != 2 {
		t.Fatalf("restored CAS key: %+v", e)
	}
	if e, ok := b.get("k"); !ok || e.Holder != "h" || e.Version != 1 {
		t.Fatalf("restored lock: %+v", e)
	}
}
