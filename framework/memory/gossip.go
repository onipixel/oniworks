package memory

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/gob"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/onipixel/oniworks/framework/memory/internal/raft"
)

// maxGossipMsgBytes caps a single decoded gossip message to bound memory use
// from a hostile or buggy peer.
const maxGossipMsgBytes = 8 << 20 // 8 MiB

// handshakeTimeout bounds the auth exchange so a silent peer cannot hold a
// connection (and an accept slot) open indefinitely.
const handshakeTimeout = 10 * time.Second

// gossipWriteTimeout bounds a single framed write to a peer. A peer that stops
// reading (dead TCP window) trips the deadline and is dropped instead of
// wedging the writer goroutine forever.
const gossipWriteTimeout = 5 * time.Second

// peerQueueSize is the per-peer outbound message queue capacity. If a peer
// falls this far behind, it is dropped (the connection is closed and re-dialed)
// rather than letting the backlog grow without bound.
const peerQueueSize = 1024

// catchUpBatch is how many state items one catch-up frame carries.
const catchUpBatch = 256

// gossipMsg is the wire format for peer-to-peer sync messages.
type gossipMsg struct {
	Type      string        // "set", "delete", "publish", "counter", "batch"
	Key       string        // for set/delete/counter
	Value     any           // for set/publish
	ExpiresAt time.Time     // for set/counter; for a catch-up delete, the tombstone's GC time
	Clock     ClockValue    // for set/delete; the epoch for counter
	Topic     string        // for publish
	Counter   *counter      // for counter
	Items     []gossipMsg   // for batch: catch-up state items
	Raft      *raft.Message // for raft: a consensus message
	Data      []byte        // for raft-fwd: a proposal forwarded to the leader
	Chunk     *snapChunk    // for raft-chunk: part of a large snapshot message
}

// raftQueueSize is the per-peer queue for consensus messages, separate from
// (and written ahead of) KV deltas so a burst of deltas or a long catch-up
// can't delay heartbeats into a spurious election. Raft tolerates loss, so a
// full queue drops the message, not the peer.
const raftQueueSize = 256

// gossipTransport manages TCP connections to peer nodes and broadcasts
// delta messages (set/delete/publish) to all of them.
type gossipTransport struct {
	store      *Store
	peers      []peer
	memberHash [32]byte // zero for a gossip-only cluster (see parsePeers)
	members    []string // node IDs that may join; nil for a gossip-only cluster
	secret     string
	// peerIPs caches the addresses the configured peers resolve to: the only
	// sources an inbound connection may come from (see allowedSource).
	srcMu     sync.Mutex
	peerIPs   map[string]bool
	peerIPsAt time.Time
	conns     map[string]*peerConn
	mu        sync.RWMutex
	// listener is created synchronously in newGossipTransport (before any
	// transport goroutine starts), so stop can read it without a data race.
	listener net.Listener
	// inbound tracks accepted peer connections so stop can close them and
	// unblock their readLoops (previously they leaked on shutdown).
	inMu    sync.Mutex
	inbound map[net.Conn]struct{}
	done    chan struct{}
	logger  *slog.Logger
}

// peerConn wraps an outbound peer connection with a buffered outbound queue
// drained by a single writer goroutine. One writer per peer (instead of one
// goroutine per message) keeps send order intact and bounds the cost of a
// stuck peer: every framed write carries a deadline, and the peer is dropped
// (connection closed, re-dialed by maintainConn) on a write error, a deadline
// trip, or queue overflow.
type peerConn struct {
	nodeID    string // the peer's node ID, from its hello
	conn      net.Conn
	out       chan gossipMsg
	rout      chan gossipMsg // consensus messages, written first
	done      chan struct{}  // closed when the peer is dropped
	closeOnce sync.Once
	logger    *slog.Logger
	// catchUp, if set, is streamed before any queued delta: this node's full
	// state, so a peer that was down or disconnected converges. Deltas queued
	// meanwhile follow it; both merge idempotently, so order doesn't matter.
	catchUp []gossipMsg
}

func newPeerConn(conn net.Conn, logger *slog.Logger, catchUp []gossipMsg) *peerConn {
	p := &peerConn{
		conn:    conn,
		out:     make(chan gossipMsg, peerQueueSize),
		rout:    make(chan gossipMsg, raftQueueSize),
		done:    make(chan struct{}),
		logger:  logger,
		catchUp: catchUp,
	}
	go p.writeLoop()
	return p
}

// enqueue queues msg for the writer goroutine. Non-blocking: if the peer's
// queue is full (peer stuck or hopelessly behind) the peer is dropped.
// Reports whether the message was queued.
func (p *peerConn) enqueue(msg gossipMsg) bool {
	select {
	case <-p.done:
		return false
	default:
	}
	select {
	case p.out <- msg:
		return true
	default:
		p.logger.Warn("gossip: peer send queue overflow, dropping peer",
			"remote", p.conn.RemoteAddr())
		p.close()
		return false
	}
}

// writeLoop is the single writer goroutine for this peer. It gob-encodes and
// frames each queued message in order, under a write deadline.
func (p *peerConn) writeLoop() {
	for i := 0; i < len(p.catchUp); i += catchUpBatch {
		if !p.writeRaft() {
			return
		}
		batch := p.catchUp[i:min(i+catchUpBatch, len(p.catchUp))]
		if !p.write(gossipMsg{Type: "batch", Items: batch}) {
			return
		}
	}
	p.catchUp = nil
	for {
		if !p.writeRaft() {
			return
		}
		select {
		case <-p.done:
			return
		case msg := <-p.rout:
			if !p.write(msg) {
				return
			}
		case msg := <-p.out:
			if !p.write(msg) {
				return
			}
		}
	}
}

// writeRaft writes every queued consensus message first.
func (p *peerConn) writeRaft() bool {
	for {
		select {
		case msg := <-p.rout:
			if !p.write(msg) {
				return false
			}
		default:
			return true
		}
	}
}

// enqueueRaft queues a consensus message, dropping it if the queue is full.
func (p *peerConn) enqueueRaft(msg gossipMsg) {
	select {
	case p.rout <- msg:
	default:
	}
}

// write encodes and frames msg under a write deadline. It reports false when
// the peer was dropped. An oversized batch is retried item by item, so one big
// value never blocks the rest of a catch-up.
func (p *peerConn) write(msg gossipMsg) bool {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(msg); err != nil {
		p.logger.Warn("gossip: encode error", "error", err)
		return true
	}
	if buf.Len() > maxGossipMsgBytes {
		if msg.Type == "batch" && len(msg.Items) > 1 {
			for _, it := range msg.Items {
				if !p.write(it) {
					return false
				}
			}
			return true
		}
		p.logger.Warn("gossip: message too large, skipping", "bytes", buf.Len())
		return true
	}
	_ = p.conn.SetWriteDeadline(time.Now().Add(gossipWriteTimeout))
	if err := writeMsgFrame(p.conn, buf.Bytes()); err != nil {
		p.logger.Warn("gossip: write failed, dropping peer",
			"remote", p.conn.RemoteAddr(), "error", err)
		p.close()
		return false
	}
	return true
}

// close drops the peer: stops the writer goroutine and closes the connection
// (which also unblocks the readLoop, letting maintainConn reconnect).
func (p *peerConn) close() {
	p.closeOnce.Do(func() {
		close(p.done)
		_ = p.conn.Close()
	})
}

// writeMsgFrame writes a 4-byte big-endian length prefix followed by b.
func writeMsgFrame(w io.Writer, b []byte) error {
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(b)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(b)
	return err
}

// readMsgFrame reads a 4-byte length-prefixed frame, rejecting oversized ones.
func readMsgFrame(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint32(hdr[:]))
	if n > maxGossipMsgBytes {
		return nil, fmt.Errorf("gossip: frame too large: %d > %d", n, maxGossipMsgBytes)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func newGossipTransport(store *Store, bindAddr string, peers []string, secret string) *gossipTransport {
	parsed, members := parsePeers(store.nodeID, peers)
	g := &gossipTransport{
		store:      store,
		peers:      parsed,
		memberHash: memberHash(members),
		members:    members,
		secret:     secret,
		conns:      make(map[string]*peerConn),
		inbound:    make(map[net.Conn]struct{}),
		done:       make(chan struct{}),
		logger:     slog.Default(),
	}
	if secret == "" {
		g.logger.Warn("gossip: running WITHOUT authentication — any host that can reach " +
			"BindAddr can read and inject data. Set Options.GossipSecret on every node.")
	}
	// Bind synchronously so g.listener is published before any goroutine (or a
	// later stop call) can observe it — the old async assignment raced with stop.
	ln, err := net.Listen("tcp", bindAddr)
	if err != nil {
		g.logger.Error("gossip: listen failed", "addr", bindAddr, "error", err)
	} else {
		g.listener = ln
		g.logger.Info("gossip: listening", "addr", bindAddr)
		go g.acceptLoop(ln)
	}
	go g.connectToPeers()
	return g
}

// handshake authenticates a freshly established connection with a mutual
// HMAC-SHA256 challenge-response over the pre-shared secret; the secret itself
// never goes on the wire. dialer distinguishes the two sides so a MAC cannot be
// reflected back at its sender. It is a no-op when no secret is configured.
// Returns an error (and the caller closes the conn) on mismatch.
func (g *gossipTransport) handshake(conn net.Conn, dialer bool) error {
	if g.secret == "" {
		return nil
	}
	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))
	defer conn.SetDeadline(time.Time{})

	myRole, peerRole := byte('A'), byte('D')
	if dialer {
		myRole, peerRole = peerRole, myRole
	}
	myNonce := make([]byte, 32)
	if _, err := io.ReadFull(randReader, myNonce); err != nil {
		return fmt.Errorf("gossip: handshake nonce: %w", err)
	}
	if err := writeFrame(conn, myNonce); err != nil {
		return fmt.Errorf("gossip: handshake write: %w", err)
	}
	peerNonce, err := readFrame(conn, 32)
	if err != nil {
		return fmt.Errorf("gossip: handshake read: %w", err)
	}
	if len(peerNonce) != 32 {
		return fmt.Errorf("gossip: handshake rejected: bad nonce length %d", len(peerNonce))
	}
	if err := writeFrame(conn, g.handshakeMAC(myRole, peerNonce)); err != nil {
		return fmt.Errorf("gossip: handshake write: %w", err)
	}
	peerMAC, err := readFrame(conn, sha256.Size)
	if err != nil {
		return fmt.Errorf("gossip: handshake read: %w", err)
	}
	if !hmac.Equal(peerMAC, g.handshakeMAC(peerRole, myNonce)) {
		return fmt.Errorf("gossip: handshake rejected: peer secret mismatch")
	}
	return nil
}

// handshakeMAC returns HMAC-SHA256(secret, role||nonce).
func (g *gossipTransport) handshakeMAC(role byte, nonce []byte) []byte {
	m := hmac.New(sha256.New, []byte(g.secret))
	m.Write([]byte{role})
	m.Write(nonce)
	return m.Sum(nil)
}

// writeFrame writes a 2-byte big-endian length prefix followed by b.
func writeFrame(w io.Writer, b []byte) error {
	var hdr [2]byte
	binary.BigEndian.PutUint16(hdr[:], uint16(len(b)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(b)
	return err
}

// readFrame reads a length-prefixed frame, rejecting anything larger than max.
func readFrame(r io.Reader, max int) ([]byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint16(hdr[:]))
	if n > max {
		return nil, fmt.Errorf("frame too large: %d > %d", n, max)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// acceptLoop accepts incoming peer connections until the listener is closed.
func (g *gossipTransport) acceptLoop(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-g.done:
				return
			default:
				g.logger.Warn("gossip: accept error", "error", err)
				continue
			}
		}
		go g.handleInbound(conn)
	}
}

// handleInbound authenticates an accepted peer connection, then reads from it.
// The connection is tracked so stop can close it (unblocking this readLoop);
// otherwise inbound readLoops leaked across shutdown.
func (g *gossipTransport) handleInbound(conn net.Conn) {
	if !g.allowedSource(conn.RemoteAddr()) {
		g.logger.Warn("gossip: rejecting a connection from an address that is not a listed peer "+
			"(if peers reach this node through NAT or a proxy, list the address this node sees)",
			"remote", conn.RemoteAddr())
		_ = conn.Close()
		return
	}
	if err := g.handshake(conn, false); err != nil {
		g.logger.Warn("gossip: rejecting inbound peer", "remote", conn.RemoteAddr(), "error", err)
		_ = conn.Close()
		return
	}
	if _, err := g.hello(conn, ""); err != nil {
		g.logger.Error("gossip: rejecting inbound peer", "remote", conn.RemoteAddr(), "error", err)
		_ = conn.Close()
		return
	}
	if !g.trackInbound(conn) { // transport already stopped
		_ = conn.Close()
		return
	}
	defer g.untrackInbound(conn)
	g.readLoop(conn)
}

// trackInbound registers an accepted connection for shutdown cleanup.
// Returns false if the transport is already stopped.
func (g *gossipTransport) trackInbound(conn net.Conn) bool {
	g.inMu.Lock()
	defer g.inMu.Unlock()
	select {
	case <-g.done:
		return false
	default:
	}
	g.inbound[conn] = struct{}{}
	return true
}

func (g *gossipTransport) untrackInbound(conn net.Conn) {
	g.inMu.Lock()
	delete(g.inbound, conn)
	g.inMu.Unlock()
}

// connectToPeers establishes and maintains outbound connections to known peers.
func (g *gossipTransport) connectToPeers() {
	for _, p := range g.peers {
		go g.maintainConn(p)
	}
}

func (g *gossipTransport) maintainConn(p peer) {
	addr := p.addr
	// Dial retries back off from 100ms to 5s: when a cluster boots together,
	// peers start listening within milliseconds of each other, and a flat 5s
	// wait after the first refused dial delayed every link by 5s.
	backoff := 100 * time.Millisecond
	for {
		select {
		case <-g.done:
			return
		default:
		}

		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			if !g.sleepUnlessDone(backoff) {
				return
			}
			backoff = min(2*backoff, 5*time.Second)
			continue
		}
		backoff = 100 * time.Millisecond

		if err := g.handshake(conn, true); err != nil {
			g.logger.Warn("gossip: peer auth failed", "addr", addr, "error", err)
			_ = conn.Close()
			if !g.sleepUnlessDone(5 * time.Second) {
				return
			}
			continue
		}

		peerID, err := g.hello(conn, p.id)
		if err != nil {
			// Misconfiguration, not a blip: log loudly, retry slowly.
			g.logger.Error("gossip: refusing peer", "addr", addr, "error", err)
			_ = conn.Close()
			if !g.sleepUnlessDone(30 * time.Second) {
				return
			}
			continue
		}

		pc := newPeerConn(conn, g.logger, g.store.catchUpState())
		pc.nodeID = peerID
		g.mu.Lock()
		g.conns[addr] = pc
		g.mu.Unlock()

		g.logger.Info("gossip: connected to peer", "addr", addr, "node", peerID)
		g.readLoop(conn) // blocks until connection closes
		pc.close()       // stop the writer goroutine for the dead connection

		g.mu.Lock()
		if g.conns[addr] == pc {
			delete(g.conns, addr)
		}
		g.mu.Unlock()

		select {
		case <-g.done:
			return
		default:
		}
		g.logger.Warn("gossip: peer disconnected, reconnecting", "addr", addr)
		if !g.sleepUnlessDone(2 * time.Second) {
			return
		}
	}
}

// sleepUnlessDone waits d, returning early (false) if the transport is
// stopping — so shutdown never stalls behind a reconnect backoff.
func (g *gossipTransport) sleepUnlessDone(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-g.done:
		return false
	case <-t.C:
		return true
	}
}

// readLoop reads length-framed gossip messages from a connection and applies
// them. Each frame is size-bounded and decoded independently.
func (g *gossipTransport) readLoop(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	for {
		frame, err := readMsgFrame(r)
		if err != nil {
			return
		}
		var msg gossipMsg
		if err := gob.NewDecoder(bytes.NewReader(frame)).Decode(&msg); err != nil {
			g.logger.Warn("gossip: bad message frame", "error", err)
			return
		}
		g.applyMsg(msg)
	}
}

func (g *gossipTransport) applyMsg(msg gossipMsg) {
	switch msg.Type {
	case "raft", "raft-fwd", "raft-chunk":
		if c := g.store.coord; c != nil {
			c.recv(msg)
		}
	case "set":
		g.store.applyRemoteSet(msg.Key, msg.Value, msg.ExpiresAt, msg.Clock)
	case "delete":
		g.store.applyRemoteDelete(msg.Key, msg.Clock, msg.ExpiresAt)
	case "publish":
		g.store.applyRemotePublish(msg.Topic, msg.Value)
	case "counter":
		g.store.applyRemoteCounter(msg.Key, msg.Clock, msg.ExpiresAt, msg.Counter)
	case "batch":
		for _, it := range msg.Items {
			if it.Type != "batch" { // no nesting: bounds work per frame
				g.applyMsg(it)
			}
		}
	}
}

// broadcast queues a gossip message for every connected peer. Enqueueing is
// non-blocking (the per-peer writer goroutine drains the queue in order), so a
// stuck peer costs at most one bounded queue — not a goroutine per message.
func (g *gossipTransport) broadcast(msg gossipMsg) {
	g.mu.RLock()
	conns := make([]*peerConn, 0, len(g.conns))
	for _, c := range g.conns {
		conns = append(conns, c)
	}
	g.mu.RUnlock()

	for _, pc := range conns {
		pc.enqueue(msg)
	}
}

func (g *gossipTransport) broadcastSet(key string, e *entry) {
	g.broadcast(gossipMsg{
		Type:      "set",
		Key:       key,
		Value:     e.Value,
		ExpiresAt: e.ExpiresAt,
		Clock:     e.Clock,
	})
}

// sendTo queues a consensus message on the outbound link to node id. It is
// dropped if there's no link: Raft retries.
func (g *gossipTransport) sendTo(id string, msg gossipMsg) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, pc := range g.conns {
		if pc.nodeID == id {
			pc.enqueueRaft(msg)
			return
		}
	}
}

// raftBacklog is how many consensus messages are still queued for node id.
func (g *gossipTransport) raftBacklog(id string) int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, pc := range g.conns {
		if pc.nodeID == id {
			return len(pc.rout)
		}
	}
	return 0
}

func (g *gossipTransport) broadcastCounter(key string, e *entry) {
	g.broadcast(gossipMsg{Type: "counter", Key: key, ExpiresAt: e.ExpiresAt, Clock: e.Clock, Counter: e.Counter})
}

func (g *gossipTransport) broadcastDelete(key string, clock ClockValue) {
	g.broadcast(gossipMsg{Type: "delete", Key: key, Clock: clock})
}

func (g *gossipTransport) broadcastPublish(topic string, payload any) {
	g.broadcast(gossipMsg{Type: "publish", Topic: topic, Value: payload})
}

func (g *gossipTransport) stop() {
	close(g.done)
	if g.listener != nil {
		_ = g.listener.Close()
	}
	// Drop outbound peers: stops their writer goroutines and unblocks their
	// readLoops so maintainConn can observe done and exit.
	g.mu.Lock()
	for _, c := range g.conns {
		c.close()
	}
	g.mu.Unlock()
	// Close tracked inbound connections so their readLoops exit too.
	g.inMu.Lock()
	for c := range g.inbound {
		_ = c.Close()
	}
	g.inMu.Unlock()
}

// ensure gossipMsg types are gob-registered
func init() {
	gob.Register(gossipMsg{})
	gob.Register(ClockValue{})
}
