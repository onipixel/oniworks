package memory

// Chaos test on real processes (step 5 of the coordination plan): three node
// processes on loopback run locks, CAS and the queue against each other while
// the harness kills them (no clean shutdown, so the WAL recovers from whatever
// was on disk) and partitions them through a TCP proxy on every link. Each
// process appends what it did and observed to a history file; the harness
// checks the merged histories afterwards.
//
//	ONIWORKS_CHAOS=1 go test ./framework/memory/ -run TestChaosCluster -v
//	ONIWORKS_CHAOS_SEED=<n>    replay a fault schedule (timing still varies)
//	ONIWORKS_CHAOS_ROUNDS=<n>  faults to inject (default 8)
//
// Every node also runs on its own skewed clock (a fixed offset of up to 3 s
// either way, new at each restart) through coordNow; the histories use the
// real host clock, which is what lets the checks order events.
//
// shortcut: clocks are offset, never fast or slow (a lease is only as good
// as the clock rate of whoever times it; fencing tokens are the defense),
// and there is no packet loss below TCP; test drift if leases must survive it.

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"math/rand"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const chaosLockTTL = 2 * time.Second

// ─────────────────────────── node process ────────────────────────────

// TestChaosNode is a child process of TestChaosCluster: one node running the
// workload until it is killed.
func TestChaosNode(t *testing.T) {
	spec := os.Getenv("ONIWORKS_CHAOS_NODE")
	if spec == "" {
		t.Skip("child process of TestChaosCluster")
	}
	f := strings.Split(spec, "|") // id|bind|peers|datadir|history|mode|skew
	hist, err := os.OpenFile(f[4], os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	rec := func(format string, a ...any) { // one write per record: a kill can't tear it
		mu.Lock()
		fmt.Fprintf(hist, format+"\n", a...)
		mu.Unlock()
	}
	skew, err := time.ParseDuration(f[6])
	if err != nil {
		t.Fatal(err)
	}
	coordNow = func() time.Time { return time.Now().Add(skew) } // this node's wall clock is off
	s := New(Options{NodeID: f[0], BindAddr: f[1], Peers: strings.Split(f[2], ","),
		GossipSecret: "chaos", DataDir: f[3], coordSnap: 200})
	now := func() int64 { return time.Now().UnixNano() }
	loop := func(every time.Duration, fn func(ctx context.Context)) {
		go func() {
			for {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				fn(ctx)
				cancel()
				time.Sleep(every)
			}
		}()
	}
	read := func(ctx context.Context) (n int, ver uint64, err error) {
		v, ver, _, err := s.CGet(ctx, "chaos:n")
		n, _ = v.(int)
		return n, ver, err
	}

	loop(5*time.Millisecond, func(ctx context.Context) { // queue worker
		j, err := s.QueuePop(ctx, "chaos", 2*time.Second)
		if err != nil || j == nil {
			return
		}
		rec("J %s", j.ID)
		_ = s.QueueAck(ctx, "chaos", j)
	})
	if f[5] == "drain" { // faults are over: finish the queue, report the counter
		loop(100*time.Millisecond, func(ctx context.Context) {
			if n, _, err := read(ctx); err == nil {
				rec("F %d %d", n, now())
			}
		})
		select {}
	}

	loop(10*time.Millisecond, func(ctx context.Context) { // lock
		t0 := now()
		l, err := s.Lock(ctx, "chaos:lock", chaosLockTTL)
		if err != nil {
			return
		}
		rec("L %d %d %d", l.Token(), t0, now())
		time.Sleep(15 * time.Millisecond)
		rec("U %d %d", l.Token(), now())
		_ = l.Unlock(ctx)
	})
	loop(10*time.Millisecond, func(ctx context.Context) { // counter: read, then CAS +1
		t0 := now()
		n, ver, err := read(ctx)
		if err != nil {
			return
		}
		rec("R %d %d %d", n, t0, now())
		rec("c+") // before the call: a kill mid-call leaves the outcome unknown
		t0 = now()
		switch ok, _, err := s.CompareAndSwapCtx(ctx, "chaos:n", ver, n+1, 0); {
		case err != nil:
		case ok:
			rec("c1 %d %d %d", n+1, t0, now())
		default:
			rec("c0")
		}
	})
	seq, run := 0, now()
	loop(10*time.Millisecond, func(ctx context.Context) { // queue producer
		seq++
		id := fmt.Sprintf("%s-%d-%d", f[0], run, seq)
		if s.QueuePush(ctx, "chaos", id, nil, coordNow()) == nil { // an app on a skewed machine
			rec("P %s", id)
		}
	})
	select {}
}

// ─────────────────────────── history and checks ──────────────────────

type chaosGrant struct {
	tok        uint64
	t0, t1, t2 int64 // Lock called, Lock returned, about to Unlock (0: never)
}

type chaosObs struct{ val, t0, t1 int64 } // the counter was val at some point in [t0, t1]

type chaosHist struct {
	grants            []chaosGrant
	obs               []chaosObs
	tries, oks, fails int
	pushed            map[string]bool
	ran               map[string]int
	final, finalAt    []int64 // per node: its last drain-mode read (-1: none) and when
}

// parseChaosHistory reads one history per node. An unfinished last line (a
// write in progress) is ignored.
func parseChaosHistory(files [][]byte) (*chaosHist, error) {
	h := &chaosHist{pushed: map[string]bool{}, ran: map[string]int{}}
	grant := map[uint64]int{}
	for node, data := range files {
		h.final, h.finalAt = append(h.final, -1), append(h.finalAt, 0)
		data = data[:bytes.LastIndexByte(data, '\n')+1]
		for _, line := range strings.Split(string(data), "\n") {
			f := strings.Fields(line)
			if len(f) == 0 {
				continue
			}
			var n [3]int64
			if f[0] != "P" && f[0] != "J" {
				for i, s := range f[1:] {
					v, err := strconv.ParseInt(s, 10, 64)
					if err != nil || i >= len(n) {
						return nil, fmt.Errorf("node %d: bad history line %q", node, line)
					}
					n[i] = v
				}
			}
			switch f[0] {
			case "L":
				grant[uint64(n[0])] = len(h.grants)
				h.grants = append(h.grants, chaosGrant{tok: uint64(n[0]), t0: n[1], t1: n[2]})
			case "U":
				if i, ok := grant[uint64(n[0])]; ok {
					h.grants[i].t2 = n[1]
				}
			case "R":
				h.obs = append(h.obs, chaosObs{n[0], n[1], n[2]})
			case "c+":
				h.tries++
			case "c1":
				h.oks++
				h.obs = append(h.obs, chaosObs{n[0], n[1], n[2]})
			case "c0":
				h.fails++
			case "P":
				h.pushed[f[1]] = true
			case "J":
				h.ran[f[1]]++
			case "F":
				h.final[node], h.finalAt[node] = n[0], n[1]
			default:
				return nil, fmt.Errorf("node %d: bad history line %q", node, line)
			}
		}
	}
	return h, nil
}

// unran lists pushed jobs no worker has run yet.
func (h *chaosHist) unran() []string {
	var out []string
	for id := range h.pushed {
		if h.ran[id] == 0 {
			out = append(out, id)
		}
	}
	return out
}

// violations checks the histories. Timestamps come from one host clock, so
// "a finished before b started" is a real-time order.
func (h *chaosHist) violations() []string {
	var out []string
	bad := func(format string, a ...any) {
		if len(out) < 20 {
			out = append(out, fmt.Sprintf(format, a...))
		}
	}

	// Locks: fencing tokens are unique and follow real time, and two holders
	// never overlap. A holder counts only while its lease can't have expired.
	seen := map[uint64]bool{}
	var held []chaosGrant
	for _, a := range h.grants {
		if seen[a.tok] {
			bad("fencing token %d granted twice", a.tok)
		}
		seen[a.tok] = true
		for _, b := range h.grants {
			if a.t1 < b.t0 && a.tok >= b.tok {
				bad("fencing token went backwards: %d granted before %d was requested", a.tok, b.tok)
			}
		}
		if a.t2 != 0 && a.t2-a.t0 < int64(chaosLockTTL-100*time.Millisecond) {
			held = append(held, a)
		}
	}
	slices.SortFunc(held, func(a, b chaosGrant) int { return cmp.Compare(a.t1, b.t1) })
	var last chaosGrant
	for _, g := range held {
		if last.t2 > g.t1 {
			bad("lock held twice at once: tokens %d and %d", last.tok, g.tok)
		}
		if g.t2 > last.t2 {
			last = g
		}
	}

	// Counter: it only grows, so an operation that starts after another
	// finished must not see less (a stale read or a lost write).
	byStart, byEnd := slices.Clone(h.obs), slices.Clone(h.obs)
	slices.SortFunc(byStart, func(a, b chaosObs) int { return cmp.Compare(a.t0, b.t0) })
	slices.SortFunc(byEnd, func(a, b chaosObs) int { return cmp.Compare(a.t1, b.t1) })
	var top int64
	k := 0
	for _, o := range byStart {
		for ; k < len(byEnd) && byEnd[k].t1 < o.t0; k++ {
			top = max(top, byEnd[k].val)
		}
		if o.val < top {
			bad("stale counter: saw %d after %d had been observed", o.val, top)
		}
	}
	for _, o := range h.obs {
		top = max(top, o.val)
	}

	// Every increment is one successful CAS, so the final value counts them:
	// at least the acknowledged ones, at most those plus the unknown outcomes.
	final := h.final[0]
	for node, f := range h.final {
		if f < 0 {
			bad("node %d never answered a read after the faults", node)
		} else if f != final {
			bad("nodes disagree on the final counter: node 0 has %d, node %d has %d", final, node, f)
		}
	}
	unknown := int64(h.tries - h.oks - h.fails)
	if final < int64(h.oks) || final < top {
		bad("lost update: final counter %d, but %d increments were acknowledged and %d was observed", final, h.oks, top)
	}
	if final > int64(h.oks)+unknown {
		bad("phantom update: final counter %d, but only %d acknowledged + %d unknown increments", final, h.oks, unknown)
	}

	// Queue: at-least-once.
	for _, id := range h.unran() {
		bad("job %s was pushed but never ran", id)
	}
	return out
}

// TestChaosCheckerCatchesViolations plants one violation per history: a
// checker that can't fail proves nothing.
func TestChaosCheckerCatchesViolations(t *testing.T) {
	const ms = int64(time.Millisecond)
	l := func(tok, t0, t1, t2 int64) string {
		return fmt.Sprintf("L %d %d %d\nU %d %d\n", tok, t0*ms, t1*ms, tok, t2*ms)
	}
	for name, tc := range map[string]struct{ hist, want string }{
		"clean": {l(1, 0, 10, 20) + l(2, 30, 40, 50) +
			"R 0 1 2\nc+\nc1 1 3 4\nc+\nc0\nc+\nR 1 5 6\nP a\nJ a\nJ a\nF 1 9\n", ""},
		"clean, unknown applied": {"c+\nc1 1 1 2\nc+\nF 2 9\n", ""},
		"duplicate token":        {l(1, 0, 10, 20) + l(1, 30, 40, 50) + "F 0 9\n", "granted twice"},
		"token order":            {l(2, 0, 10, 20) + l(1, 30, 40, 50) + "F 0 9\n", "went backwards"},
		"two holders":            {l(1, 0, 10, 40) + l(2, 5, 30, 50) + "F 0 9\n", "held twice"},
		"stale read":             {"c+\nc1 1 1 2\nR 0 3 4\nF 1 9\n", "stale counter"},
		"lost update":            {"c+\nc1 1 1 2\nF 0 9\n", "lost update"},
		"phantom update":         {"c+\nc1 1 1 2\nF 2 9\n", "phantom update"},
		"lost job":               {"P a\nP b\nJ a\nF 0 9\n", "never ran"},
		"no final read":          {"R 0 1 2\n", "never answered"},
	} {
		h, err := parseChaosHistory([][]byte{[]byte(tc.hist)})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got := strings.Join(h.violations(), "; ")
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: violations %q, want %q", name, got, tc.want)
		}
	}
	// An expired lease is not a second holder: the first held past its TTL.
	late := int64(chaosLockTTL/time.Millisecond) + 10
	h, _ := parseChaosHistory([][]byte{[]byte(l(1, 0, 10, late) + l(2, late-20, late-5, late+5) + "F 0 9\n")})
	if v := h.violations(); len(v) != 0 {
		t.Errorf("expired lease reported as a violation: %q", v)
	}
	if _, err := parseChaosHistory([][]byte{[]byte("L x\n")}); err == nil {
		t.Error("malformed history accepted")
	}
}

// ─────────────────────────── harness ─────────────────────────────────

// chaosLink carries one direction of the mesh (one node's dials to another)
// and can fail three ways: cut (connections reset and refused), drop (bytes
// vanish and neither side is told, like a silent network partition) or delay
// (every chunk waits: a slow, laggy link).
type chaosLink struct {
	ln        net.Listener
	to        string
	mu        sync.Mutex
	cut, drop bool
	delay     time.Duration
	conns     map[net.Conn]struct{}
}

func newChaosLink(t *testing.T, to string) *chaosLink {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &chaosLink{ln: ln, to: to, conns: map[net.Conn]struct{}{}}
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			go l.serve(in)
		}
	}()
	return l
}

func (l *chaosLink) serve(in net.Conn) {
	out, err := net.DialTimeout("tcp", l.to, time.Second)
	if err != nil {
		in.Close()
		return
	}
	l.mu.Lock()
	if l.cut {
		l.mu.Unlock()
		in.Close()
		out.Close()
		return
	}
	l.conns[in], l.conns[out] = struct{}{}, struct{}{}
	l.mu.Unlock()
	pipe := func(dst, src net.Conn) {
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			if err != nil {
				break
			}
			l.mu.Lock()
			drop, delay := l.drop, l.delay
			l.mu.Unlock()
			if drop {
				continue
			}
			time.Sleep(delay)
			if _, err := dst.Write(buf[:n]); err != nil {
				break
			}
		}
		dst.Close()
		src.Close()
	}
	go pipe(out, in)
	pipe(in, out)
	l.mu.Lock()
	delete(l.conns, in)
	delete(l.conns, out)
	l.mu.Unlock()
}

// set changes the fault. A slow link keeps its connections; otherwise they
// are closed unless bytes start vanishing: after a drop the streams have
// holes, so healing must reset them too.
func (l *chaosLink) set(cut, drop bool, delay time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	slow := delay > 0 || l.delay > 0
	l.cut, l.drop, l.delay = cut, drop, delay
	if !drop && !slow {
		for c := range l.conns {
			c.Close()
		}
	}
}

type chaosCluster struct {
	t     *testing.T
	dir   string
	ids   []string
	addrs []string
	links [][]*chaosLink // links[i][j]: node i's dials to node j
	procs []*exec.Cmd
	mode  string
	rng   *rand.Rand
}

func (c *chaosCluster) file(i int, ext string) string {
	return filepath.Join(c.dir, c.ids[i]+ext)
}

func (c *chaosCluster) start(i int) {
	var peers []string
	for j, id := range c.ids {
		addr := c.addrs[j]
		if j != i {
			addr = c.links[i][j].ln.Addr().String()
		}
		peers = append(peers, id+"@"+addr)
	}
	logf, err := os.OpenFile(c.file(i, ".log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		c.t.Fatal(err)
	}
	defer logf.Close()
	skew := time.Duration(c.rng.Intn(6001)-3000) * time.Millisecond
	c.t.Logf("  %s starts with its clock off by %v", c.ids[i], skew)
	cmd := exec.Command(os.Args[0], "-test.run=^TestChaosNode$", "-test.timeout=0")
	cmd.Env = append(os.Environ(), "ONIWORKS_CHAOS_NODE="+strings.Join([]string{
		c.ids[i], c.addrs[i], strings.Join(peers, ","), c.file(i, ".data"), c.file(i, ".hist"), c.mode, skew.String()}, "|"))
	cmd.Stdout, cmd.Stderr = logf, logf
	if err := cmd.Start(); err != nil {
		c.t.Fatal(err)
	}
	c.procs[i] = cmd
}

func (c *chaosCluster) kill(i int) {
	if p := c.procs[i]; p != nil {
		_ = p.Process.Kill()
		_ = p.Wait()
		c.procs[i] = nil
	}
}

// partition applies a fault to every link of node i, in both directions.
func (c *chaosCluster) partition(i int, cut, drop bool, delay time.Duration) {
	for j := range c.ids {
		if j != i {
			c.links[i][j].set(cut, drop, delay)
			c.links[j][i].set(cut, drop, delay)
		}
	}
}

func (c *chaosCluster) history() *chaosHist {
	var files [][]byte
	for i := range c.ids {
		data, _ := os.ReadFile(c.file(i, ".hist")) // missing: the node wrote nothing yet
		files = append(files, data)
	}
	h, err := parseChaosHistory(files)
	if err != nil {
		c.t.Fatal(err)
	}
	return h
}

// await polls the histories until ok or the deadline.
func (c *chaosCluster) await(what string, d time.Duration, ok func(*chaosHist) bool) *chaosHist {
	deadline := time.Now().Add(d)
	for {
		h := c.history()
		if ok(h) {
			return h
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("timed out waiting for %s (increments=%d locks=%d pushed=%d unran=%d final=%v)",
				what, h.oks, len(h.grants), len(h.pushed), len(h.unran()), h.final)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func TestChaosCluster(t *testing.T) {
	if os.Getenv("ONIWORKS_CHAOS") == "" {
		t.Skip("set ONIWORKS_CHAOS=1: real processes, about a minute")
	}
	env := func(name string, def int64) int64 {
		if v, err := strconv.ParseInt(os.Getenv(name), 10, 64); err == nil {
			return v
		}
		return def
	}
	seed := env("ONIWORKS_CHAOS_SEED", time.Now().UnixNano())
	rounds := int(env("ONIWORKS_CHAOS_ROUNDS", 8))
	t.Logf("fault schedule seed %d (ONIWORKS_CHAOS_SEED replays it)", seed)
	rng := rand.New(rand.NewSource(seed))

	const n = 3
	c := &chaosCluster{t: t, dir: t.TempDir(), rng: rng, procs: make([]*exec.Cmd, n), links: make([][]*chaosLink, n)}
	for i := range n {
		c.ids, c.addrs = append(c.ids, fmt.Sprintf("n%d", i)), append(c.addrs, freeLoopbackAddr(t))
	}
	for i := range n {
		c.links[i] = make([]*chaosLink, n)
		for j := range n {
			if j != i {
				c.links[i][j] = newChaosLink(t, c.addrs[j])
			}
		}
	}
	t.Cleanup(func() { // before TempDir's removal: the processes hold files in it
		for i := range n {
			c.kill(i)
			if t.Failed() {
				log, _ := os.ReadFile(c.file(i, ".log"))
				lines := strings.Split(strings.TrimSpace(string(log)), "\n")
				t.Logf("%s log tail:\n%s", c.ids[i], strings.Join(lines[max(0, len(lines)-25):], "\n"))
			}
		}
		for _, row := range c.links {
			for _, l := range row {
				if l != nil {
					l.ln.Close()
					l.set(true, false, 0)
				}
			}
		}
	})

	for i := range n {
		c.start(i)
	}
	working := func(h *chaosHist) bool { return h.oks > 0 && len(h.grants) > 0 && len(h.pushed) > 0 }
	c.await("the cluster to start working", 30*time.Second, working)

	for r := range rounds {
		v := rng.Intn(n)
		fault := time.Duration(1000+rng.Intn(2500)) * time.Millisecond
		switch k := rng.Intn(12); {
		case k < 3:
			t.Logf("round %d: kill %s for %v", r, c.ids[v], fault)
			c.kill(v)
			time.Sleep(fault)
			c.start(v)
		case k < 5:
			t.Logf("round %d: cut %s off for %v", r, c.ids[v], fault)
			c.partition(v, true, false, 0)
			time.Sleep(fault)
			c.partition(v, false, false, 0)
		case k < 7:
			t.Logf("round %d: silently drop %s's traffic for %v", r, c.ids[v], fault)
			c.partition(v, false, true, 0)
			time.Sleep(fault)
			c.partition(v, false, false, 0)
		case k < 8:
			w := (v + 1 + rng.Intn(n-1)) % n
			t.Logf("round %d: drop %s -> %s only for %v", r, c.ids[v], c.ids[w], fault)
			c.links[v][w].set(false, true, 0)
			time.Sleep(fault)
			c.links[v][w].set(false, false, 0)
		case k < 9:
			t.Logf("round %d: kill %s while it is cut off, for %v", r, c.ids[v], fault)
			c.partition(v, true, false, 0)
			time.Sleep(fault / 2)
			c.kill(v)
			time.Sleep(fault / 2)
			c.partition(v, false, false, 0)
			c.start(v)
		case k < 11:
			lag := time.Duration(50+rng.Intn(250)) * time.Millisecond
			t.Logf("round %d: slow %s's links by %v for %v", r, c.ids[v], lag, fault)
			c.partition(v, false, false, lag)
			time.Sleep(fault)
			c.partition(v, false, false, 0)
		default:
			t.Logf("round %d: kill every node", r)
			for i := range n {
				c.kill(i)
			}
			for i := range n {
				c.start(i)
			}
		}
		time.Sleep(time.Duration(1500+rng.Intn(1500)) * time.Millisecond)
	}

	// Stop the writers, then let the cluster finish the queue and settle.
	for i := range n {
		c.kill(i)
	}
	c.mode = "drain"
	drainFrom := time.Now().UnixNano()
	for i := range n {
		c.start(i)
	}
	h := c.await("the queue to drain and every node to answer", 90*time.Second, func(h *chaosHist) bool {
		for _, at := range h.finalAt {
			if at < drainFrom {
				return false
			}
		}
		return len(h.unran()) == 0
	})
	time.Sleep(300 * time.Millisecond) // one more read from every node
	h = c.history()

	dup := 0
	for _, times := range h.ran {
		if times > 1 {
			dup++
		}
	}
	t.Logf("locks=%d increments=%d (unknown %d) final=%v jobs=%d (ran twice: %d)",
		len(h.grants), h.oks, h.tries-h.oks-h.fails, h.final, len(h.pushed), dup)
	if !working(h) {
		t.Fatal("the workload did nothing")
	}
	for _, v := range h.violations() {
		t.Error(v)
	}
	// A node that crashed on its own (or raced, under -race) was restarted or
	// killed like any other: the histories can't show it, its log does.
	for i := range n {
		log, _ := os.ReadFile(c.file(i, ".log"))
		for _, sign := range []string{"panic:", "fatal error:", "DATA RACE"} {
			if at := bytes.Index(log, []byte(sign)); at >= 0 {
				t.Errorf("%s crashed or raced:\n%s", c.ids[i], log[at:min(at+3000, len(log))])
			}
		}
	}
}
