package raft

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// WAL persists a node's State: HardState, snapshot and log entries.
//
// Directory layout:
//
//	snap             the latest snapshot, replaced atomically (write snap.tmp,
//	                 fsync, rename)
//	wal-<seq>.log    log segments, replayed in sequence order
//
// A segment is a list of records: [4-byte length][4-byte CRC-32C][payload],
// payload = record type + body. Save writes a whole Ready as one buffer and
// fsyncs once, so a batch costs one disk sync however many entries it holds.
//
// Recovery: a record cut short or failing its checksum at the very end of the
// last segment (or followed only by zero bytes) is a write torn by a crash;
// it is cut off, which is safe because nothing in it was acknowledged (the
// node sends messages only after Save returns). Damage anywhere else means
// acknowledged data is lost, so OpenWAL refuses to start instead of guessing.
//
// Installing or taking a snapshot rewrites the log: snapshot file first, then
// a new segment starting with a reset record, then the old segments are
// removed. A crash at any point between those steps replays to a valid state.
type WAL struct {
	dir    string
	f      *os.File // active segment, open for append
	seq    uint64   // active segment's sequence number
	st     State    // mirror of what is on disk
	broken error    // set after a failed write: the file state is unknown
}

const (
	recHardState = 1
	recEntry     = 2
	recReset     = 3 // the log restarts after the snapshot: drop all entries

	walHeader = 8
	maxRecord = 64 << 20

	snapName  = "snap"
	snapMagic = "ONISNAP1"
)

var crcTable = crc32.MakeTable(crc32.Castagnoli)

// fsyncOff skips fsync. Only the disk-backed simulator sets it: it exercises
// every file and recovery path thousands of times, and a crash there is a
// process stop, which fsync doesn't change.
var fsyncOff = false

func fsync(f *os.File) error {
	if fsyncOff {
		return nil
	}
	return f.Sync()
}

// ErrCorrupt reports damage that recovery must not paper over.
var ErrCorrupt = errors.New("raft: WAL corrupt")

// OpenWAL opens (or creates) the WAL in dir and returns the persisted State
// to pass to New.
func OpenWAL(dir string) (*WAL, State, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, State{}, err
	}
	w := &WAL{dir: dir}
	if err := w.readSnapshot(); err != nil {
		return nil, State{}, err
	}
	segs, err := w.segments()
	if err != nil {
		return nil, State{}, err
	}
	validEnd := int64(0)
	for i, seq := range segs {
		data, err := os.ReadFile(w.segPath(seq))
		if err != nil {
			return nil, State{}, err
		}
		end, err := w.replay(data, i == len(segs)-1)
		if err != nil {
			return nil, State{}, fmt.Errorf("%w: %s: %v", ErrCorrupt, filepath.Base(w.segPath(seq)), err)
		}
		validEnd = end
	}
	if len(segs) == 0 {
		w.seq = 1
		if err := w.writeSegment(w.seq, nil); err != nil {
			return nil, State{}, err
		}
	} else {
		w.seq = segs[len(segs)-1]
	}
	f, err := os.OpenFile(w.segPath(w.seq), os.O_RDWR, 0o600)
	if err != nil {
		return nil, State{}, err
	}
	// Cut a torn tail so new records follow the last good one.
	if st, err := f.Stat(); err == nil && st.Size() != validEnd && len(segs) > 0 {
		if err := f.Truncate(validEnd); err != nil {
			f.Close()
			return nil, State{}, err
		}
		if err := fsync(f); err != nil {
			f.Close()
			return nil, State{}, err
		}
	}
	if _, err := f.Seek(0, 2); err != nil {
		f.Close()
		return nil, State{}, err
	}
	w.f = f
	return w, w.copyState(), nil
}

// Save persists rd's HardState, Snapshot and Entries. Return before sending
// rd.Messages only once Save succeeded; on error the node must stop.
func (w *WAL) Save(rd Ready) error {
	if w.broken != nil {
		return w.broken
	}
	if rd.Snapshot != nil {
		st := w.copyState()
		st.Snapshot = *rd.Snapshot
		st.Entries = slices.Clone(rd.Entries)
		if rd.HardStateChanged {
			st.HardState = rd.HardState
		}
		return w.rewrite(st)
	}
	var buf []byte
	next := w.copyState()
	for _, e := range rd.Entries {
		rec := appendEntryRecord(nil, e)
		if err := applyRecord(&next, rec); err != nil {
			return err
		}
		buf = appendRecord(buf, rec)
	}
	if rd.HardStateChanged {
		rec := appendHardStateRecord(nil, rd.HardState)
		_ = applyRecord(&next, rec)
		buf = appendRecord(buf, rec)
	}
	if len(buf) == 0 {
		return nil
	}
	if _, err := w.f.Write(buf); err != nil {
		w.broken = fmt.Errorf("raft: WAL write: %w", err)
		return w.broken
	}
	if err := fsync(w.f); err != nil {
		w.broken = fmt.Errorf("raft: WAL sync: %w", err)
		return w.broken
	}
	w.st = next
	return nil
}

// Compact records a snapshot taken by the state machine (after Raft.Compact)
// and drops the log entries it covers.
func (w *WAL) Compact(snap Snapshot) error {
	if w.broken != nil {
		return w.broken
	}
	if snap.Index <= w.st.Snapshot.Index {
		return nil
	}
	st := w.copyState()
	st.Snapshot = snap
	st.Entries = slices.DeleteFunc(st.Entries, func(e Entry) bool { return e.Index <= snap.Index })
	return w.rewrite(st)
}

// Close closes the active segment.
func (w *WAL) Close() error {
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}

// rewrite replaces the on-disk state with st: snapshot file, then a fresh
// segment holding a reset record, the HardState and the entries after the
// snapshot, then removal of the older segments.
func (w *WAL) rewrite(st State) error {
	if st.Snapshot.Index != w.st.Snapshot.Index || st.Snapshot.Term != w.st.Snapshot.Term {
		if err := w.writeSnapshot(st.Snapshot); err != nil {
			w.broken = err
			return err
		}
	}
	buf := appendRecord(nil, binary.AppendUvarint([]byte{recReset}, st.Snapshot.Index))
	buf = appendRecord(buf, appendHardStateRecord(nil, st.HardState))
	for _, e := range st.Entries {
		buf = appendRecord(buf, appendEntryRecord(nil, e))
	}
	seq := w.seq + 1
	if err := w.writeSegment(seq, buf); err != nil {
		w.broken = err
		return err
	}
	f, err := os.OpenFile(w.segPath(seq), os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		w.broken = err
		return err
	}
	old := w.f
	w.f, w.seq, w.st = f, seq, st
	if old != nil {
		_ = old.Close()
	}
	// The new segment supersedes everything before it; leftovers would only
	// cost replay time (they replay to the same state).
	if segs, err := w.segments(); err == nil {
		for _, s := range segs {
			if s < seq {
				_ = os.Remove(w.segPath(s))
			}
		}
	}
	return nil
}

// ─────────────────────────── files ──────────────────────────────────

func (w *WAL) segPath(seq uint64) string {
	return filepath.Join(w.dir, fmt.Sprintf("wal-%016x.log", seq))
}

func (w *WAL) segments() ([]uint64, error) {
	ents, err := os.ReadDir(w.dir)
	if err != nil {
		return nil, err
	}
	var segs []uint64
	for _, e := range ents {
		name := e.Name()
		if strings.HasSuffix(name, ".tmp") {
			_ = os.Remove(filepath.Join(w.dir, name)) // an interrupted write
			continue
		}
		var seq uint64
		if n, _ := fmt.Sscanf(name, "wal-%016x.log", &seq); n == 1 {
			segs = append(segs, seq)
		}
	}
	slices.Sort(segs)
	return segs, nil
}

// writeSegment creates segment seq with content atomically.
func (w *WAL) writeSegment(seq uint64, content []byte) error {
	return w.writeAtomic(w.segPath(seq), content)
}

func (w *WAL) writeAtomic(path string, content []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(content); err != nil {
		f.Close()
		return err
	}
	if err := fsync(f); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(w.dir)
}

// syncDir makes a rename durable. Windows has no directory fsync; NTFS
// journals the rename itself.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" || fsyncOff {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (w *WAL) writeSnapshot(s Snapshot) error {
	body := binary.AppendUvarint(nil, s.Index)
	body = binary.AppendUvarint(body, s.Term)
	body = append(body, s.Data...)
	out := append([]byte(snapMagic), 0, 0, 0, 0)
	binary.BigEndian.PutUint32(out[len(snapMagic):], crc32.Checksum(body, crcTable))
	return w.writeAtomic(filepath.Join(w.dir, snapName), append(out, body...))
}

func (w *WAL) readSnapshot() error {
	data, err := os.ReadFile(filepath.Join(w.dir, snapName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// The snapshot is replaced by rename, so it is never torn: any damage is
	// corruption.
	h := len(snapMagic) + 4
	if len(data) < h || string(data[:len(snapMagic)]) != snapMagic ||
		binary.BigEndian.Uint32(data[len(snapMagic):h]) != crc32.Checksum(data[h:], crcTable) {
		return fmt.Errorf("%w: snapshot file damaged", ErrCorrupt)
	}
	body := data[h:]
	idx, n1 := binary.Uvarint(body)
	term, n2 := binary.Uvarint(body[max(n1, 0):])
	if n1 <= 0 || n2 <= 0 {
		return fmt.Errorf("%w: snapshot header", ErrCorrupt)
	}
	w.st.Snapshot = Snapshot{Index: idx, Term: term, Data: slices.Clone(body[n1+n2:])}
	return nil
}

// ─────────────────────────── records ────────────────────────────────

func appendRecord(buf, payload []byte) []byte {
	var h [walHeader]byte
	binary.BigEndian.PutUint32(h[0:4], uint32(len(payload)))
	binary.BigEndian.PutUint32(h[4:8], crc32.Checksum(payload, crcTable))
	return append(append(buf, h[:]...), payload...)
}

func appendHardStateRecord(buf []byte, hs HardState) []byte {
	buf = append(buf, recHardState)
	buf = binary.AppendUvarint(buf, hs.Term)
	buf = binary.AppendUvarint(buf, hs.Vote)
	return binary.AppendUvarint(buf, hs.Commit)
}

func appendEntryRecord(buf []byte, e Entry) []byte {
	buf = append(buf, recEntry)
	buf = binary.AppendUvarint(buf, e.Term)
	buf = binary.AppendUvarint(buf, e.Index)
	return append(buf, e.Data...)
}

// replay applies the records in data to w.st and returns the offset just past
// the last good record. Only the last segment may end in a torn record.
func (w *WAL) replay(data []byte, last bool) (int64, error) {
	off := 0
	for off < len(data) {
		rest := data[off:]
		torn := func(why string) (int64, error) {
			if last {
				return int64(off), nil
			}
			return 0, fmt.Errorf("%s at offset %d of a sealed segment", why, off)
		}
		if len(rest) < walHeader {
			return torn("short header")
		}
		n := int(binary.BigEndian.Uint32(rest[0:4]))
		if n == 0 || n > maxRecord {
			if allZero(rest) {
				return torn("zero-filled tail")
			}
			return 0, fmt.Errorf("bad record length %d at offset %d", n, off)
		}
		if walHeader+n > len(rest) {
			return torn("short record")
		}
		payload := rest[walHeader : walHeader+n]
		if crc32.Checksum(payload, crcTable) != binary.BigEndian.Uint32(rest[4:8]) {
			if allZero(rest[walHeader+n:]) {
				return torn("checksum mismatch at the tail")
			}
			return 0, fmt.Errorf("checksum mismatch at offset %d with records after it", off)
		}
		if err := applyRecord(&w.st, payload); err != nil {
			return 0, fmt.Errorf("offset %d: %v", off, err)
		}
		off += walHeader + n
	}
	return int64(off), nil
}

func allZero(b []byte) bool { return len(bytes.Trim(b, "\x00")) == 0 }

// applyRecord applies one record payload to st (replay and Save share it, so
// the mirror and the disk can't disagree).
func applyRecord(st *State, p []byte) error {
	if len(p) == 0 {
		return errors.New("empty record")
	}
	body := p[1:]
	switch p[0] {
	case recHardState:
		var v [3]uint64
		for i := range v {
			x, n := binary.Uvarint(body)
			if n <= 0 {
				return errors.New("bad hard state")
			}
			v[i], body = x, body[n:]
		}
		st.HardState = HardState{Term: v[0], Vote: v[1], Commit: v[2]}
	case recEntry:
		term, n1 := binary.Uvarint(body)
		if n1 <= 0 {
			return errors.New("bad entry")
		}
		idx, n2 := binary.Uvarint(body[n1:])
		if n2 <= 0 {
			return errors.New("bad entry")
		}
		e := Entry{Term: term, Index: idx, Data: slices.Clone(body[n1+n2:])}
		if e.Index <= st.Snapshot.Index {
			// Covered by the snapshot. It still overwrote whatever followed
			// it (an old segment replayed under a newer snapshot after a crash
			// mid-rewrite), so drop those.
			st.Entries = nil
			return nil
		}
		// An entry at an index we hold replaces it and everything after it
		// (a new leader overwrote a conflicting suffix).
		st.Entries = slices.DeleteFunc(st.Entries, func(x Entry) bool { return x.Index >= e.Index })
		last := st.Snapshot.Index
		if n := len(st.Entries); n > 0 {
			last = st.Entries[n-1].Index
		}
		if e.Index != last+1 {
			return fmt.Errorf("entry %d does not follow %d", e.Index, last)
		}
		st.Entries = append(st.Entries, e)
	case recReset:
		if _, n := binary.Uvarint(body); n <= 0 {
			return errors.New("bad reset")
		}
		st.Entries = nil
	default:
		return fmt.Errorf("unknown record type %d", p[0])
	}
	return nil
}

func (w *WAL) copyState() State {
	return State{HardState: w.st.HardState, Snapshot: w.st.Snapshot, Entries: slices.Clone(w.st.Entries)}
}
