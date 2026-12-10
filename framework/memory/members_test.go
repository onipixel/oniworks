package memory

import (
	"log/slog"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParsePeers(t *testing.T) {
	// One shared list on every node: the self entry is skipped.
	peers, members := parsePeers("n2", []string{"n1@10.0.0.1:7946", "n2@10.0.0.2:7946", "n3@10.0.0.3:7946"})
	if len(peers) != 2 || peers[0] != (peer{"n1", "10.0.0.1:7946"}) || peers[1] != (peer{"n3", "10.0.0.3:7946"}) {
		t.Fatalf("peers = %v", peers)
	}
	if !slices.Equal(members, []string{"n1", "n2", "n3"}) {
		t.Fatalf("members = %v", members)
	}
	// Any plain address means gossip-only: no member list.
	if _, m := parsePeers("n1", []string{"n2@10.0.0.2:7946", "10.0.0.3:7946"}); m != nil {
		t.Fatalf("mixed list produced members %v", m)
	}
	if _, m := parsePeers("n1", nil); m != nil {
		t.Fatalf("no peers produced members %v", m)
	}
}

// helloPair runs hello on both ends of a loopback link and returns each side's
// error. a dials b; expectID is what a's config says b's ID is.
func helloPair(t *testing.T, aID, bID string, aMembers, bMembers []string, expectID string) (aErr, bErr error) {
	t.Helper()
	mk := func(id string, members []string) *gossipTransport {
		return &gossipTransport{store: &Store{nodeID: id}, memberHash: memberHash(members), members: members, logger: slog.Default()}
	}
	a, b := mk(aID, aMembers), mk(bID, bMembers)
	client, serverCh := dialPair(t)
	errB := make(chan error, 1)
	go func() {
		conn := <-serverCh
		_, err := b.hello(conn, "")
		errB <- err
		conn.Close() // unblock a if b bailed before reading
	}()
	_, aErr = a.hello(client, expectID)
	client.Close()
	return aErr, <-errB
}

func TestHelloAcceptsMatchingPeer(t *testing.T) {
	m := []string{"a", "b"}
	if aErr, bErr := helloPair(t, "a", "b", m, m, "b"); aErr != nil || bErr != nil {
		t.Fatalf("matching peers refused: %v / %v", aErr, bErr)
	}
	// Gossip-only clusters (no member list) still say hello.
	if aErr, bErr := helloPair(t, "a", "b", nil, nil, ""); aErr != nil || bErr != nil {
		t.Fatalf("gossip-only peers refused: %v / %v", aErr, bErr)
	}
}

func TestHelloRefusesMisconfiguredPeers(t *testing.T) {
	m := []string{"a", "b"}
	cases := []struct {
		name               string
		aID, bID, expectID string
		aMembers, bMembers []string
		want               string
	}{
		{"duplicate NodeID", "a", "a", "", nil, nil, "own ID"},
		{"address belongs to another node", "a", "c", "b", nil, nil, "configured for node"},
		{"different member lists", "a", "b", "b", m, []string{"a", "b", "c"}, "different member list"},
		{"one side coordinated, one not", "a", "b", "", m, nil, "different member list"},
	}
	for _, c := range cases {
		aErr, bErr := helloPair(t, c.aID, c.bID, c.aMembers, c.bMembers, c.expectID)
		if aErr == nil || !strings.Contains(aErr.Error(), c.want) {
			t.Errorf("%s: dialer got %v, want error containing %q", c.name, aErr, c.want)
		}
		if c.name != "address belongs to another node" && bErr == nil { // only the dialer knows the expected ID
			t.Errorf("%s: acceptor accepted", c.name)
		}
	}
}

// TestClusterWithIDsLinks: nodes configured with one shared id@addr list
// (self included) link up and replicate.
func TestClusterWithIDsLinks(t *testing.T) {
	addr1, addr2 := freeLoopbackAddr(t), freeLoopbackAddr(t)
	list := []string{"id-1@" + addr1, "id-2@" + addr2}
	s1 := New(Options{NodeID: "id-1", BindAddr: addr1, Peers: list, GossipSecret: "s", DataDir: t.TempDir()})
	defer s1.Shutdown()
	s2 := New(Options{NodeID: "id-2", BindAddr: addr2, Peers: list, GossipSecret: "s", DataDir: t.TempDir()})
	defer s2.Shutdown()
	waitGossipLinked(t, s1, s2)
	waitGossipLinked(t, s2, s1)
}

// TestWrongIDNeverLinks: a node that answers at an address configured for a
// different ID must never receive data.
func TestWrongIDNeverLinks(t *testing.T) {
	addr1, addr2 := freeLoopbackAddr(t), freeLoopbackAddr(t)
	s1 := New(Options{NodeID: "id-1", BindAddr: addr1, Peers: []string{"id-2@" + addr2}, GossipSecret: "s", DataDir: t.TempDir()})
	defer s1.Shutdown()
	s2 := New(Options{NodeID: "imposter", BindAddr: addr2, GossipSecret: "s"})
	defer s2.Shutdown()

	got := make(chan struct{}, 1)
	cancel := s2.Subscribe("probe", func(string, any) {
		select {
		case got <- struct{}{}:
		default:
		}
	})
	defer cancel()
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		s1.Publish("probe", "x")
		select {
		case <-got:
			t.Fatal("data reached a node whose ID doesn't match the configured peer")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// TestHelloRefusesUnlistedNode: knowing the member list is not enough to
// join. The node's own ID has to be on it, whichever side opens the link.
func TestHelloRefusesUnlistedNode(t *testing.T) {
	m := []string{"a", "b"}
	if _, bErr := helloPair(t, "x", "b", m, m, ""); bErr == nil || !strings.Contains(bErr.Error(), "not in the member list") {
		t.Errorf("acceptor let an unlisted node dial in: %v", bErr)
	}
	if aErr, _ := helloPair(t, "a", "x", m, m, ""); aErr == nil || !strings.Contains(aErr.Error(), "not in the member list") {
		t.Errorf("dialer accepted an unlisted node's answer: %v", aErr)
	}
}

// TestInboundOnlyFromListedPeers: the cluster port serves only the addresses
// in Peers; a node with no peers has no list to enforce.
func TestInboundOnlyFromListedPeers(t *testing.T) {
	g := &gossipTransport{peers: []peer{{id: "b", addr: "10.1.2.3:7946"}, {addr: "127.0.0.1:7946"}}}
	for addr, want := range map[string]bool{"10.1.2.3:50000": true, "127.0.0.1:1": true, "10.9.9.9:7946": false, "[::1]:7946": false} {
		tcp, err := net.ResolveTCPAddr("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		if got := g.allowedSource(tcp); got != want {
			t.Errorf("allowedSource(%s) = %v, want %v", addr, got, want)
		}
	}
	if !(&gossipTransport{}).allowedSource(&net.TCPAddr{IP: net.IPv4(203, 0, 113, 9)}) {
		t.Error("a node with no peers refused a connection: it has no list to enforce")
	}
}

// TestClusterPortRefusesUnlistedAddress: a real node whose only listed peer
// lives elsewhere hangs up on a loopback connection before the handshake, so
// the stranger never even sees a challenge.
func TestClusterPortRefusesUnlistedAddress(t *testing.T) {
	addr := freeLoopbackAddr(t)
	s := New(Options{NodeID: "a", BindAddr: addr, Peers: []string{"b@192.0.2.10:7946"}, GossipSecret: "s", DataDir: t.TempDir()})
	defer s.Shutdown()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err := conn.Read(make([]byte, 1))
	if ne, ok := err.(net.Error); n > 0 || err == nil || (ok && ne.Timeout()) {
		t.Fatalf("read %d bytes, err %v: want the connection closed with nothing sent", n, err)
	}
}
