// Package raft is Oni Memory's consensus core: the Raft algorithm (Ongaro &
// Ousterhout, "In Search of an Understandable Consensus Algorithm", Figure 2,
// plus PreVote and CheckQuorum from the dissertation) as a pure state machine.
//
// There are no goroutines, network, disk or clocks inside. The caller drives
// it: Tick on a timer, Step with received messages, Propose new commands, and
// then handle a Ready batch in this order:
//
//  1. persist Ready.HardState, Ready.Snapshot and Ready.Entries (fsync);
//  2. send Ready.Messages;
//  3. apply Ready.Snapshot, then Ready.CommittedEntries, to the state machine;
//  4. call Advance.
//
// Persisting before sending is what makes votes and acknowledgements durable
// promises; a node that restarts without its persisted State is unsafe.
//
// Membership is static (no configuration changes). All randomness comes from
// Config.Rand so a simulation with a fixed seed replays exactly.
package raft

import (
	"errors"
	"math/rand"
)

// Entry is one log entry. Data is opaque to raft; an empty Data entry is the
// no-op a new leader appends to commit entries from earlier terms.
type Entry struct {
	Term  uint64
	Index uint64
	Data  []byte
}

// HardState is the state that must be on disk before any message is sent.
type HardState struct {
	Term   uint64
	Vote   uint64 // 0 = none
	Commit uint64
}

// Snapshot is the state machine image up to and including Index.
type Snapshot struct {
	Index uint64
	Term  uint64
	Data  []byte
}

// State is what a node persisted; pass it to New on restart.
type State struct {
	HardState HardState
	Snapshot  Snapshot
	Entries   []Entry // entries after Snapshot.Index, contiguous
}

// MsgType identifies a message.
type MsgType uint8

const (
	MsgPreVote MsgType = iota + 1
	MsgPreVoteResp
	MsgVote
	MsgVoteResp
	MsgApp     // AppendEntries; an empty one is a heartbeat
	MsgAppResp // also answers MsgSnap
	MsgSnap    // InstallSnapshot
	// MsgReadIndex asks the leader for a read index (from a follower);
	// MsgReadIndexResp carries it back. See Raft.ReadIndex.
	MsgReadIndex
	MsgReadIndexResp
)

// Message is the only thing nodes exchange.
type Message struct {
	Type MsgType
	From uint64
	To   uint64
	Term uint64

	// Vote requests: the candidate's last log term and index.
	// MsgApp: term and index of the entry preceding Entries.
	// MsgAppResp: the index the follower now matches up to (or, with Reject,
	// a hint: the follower's last index).
	LogTerm uint64
	Index   uint64

	Entries  []Entry
	Commit   uint64
	Reject   bool
	Snapshot *Snapshot

	// Context identifies a read request: carried by MsgReadIndex(Resp) and
	// by the heartbeat that confirms leadership for it, echoed in the
	// heartbeat's MsgAppResp.
	Context []byte
}

// ReadState answers a ReadIndex request: once the node has applied Index,
// its state machine reflects every write committed before the request.
type ReadState struct {
	Index   uint64
	Context []byte
}

// Ready is a batch of work for the caller; see the package comment.
type Ready struct {
	HardState        HardState // valid when HardStateChanged
	HardStateChanged bool
	// Snapshot, if non-nil, replaces the stored log up to its Index and must
	// be restored into the state machine before CommittedEntries are applied.
	Snapshot *Snapshot
	// Entries must be stored: first delete any stored entries with Index >=
	// Entries[0].Index, then append.
	Entries          []Entry
	Messages         []Message
	CommittedEntries []Entry
	ReadStates       []ReadState
}

// ErrNotLeader is returned by Propose on a node that is not the leader.
var ErrNotLeader = errors.New("raft: not the leader")

// Config configures a node.
type Config struct {
	ID    uint64
	Peers []uint64 // every member, including ID; must be identical on all nodes

	// ElectionTick is the base election timeout in ticks; the actual timeout
	// is randomized in [ElectionTick, 2*ElectionTick). HeartbeatTick must be
	// well below it. Typical: 10 and 1 with a 100ms tick.
	ElectionTick  int
	HeartbeatTick int

	// MaxMsgEntries caps entries per MsgApp (default 64).
	MaxMsgEntries int
	// MaxMsgBytes caps the entry data per MsgApp (default 1 MiB); a single
	// larger entry still goes alone. The transport has a frame limit, so a
	// count-only batch of big entries could never be delivered.
	MaxMsgBytes int

	Rand *rand.Rand // election jitter; seeded for deterministic tests
}
