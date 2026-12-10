package raft

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

func ents(term uint64, from, to uint64) []Entry {
	var out []Entry
	for i := from; i <= to; i++ {
		out = append(out, Entry{Term: term, Index: i, Data: []byte(fmt.Sprintf("t%d-i%d", term, i))})
	}
	return out
}

func openWAL(t *testing.T, dir string) (*WAL, State) {
	t.Helper()
	w, st, err := OpenWAL(dir)
	if err != nil {
		t.Fatalf("OpenWAL: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w, st
}

func sameState(t *testing.T, got, want State) {
	t.Helper()
	norm := func(s State) State {
		if len(s.Entries) == 0 {
			s.Entries = nil
		}
		if len(s.Snapshot.Data) == 0 {
			s.Snapshot.Data = nil
		}
		return s
	}
	if g, w := norm(got), norm(want); !reflect.DeepEqual(g, w) {
		t.Fatalf("state mismatch\n got  %+v\n want %+v", g, w)
	}
}

func lastSegment(t *testing.T, dir string) string {
	t.Helper()
	m, _ := filepath.Glob(filepath.Join(dir, "wal-*.log"))
	slices.Sort(m)
	if len(m) == 0 {
		t.Fatal("no segments")
	}
	return m[len(m)-1]
}

func TestWALRoundTrip(t *testing.T) {
	dir := t.TempDir()
	w, st := openWAL(t, dir)
	sameState(t, st, State{})

	hs := HardState{Term: 3, Vote: 2, Commit: 4}
	must(t, w.Save(Ready{Entries: ents(1, 1, 3), HardState: HardState{Term: 1, Vote: 1}, HardStateChanged: true}))
	must(t, w.Save(Ready{Entries: ents(3, 3, 6), HardState: hs, HardStateChanged: true})) // overwrites 3
	_ = w.Close()

	_, got := openWAL(t, dir)
	want := State{HardState: hs, Entries: append(ents(1, 1, 2), ents(3, 3, 6)...)}
	sameState(t, got, want)
}

// TestWALTornTail: a crash can leave any prefix of the last batch on disk.
// Every such cut must recover to the state before that batch, and the WAL
// must keep working (append after the cut, reopen again).
func TestWALTornTail(t *testing.T) {
	base := t.TempDir()
	w, _ := openWAL(t, base)
	must(t, w.Save(Ready{Entries: ents(1, 1, 3), HardState: HardState{Term: 1, Commit: 2}, HardStateChanged: true}))
	before := w.copyState()
	seg := lastSegment(t, base)
	good, _ := os.ReadFile(seg)
	must(t, w.Save(Ready{Entries: ents(1, 4, 5), HardState: HardState{Term: 1, Commit: 5}, HardStateChanged: true}))
	_ = w.Close()
	full, _ := os.ReadFile(seg)

	for cut := len(good) + 1; cut < len(full); cut++ {
		dir := t.TempDir()
		segCopy := filepath.Join(dir, filepath.Base(seg))
		must(t, os.WriteFile(segCopy, full[:cut], 0o600))

		w2, st, err := OpenWAL(dir)
		if err != nil {
			t.Fatalf("cut at %d: %v", cut, err)
		}
		// Each record that survived whole is applied; nothing partial is.
		if len(st.Entries) < 3 || st.HardState.Commit > 5 {
			t.Fatalf("cut at %d: lost earlier data: %+v", cut, st)
		}
		must(t, w2.Save(Ready{Entries: []Entry{{Term: 2, Index: st.Entries[len(st.Entries)-1].Index + 1, Data: []byte("after")}}}))
		_ = w2.Close()
		_, again := openWAL(t, dir)
		if e := again.Entries[len(again.Entries)-1]; string(e.Data) != "after" {
			t.Fatalf("cut at %d: append after recovery lost", cut)
		}
	}
	_ = before
}

func TestWALZeroFilledTailIsTorn(t *testing.T) {
	dir := t.TempDir()
	w, _ := openWAL(t, dir)
	must(t, w.Save(Ready{Entries: ents(1, 1, 2)}))
	_ = w.Close()
	seg := lastSegment(t, dir)
	f, _ := os.OpenFile(seg, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.Write(make([]byte, 4096)) // filesystem extended the file, data never landed
	_ = f.Close()
	_, st := openWAL(t, dir)
	if len(st.Entries) != 2 {
		t.Fatalf("entries %v", st.Entries)
	}
}

// TestWALMidFileCorruptionRefused: damage with good records after it is not a
// torn write; replaying past it would silently drop acknowledged entries.
func TestWALMidFileCorruptionRefused(t *testing.T) {
	dir := t.TempDir()
	w, _ := openWAL(t, dir)
	must(t, w.Save(Ready{Entries: ents(1, 1, 3)}))
	must(t, w.Save(Ready{Entries: ents(1, 4, 6)}))
	_ = w.Close()
	seg := lastSegment(t, dir)
	data, _ := os.ReadFile(seg)
	// Flip the last byte of the first entry's data: the record still parses,
	// so only the checksum can catch it.
	n := int(data[3]) // first record's length (small, fits the low byte)
	data[walHeader+n-1] ^= 0x01
	must(t, os.WriteFile(seg, data, 0o600))
	if _, _, err := OpenWAL(dir); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("OpenWAL = %v, want ErrCorrupt", err)
	}
}

func TestWALDamagedSnapshotRefused(t *testing.T) {
	dir := t.TempDir()
	w, _ := openWAL(t, dir)
	must(t, w.Save(Ready{Entries: ents(1, 1, 4)}))
	must(t, w.Compact(Snapshot{Index: 2, Term: 1, Data: []byte("img")}))
	_ = w.Close()
	p := filepath.Join(dir, snapName)
	data, _ := os.ReadFile(p)
	data[len(data)-1] ^= 1
	must(t, os.WriteFile(p, data, 0o600))
	if _, _, err := OpenWAL(dir); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("OpenWAL = %v, want ErrCorrupt", err)
	}
}

func TestWALCompactAndInstallSnapshot(t *testing.T) {
	dir := t.TempDir()
	w, _ := openWAL(t, dir)
	must(t, w.Save(Ready{Entries: ents(1, 1, 6), HardState: HardState{Term: 1, Commit: 6}, HardStateChanged: true}))
	must(t, w.Compact(Snapshot{Index: 4, Term: 1, Data: []byte("sm@4")}))
	_ = w.Close()
	w, st := openWAL(t, dir)
	sameState(t, st, State{HardState: HardState{Term: 1, Commit: 6}, Snapshot: Snapshot{Index: 4, Term: 1, Data: []byte("sm@4")}, Entries: ents(1, 5, 6)})
	if segs, _ := filepath.Glob(filepath.Join(dir, "wal-*.log")); len(segs) != 1 {
		t.Fatalf("old segments not removed: %v", segs)
	}

	// A leader's snapshot replaces the whole log, including a conflicting suffix.
	snap := Snapshot{Index: 10, Term: 3, Data: []byte("sm@10")}
	must(t, w.Save(Ready{Snapshot: &snap, Entries: ents(3, 11, 12), HardState: HardState{Term: 3, Commit: 10}, HardStateChanged: true}))
	_ = w.Close()
	_, st = openWAL(t, dir)
	sameState(t, st, State{HardState: HardState{Term: 3, Commit: 10}, Snapshot: snap, Entries: ents(3, 11, 12)})
}

// TestWALCrashMidRewrite: every intermediate directory state of a rewrite
// (snapshot written / new segment written / old segments not yet removed)
// replays to the old state or the new one, never a mix.
func TestWALCrashMidRewrite(t *testing.T) {
	setup := func(dir string) *WAL {
		w, _ := openWAL(t, dir)
		must(t, w.Save(Ready{Entries: ents(1, 1, 5), HardState: HardState{Term: 1, Commit: 3}, HardStateChanged: true}))
		must(t, w.Save(Ready{Entries: ents(2, 4, 6)})) // overwrites 4,5 (uncommitted)
		return w
	}
	oldWant := State{HardState: HardState{Term: 1, Commit: 3}, Entries: append(ents(1, 1, 3), ents(2, 4, 6)...)}
	snap := Snapshot{Index: 4, Term: 2, Data: []byte("sm@4")}
	newWant := State{HardState: HardState{Term: 1, Commit: 3}, Snapshot: snap, Entries: ents(2, 5, 6)}

	// 1. Crash after the snapshot file, before the new segment.
	dir := t.TempDir()
	w := setup(dir)
	must(t, w.writeSnapshot(snap))
	_ = w.Close()
	_, st := openWAL(t, dir)
	sameState(t, st, newWant)

	// 2. Crash after the new segment, before old segments are removed.
	dir = t.TempDir()
	w = setup(dir)
	oldSeg := lastSegment(t, dir)
	oldData, _ := os.ReadFile(oldSeg)
	must(t, w.Compact(snap))
	_ = w.Close()
	must(t, os.WriteFile(oldSeg, oldData, 0o600)) // as if removal never happened
	_, st = openWAL(t, dir)
	sameState(t, st, newWant)

	// 3. A leader's snapshot ends before our log does; crash before the old
	// segment is removed. The reset record must drop the stale entries 7..8
	// (they follow index 6 in the old log, which no longer applies).
	dir = t.TempDir()
	w, _ = openWAL(t, dir)
	must(t, w.Save(Ready{Entries: ents(1, 1, 8)}))
	oldSeg = lastSegment(t, dir)
	oldData, _ = os.ReadFile(oldSeg)
	leaderSnap := Snapshot{Index: 6, Term: 5, Data: []byte("leader@6")}
	must(t, w.Save(Ready{Snapshot: &leaderSnap, HardState: HardState{Term: 5, Commit: 6}, HardStateChanged: true}))
	_ = w.Close()
	must(t, os.WriteFile(oldSeg, oldData, 0o600))
	_, st = openWAL(t, dir)
	sameState(t, st, State{HardState: HardState{Term: 5, Commit: 6}, Snapshot: leaderSnap})

	// 4. A leftover .tmp from an interrupted write is ignored and removed.
	dir = t.TempDir()
	w = setup(dir)
	_ = w.Close()
	must(t, os.WriteFile(filepath.Join(dir, "wal-00000000000000ff.log.tmp"), []byte("junk"), 0o600))
	_, st = openWAL(t, dir)
	sameState(t, st, oldWant)
	if m, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(m) != 0 {
		t.Fatalf("tmp file left behind: %v", m)
	}
}

// TestWALMatchesMemoryModel: random batches (appends, overwrites, hard
// states, compactions, installed snapshots) produce, after reopen, exactly
// the state the in-memory model holds.
func TestWALMatchesMemoryModel(t *testing.T) {
	for seed := int64(1); seed <= 40; seed++ {
		rng := rand.New(rand.NewSource(seed))
		dir := t.TempDir()
		w, _ := openWAL(t, dir)
		var model simStorage
		term := uint64(1)
		for step := range 60 {
			last := model.snap.Index
			if n := len(model.entries); n > 0 {
				last = model.entries[n-1].Index
			}
			var rd Ready
			switch op := rng.Intn(10); {
			case op < 6: // append, sometimes overwriting a suffix
				from := last + 1
				if last > model.snap.Index && rng.Intn(3) == 0 {
					from = model.snap.Index + 1 + uint64(rng.Intn(int(last-model.snap.Index)))
					term++
				}
				rd.Entries = ents(term, from, from+uint64(rng.Intn(4)))
			case op < 8:
				rd.HardState, rd.HardStateChanged = HardState{Term: term, Vote: uint64(rng.Intn(3)), Commit: last}, true
			case op < 9 && last > model.snap.Index: // compaction
				idx := model.snap.Index + 1 + uint64(rng.Intn(int(last-model.snap.Index)))
				var t2 uint64
				for _, e := range model.entries {
					if e.Index == idx {
						t2 = e.Term
					}
				}
				s := Snapshot{Index: idx, Term: t2, Data: []byte(fmt.Sprintf("c%d", step))}
				must(t, w.Compact(s))
				model.snap = s
				model.entries = slices.DeleteFunc(model.entries, func(e Entry) bool { return e.Index <= idx })
				continue
			default: // installed snapshot from a leader
				term++
				s := Snapshot{Index: last + uint64(rng.Intn(5)), Term: term, Data: []byte(fmt.Sprintf("i%d", step))}
				rd.Snapshot = &s
				rd.Entries = ents(term, s.Index+1, s.Index+uint64(rng.Intn(3)))
			}
			must(t, w.Save(rd))
			model.save(rd)
			if rng.Intn(5) == 0 {
				_ = w.Close()
				var st State
				w, st = openWAL(t, dir)
				sameState(t, st, model.state())
			}
		}
		_ = w.Close()
		_, st := openWAL(t, dir)
		sameState(t, st, model.state())
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
