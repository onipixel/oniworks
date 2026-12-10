package memory

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/onipixel/oniworks/framework/memory/internal/raft"
)

func bigSnapMsg(n int) raft.Message {
	data := make([]byte, n)
	for i := range data {
		data[i] = byte(i * 7)
	}
	return raft.Message{Type: raft.MsgSnap, From: 1, To: 2, Term: 3,
		Snapshot: &raft.Snapshot{Index: 40, Term: 3, Data: data}}
}

func TestSnapshotChunksRoundTrip(t *testing.T) {
	m := bigSnapMsg(10_000)
	chunks := splitSnapshot(m, 1, 3000)
	if len(chunks) != 4 {
		t.Fatalf("%d chunks, want 4", len(chunks))
	}
	ca := chunkAssembler{}
	var full *raft.Message
	for i, ch := range chunks {
		if got := ca.add(ch); got != nil {
			if i != len(chunks)-1 {
				t.Fatal("completed before the last chunk")
			}
			full = got
		}
		ca.add(ch) // a duplicate must be ignored
	}
	if full == nil || full.Snapshot.Index != 40 || !bytes.Equal(full.Snapshot.Data, m.Snapshot.Data) {
		t.Fatal("reassembled snapshot differs from the original")
	}
	if len(ca) != 0 {
		t.Fatal("finished transfer still held")
	}
}

func TestSnapshotChunksNewTransferReplacesOld(t *testing.T) {
	ca := chunkAssembler{}
	old := splitSnapshot(bigSnapMsg(9000), 1, 3000)
	ca.add(old[0])
	ca.add(old[1]) // old[2] is lost; the leader later resends a fresh transfer
	fresh := splitSnapshot(bigSnapMsg(9000), 1, 3000)
	if ca.add(fresh[1]) != nil || ca[1].id != old[0].ID {
		t.Fatal("a non-first chunk of a new transfer displaced the one in progress")
	}
	var full *raft.Message
	for _, ch := range fresh {
		if got := ca.add(ch); got != nil {
			full = got
		}
	}
	if full == nil {
		t.Fatal("fresh transfer did not complete (its first chunk should replace the stalled one)")
	}
	if ca.add(old[2]) != nil || len(ca) != 0 {
		t.Fatal("a late chunk of the abandoned transfer was kept")
	}
}

func TestSnapshotChunksRejectAbsurdSizes(t *testing.T) {
	ca := chunkAssembler{}
	if ca.add(&snapChunk{From: 1, ID: 1, Seq: 0, Total: maxSnapshotBytes/snapChunkBytes + 2}) != nil || len(ca) != 0 {
		t.Fatal("accepted a transfer over the reassembly limit")
	}
	if ca.add(&snapChunk{From: 1, ID: 1, Seq: 5, Total: 3}) != nil || len(ca) != 0 {
		t.Fatal("accepted a chunk past its own total")
	}
}

// TestSnapshotResendWaitsForLink: Raft re-sends an unanswered snapshot every
// election timeout; a copy must not be queued behind one still on the wire.
func TestSnapshotResendWaitsForLink(t *testing.T) {
	pc := &peerConn{nodeID: "b", rout: make(chan gossipMsg, raftQueueSize)}
	c := &coordinator{self: 1, names: map[uint64]string{2: "b"},
		g: &gossipTransport{conns: map[string]*peerConn{"b:1": pc}}}
	m := bigSnapMsg(9 << 20) // 3 chunks
	c.sendRaft(m)
	c.sendRaft(m)
	if n := len(pc.rout); n != 3 {
		t.Fatalf("queued %d chunks after a resend mid-transfer, want 3", n)
	}
	for len(pc.rout) > 0 {
		<-pc.rout
	}
	c.sendRaft(m)
	if n := len(pc.rout); n != 3 {
		t.Fatalf("queued %d chunks once the link drained, want 3", n)
	}
}

// TestCoordBigSnapshotCatchUp: a node that was down catches up through a
// snapshot over the 8 MiB frame limit (about 12 MiB here), sent in chunks.
func TestCoordBigSnapshotCatchUp(t *testing.T) {
	c := newCoordCluster(t, 3, 5)
	c.leader()
	c.stop(2)
	var want []string
	for i := range 40 {
		cmd := fmt.Sprintf("%02d-%s", i, strings.Repeat("x", 300<<10)) // ~300 KiB each
		c.proposeRetry(i%2, cmd)
		want = append(want, cmd)
	}
	if size := len(c.sms[0].snapshot()); size <= 8<<20 {
		t.Fatalf("setup: snapshot is %d bytes, not over the 8 MiB frame", size)
	}
	waitFor(t, "the survivors to compact", func() bool {
		return c.stores[0].coord.snapIndexSafe() > 20 && c.stores[1].coord.snapIndexSafe() > 20
	})
	c.start(2)
	c.proposeRetry(2, "tail")
	c.converged(append(want, "tail"))
	c.sms[2].mu.Lock()
	restored := c.sms[2].restores
	c.sms[2].mu.Unlock()
	if restored == 0 {
		t.Fatal("caught up without a snapshot: compaction never forced one")
	}
}
