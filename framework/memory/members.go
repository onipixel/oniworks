package memory

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"
)

// peer is one configured peer: a dial address and, when given as
// "<nodeID>@<host:port>", the node ID expected at that address.
type peer struct {
	id   string // "" for a plain address
	addr string
}

// parsePeers splits Options.Peers into dial targets. An entry naming this
// node itself is skipped, so every node can share one member list. When every
// peer carries an ID, members is the sorted ID set (this node included), the
// basis of coordination; otherwise it is nil (gossip-only cluster).
func parsePeers(self string, entries []string) (peers []peer, members []string) {
	allIDs := len(entries) > 0
	for _, e := range entries {
		var p peer
		if id, addr, ok := strings.Cut(e, "@"); ok {
			p = peer{id: id, addr: addr}
		} else {
			p = peer{addr: e}
			allIDs = false
		}
		if p.id != "" && p.id == self {
			continue
		}
		peers = append(peers, p)
		if p.id != "" {
			members = append(members, p.id)
		}
	}
	if !allIDs {
		return peers, nil
	}
	members = append(members, self)
	slices.Sort(members)
	return peers, slices.Compact(members)
}

// memberHash fingerprints the member list; zero for a gossip-only cluster.
func memberHash(members []string) [32]byte {
	if len(members) == 0 {
		return [32]byte{}
	}
	return sha256.Sum256([]byte(strings.Join(members, "\n")))
}

// helloVersion is the hello frame format version.
const helloVersion = 1

// hello exchanges node identity right after the auth handshake, in both
// directions. It refuses the link when the peer has this node's own ID (two
// nodes sharing an ID corrupt vector clocks), when the address was configured
// for a different node (expectID), or when the two nodes disagree on the
// member list. A misconfigured node can therefore never take part in
// coordination. Returns the peer's node ID.
//
// Frame: version (1 byte), ID length (1 byte), ID, member hash (32 bytes).
func (g *gossipTransport) hello(conn net.Conn, expectID string) (string, error) {
	id := g.store.nodeID
	if len(id) == 0 || len(id) > 255 {
		return "", fmt.Errorf("gossip: hello: node ID must be 1-255 bytes")
	}
	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))
	defer conn.SetDeadline(time.Time{})

	out := make([]byte, 0, 2+len(id)+32)
	out = append(out, helloVersion, byte(len(id)))
	out = append(out, id...)
	out = append(out, g.memberHash[:]...)
	if err := writeFrame(conn, out); err != nil {
		return "", fmt.Errorf("gossip: hello write: %w", err)
	}
	in, err := readFrame(conn, 2+255+32)
	if err != nil {
		return "", fmt.Errorf("gossip: hello read: %w", err)
	}
	if len(in) < 2 || in[0] != helloVersion || len(in) != 2+int(in[1])+32 || in[1] == 0 {
		return "", fmt.Errorf("gossip: hello: malformed or unsupported frame")
	}
	peerID := string(in[2 : 2+in[1]])
	var peerHash [32]byte
	copy(peerHash[:], in[2+in[1]:])

	switch {
	case peerID == id:
		return "", fmt.Errorf("gossip: hello: peer uses this node's own ID %q; every node needs a unique NodeID", id)
	case expectID != "" && peerID != expectID:
		return "", fmt.Errorf("gossip: hello: address is configured for node %q but %q answered", expectID, peerID)
	case peerHash != g.memberHash:
		return "", fmt.Errorf("gossip: hello: node %q has a different member list; every node needs the same Peers IDs", peerID)
	case g.members != nil && !slices.Contains(g.members, peerID):
		return "", fmt.Errorf("gossip: hello: node %q is not in the member list", peerID)
	}
	return peerID, nil
}

// allowedSource reports whether an inbound connection comes from the address
// of a listed peer. The cluster port accepts nobody else: the handshake
// proves a peer knows the secret, this proves it is where a member should be,
// and it is the only barrier when no secret is set. A node with no peers has
// no list to enforce.
//
// Peer hosts are resolved once and cached. An unknown source triggers a fresh
// lookup (a peer's address may have changed), at most once every 5 seconds so
// strangers can't make this node hammer DNS.
func (g *gossipTransport) allowedSource(addr net.Addr) bool {
	if len(g.peers) == 0 {
		return true
	}
	tcp, ok := addr.(*net.TCPAddr)
	if !ok {
		return false
	}
	src := tcp.IP.String()
	g.srcMu.Lock()
	defer g.srcMu.Unlock()
	if g.peerIPs[src] {
		return true
	}
	if !g.peerIPsAt.IsZero() && time.Since(g.peerIPsAt) < 5*time.Second {
		return false
	}
	g.peerIPs, g.peerIPsAt = resolvePeerIPs(g.peers), time.Now()
	return g.peerIPs[src]
}

// resolvePeerIPs returns every IP the peers' hosts resolve to.
func resolvePeerIPs(peers []peer) map[string]bool {
	ips := map[string]bool{}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, p := range peers {
		host, _, err := net.SplitHostPort(p.addr)
		if err != nil {
			continue
		}
		if ip := net.ParseIP(host); ip != nil {
			ips[ip.String()] = true
			continue
		}
		found, _ := net.DefaultResolver.LookupIPAddr(ctx, host)
		for _, a := range found {
			ips[a.IP.String()] = true
		}
	}
	return ips
}
