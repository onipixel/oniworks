package realtime

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/onipixel/oniworks/framework/memory"
)

// broadcastTopicPrefix is the Oni Memory pub/sub prefix for cross-node
// broadcasts. It MUST be dotted: the pub/sub matcher splits topics on "." and a
// trailing "**" only matches when the prefix segments line up. A colon-delimited
// prefix ("oni:broadcast:") is a single dotless segment that "oni.broadcast.**"
// can never match, which silently kills cross-node broadcast.
const broadcastTopicPrefix = "oni.broadcast."

// broadcastTopicPattern subscribes to all cross-node broadcast topics.
const broadcastTopicPattern = "oni.broadcast.**"

// broadcastEnvelope wraps an event published to Oni Memory with the origin hub
// id. The publishing hub is itself subscribed to broadcastTopicPattern on the
// same store, so without an origin marker every local Broadcast loops back
// through pub/sub and is delivered to local subscribers a second time.
type broadcastEnvelope struct {
	Origin string          `json:"origin,omitempty"`
	Event  json.RawMessage `json:"event"`
}

// newHubID returns a random per-hub-instance identifier used as the broadcast
// envelope origin. Random (not counter-based) so two nodes started at the same
// instant can never collide.
func newHubID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return fmt.Sprintf("hub-%x", b)
}

// ConnectHandler is called after a WebSocket connection is established and authenticated.
type ConnectHandler func(c *Conn) error

// DisconnectHandler is called when a WebSocket connection closes.
type DisconnectHandler func(c *Conn)

// Options configures the Hub.
type Options struct {
	// Memory is the Oni Memory store used for cross-node broadcast and presence.
	Memory *memory.Store

	// CheckOrigin validates the WebSocket origin header. Return true to allow.
	// Defaults to allowing all origins (override in production).
	CheckOrigin func(r *http.Request) bool

	// AuthFunc authenticates a connection during the HTTP upgrade handshake.
	// Return the user ID (0 = anonymous) and an error to reject the connection.
	AuthFunc func(r *http.Request) (userID int64, err error)

	// EventBufferSize is the max number of events buffered per channel for resume.
	EventBufferSize int

	// EventBufferAge is how long events stay in the buffer (default: 2 minutes).
	EventBufferAge time.Duration

	// EventBufferIdleTTL is how long a channel's event ring may sit untouched
	// (no push, no resume read) before the janitor evicts it. Without eviction,
	// per-user channels grow the buffer map without bound. Default: 10 minutes.
	EventBufferIdleTTL time.Duration

	// PresenceChannels lists channel patterns that auto-track presence.
	PresenceChannels []string

	// Logger (defaults to slog.Default).
	Logger *slog.Logger
}

// Hub is the central OniWorks realtime hub.
// It manages all WebSocket connections, routes events to channel handlers,
// broadcasts via Oni Memory (cross-node safe), and tracks presence.
type Hub struct {
	opts     Options
	mem      *memory.Store
	router   *eventRouter
	buffer   *EventBuffer
	presence *PresenceManager

	// id uniquely identifies this hub instance. Cross-node broadcasts are
	// published wrapped in an envelope carrying this origin id so the hub can
	// ignore its own publishes when they loop back through the local store's
	// pub/sub (otherwise every local broadcast is delivered twice).
	id string

	// upgrader is per-Hub so its CheckOrigin can't be mutated on a shared global
	// (which raced between hubs and, by default, allowed all origins → CSWSH).
	upgrader websocket.Upgrader

	mu    sync.RWMutex
	conns map[string]*Conn // connID → *Conn

	// chanSubs is the broadcast index: channel → set of locally subscribed
	// connections. Maintained by Conn.Subscribe/Unsubscribe/detachConn so
	// pushToChannel touches only subscribers instead of scanning every
	// connection on the node. Guarded by its own chanMu; lock ordering is
	// conn.subsMu → chanMu (chanMu is never held while acquiring subsMu).
	chanMu   sync.RWMutex
	chanSubs map[string]map[*Conn]struct{}

	connectHandlers    []ConnectHandler
	disconnectHandlers []DisconnectHandler
	presencePatterns   []string

	// memorySub is the cancel function for our Oni Memory subscription.
	// Hub subscribes to "oni.broadcast.**" to receive cross-node events.
	memorySub func()

	ctx    context.Context
	cancel context.CancelFunc
	logger *slog.Logger
}

// New creates a Hub with the given options.
func New(opts Options) *Hub {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.EventBufferSize <= 0 {
		opts.EventBufferSize = 512
	}
	if opts.EventBufferAge <= 0 {
		opts.EventBufferAge = 2 * time.Minute
	}
	if opts.EventBufferIdleTTL <= 0 {
		opts.EventBufferIdleTTL = defaultBufferIdleTTL
	}

	// Per-Hub upgrader with an explicit origin policy. If no CheckOrigin is
	// configured we DENY cross-origin upgrades by default (same-origin only)
	// rather than the gorilla default of allowing everything — that default is a
	// cross-site WebSocket hijacking (CSWSH) footgun.
	checkOrigin := opts.CheckOrigin
	if checkOrigin == nil {
		checkOrigin = sameOriginCheck
	}

	ctx, cancel := context.WithCancel(context.Background())
	h := &Hub{
		opts:     opts,
		mem:      opts.Memory,
		id:       newHubID(),
		router:   newEventRouter(),
		buffer:   NewEventBuffer(opts.EventBufferSize, opts.EventBufferAge),
		conns:    make(map[string]*Conn),
		chanSubs: make(map[string]map[*Conn]struct{}),
		ctx:      ctx,
		cancel:   cancel,
		logger:   opts.Logger,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			CheckOrigin:     checkOrigin,
		},
	}
	h.buffer.idleTTL = opts.EventBufferIdleTTL

	// Evict idle per-channel event rings so per-user channels don't grow the
	// resume buffer without bound. Stopped by Shutdown via h.ctx.
	go h.buffer.janitor(h.ctx.Done(), janitorInterval(opts.EventBufferIdleTTL))

	if opts.Memory != nil {
		h.presence = newPresenceManager(opts.Memory)
		// Subscribe to cross-node broadcasts from peer nodes
		h.memorySub = opts.Memory.Subscribe(broadcastTopicPattern, h.handleRemoteBroadcast)
		// Keep long-lived connections' presence alive: without periodic Refresh
		// their presence entries expire after presenceTTL and they silently
		// vanish from Members/RoomSize while still connected.
		go h.presenceRefreshLoop()
	}

	return h
}

// presenceRefreshLoop periodically re-extends the presence TTL for every
// presence-tracked channel each active connection is subscribed to.
func (h *Hub) presenceRefreshLoop() {
	ticker := time.NewTicker(presenceRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-ticker.C:
			h.refreshPresence()
		}
	}
}

// refreshPresence extends the presence TTL for all active connections' presence
// channels. Called by presenceRefreshLoop and on every pong (see conn ping/pong).
func (h *Hub) refreshPresence() {
	if h.presence == nil {
		return
	}
	h.mu.RLock()
	conns := make([]*Conn, 0, len(h.conns))
	for _, c := range h.conns {
		conns = append(conns, c)
	}
	h.mu.RUnlock()

	for _, c := range conns {
		h.refreshConnPresence(c)
	}
}

// refreshConnPresence extends the presence TTL for every presence-tracked
// channel a single connection is subscribed to.
func (h *Hub) refreshConnPresence(c *Conn) {
	if h.presence == nil {
		return
	}
	c.subsMu.RLock()
	channels := make([]string, 0, len(c.subs))
	for ch := range c.subs {
		channels = append(channels, ch)
	}
	c.subsMu.RUnlock()

	for _, ch := range channels {
		for _, pattern := range h.presencePatterns {
			route := &channelRoute{pattern: pattern, segments: parseChannelPattern(pattern)}
			if _, matched := route.match(ch); matched {
				h.presence.Refresh(ch, c.id)
				break
			}
		}
	}
}

// ─────────────────────────── Route registration ───────────────────

// Channel registers a handler for events arriving on a channel pattern.
//
//	hub.Channel("chat.{room}", func(c *Conn, e *Event) error {
//	    return hub.Broadcast("chat."+e.Params["room"], e.Payload)
//	})
func (h *Hub) Channel(pattern string, fn HandlerFunc) {
	h.router.Register(pattern, fn)
}

// Presence marks a channel pattern as a presence channel.
// When a client subscribes/unsubscribes, their entry is written to Oni Memory.
//
//	hub.Presence("room.{id}")
func (h *Hub) Presence(pattern string) {
	h.presencePatterns = append(h.presencePatterns, pattern)
}

// OnConnect registers a hook called after every successful connection.
func (h *Hub) OnConnect(fn ConnectHandler) {
	h.connectHandlers = append(h.connectHandlers, fn)
}

// OnDisconnect registers a hook called when a connection closes.
func (h *Hub) OnDisconnect(fn DisconnectHandler) {
	h.disconnectHandlers = append(h.disconnectHandlers, fn)
}

// ─────────────────────────── HTTP handler ─────────────────────────

// ServeHTTP upgrades an HTTP request to a WebSocket connection.
// Mount this on your router:
//
//	router.Get("/ws", hub.ServeHTTP)
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Auth per connection
	var userID int64
	if h.opts.AuthFunc != nil {
		uid, err := h.opts.AuthFunc(r)
		if err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		userID = uid
	}

	// Upgrade
	ws, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.logger.Warn("realtime: upgrade failed", "error", err)
		return
	}

	conn := newConn(ws, h, userID)
	h.register(conn)

	// Run connect hooks
	for _, fn := range h.connectHandlers {
		if err := fn(conn); err != nil {
			h.logger.Warn("realtime: connect hook error", "conn", conn.id, "error", err)
			conn.sendError(err.Error())
			h.unregister(conn)
			// Tear the connection down: without cancelling the conn context and
			// closing the socket, the rejected connection leaks its goroutine and
			// the underlying websocket/file descriptor.
			conn.cancel()
			ws.Close()
			return
		}
	}

	// Send connection ack
	ack := &Event{
		Type:    EventTypeConnect,
		Payload: json.RawMessage(fmt.Sprintf(`{"conn_id":%q,"user_id":%d}`, conn.id, userID)),
		Ts:      time.Now().Unix(),
	}
	conn.Send(ack)

	// Start I/O loops
	go conn.writeLoop()
	conn.readLoop() // blocks until connection closes
}

// ─────────────────────────── Broadcast ───────────────────────────

// Broadcast sends an event to all connections subscribed to channel,
// including connections on other nodes (via Oni Memory pub/sub).
//
//	hub.Broadcast("chat.room1", myPayload)
func (h *Hub) Broadcast(channel string, payload any) error {
	e, err := NewEvent("broadcast", channel, payload)
	if err != nil {
		return err
	}

	// Buffer for reconnect resume
	h.buffer.Push(channel, e)

	// Push to local connections
	h.pushToChannel(channel, e)

	// Publish to Oni Memory for cross-node delivery
	h.publishBroadcast(channel, e)
	return nil
}

// BroadcastEvent broadcasts a pre-built Event to a channel.
func (h *Hub) BroadcastEvent(channel string, e *Event) error {
	if e.ID == "" {
		e.ID = newEventID()
	}
	h.buffer.Push(channel, e)
	h.pushToChannel(channel, e)
	h.publishBroadcast(channel, e)
	return nil
}

// publishBroadcast publishes an event to Oni Memory for cross-node delivery,
// wrapped in an origin envelope so this hub ignores its own loopback.
func (h *Hub) publishBroadcast(channel string, e *Event) {
	if h.mem == nil {
		return
	}
	b, err := e.Encode()
	if err != nil {
		return
	}
	env, err := json.Marshal(broadcastEnvelope{Origin: h.id, Event: b})
	if err != nil {
		return
	}
	// string, not []byte: the Redis transport JSON-encodes payloads and would
	// turn []byte into a base64 string the receiver cannot decode.
	h.mem.Publish(broadcastTopicPrefix+channel, string(env))
}

// Push sends an event directly to a specific connection by ID.
func (h *Hub) Push(connID string, e *Event) bool {
	h.mu.RLock()
	c, ok := h.conns[connID]
	h.mu.RUnlock()
	if !ok {
		return false
	}
	return c.Send(e)
}

// pushToChannel delivers e to all local connections subscribed to channel.
// It consults the broadcast index, so the cost scales with the channel's
// subscriber count — not with the total number of connections on the node.
// The event is encoded once and the same bytes are queued to every subscriber.
func (h *Hub) pushToChannel(channel string, e *Event) {
	b, err := e.Encode()
	if err != nil {
		return
	}
	h.chanMu.RLock()
	set := h.chanSubs[channel]
	conns := make([]*Conn, 0, len(set))
	for c := range set {
		conns = append(conns, c)
	}
	h.chanMu.RUnlock()

	for _, c := range conns {
		c.enqueue(b)
	}
}

// ─────────────────────────── Broadcast index ─────────────────────

// indexSubscribe adds a connection to the channel→conns broadcast index.
// Called by Conn.Subscribe while holding the conn's subsMu (ordering:
// subsMu → chanMu).
func (h *Hub) indexSubscribe(channel string, c *Conn) {
	h.chanMu.Lock()
	set, ok := h.chanSubs[channel]
	if !ok {
		set = make(map[*Conn]struct{})
		h.chanSubs[channel] = set
	}
	set[c] = struct{}{}
	h.chanMu.Unlock()
}

// indexUnsubscribe removes a connection from the broadcast index, dropping the
// channel's entry entirely once its last subscriber leaves.
func (h *Hub) indexUnsubscribe(channel string, c *Conn) {
	h.chanMu.Lock()
	if set, ok := h.chanSubs[channel]; ok {
		delete(set, c)
		if len(set) == 0 {
			delete(h.chanSubs, channel)
		}
	}
	h.chanMu.Unlock()
}

// detachConn removes a closing connection from every index entry and marks it
// detached so a racing Subscribe cannot re-insert it. Holds subsMu across the
// index updates (subsMu → chanMu, same ordering as Subscribe/Unsubscribe).
func (h *Hub) detachConn(c *Conn) {
	c.subsMu.Lock()
	c.detached = true
	for ch := range c.subs {
		h.indexUnsubscribe(ch, c)
	}
	c.subsMu.Unlock()
}

// handleRemoteBroadcast is the Oni Memory subscription handler for cross-node broadcasts.
func (h *Hub) handleRemoteBroadcast(topic string, payload any) {
	// topic = "oni.broadcast.<channel>"
	channel := ""
	if len(topic) > len(broadcastTopicPrefix) {
		channel = topic[len(broadcastTopicPrefix):]
	}

	var b []byte
	switch v := payload.(type) {
	case []byte:
		b = v
	case string:
		b = []byte(v)
	default:
		var err error
		b, err = json.Marshal(v)
		if err != nil {
			return
		}
	}

	// Broadcasts are published wrapped in an origin envelope. Skip our own
	// loopback (local subscribers were already served by pushToChannel).
	// A payload without an envelope (older node) is treated as a raw event.
	var env broadcastEnvelope
	if err := json.Unmarshal(b, &env); err == nil && len(env.Event) > 0 {
		if env.Origin == h.id {
			return
		}
		b = env.Event
	}

	var e Event
	if err := json.Unmarshal(b, &e); err != nil {
		return
	}
	e.Channel = channel

	// Buffer so clients on this node can resume it, then push to local
	// connections only (avoid re-broadcasting to Memory).
	h.buffer.Push(channel, &e)
	h.pushToChannel(channel, &e)
}

// ─────────────────────────── Presence ────────────────────────────

// RoomSize returns the number of connections subscribed to a channel.
// Uses Oni Memory for cross-node accuracy.
func (h *Hub) RoomSize(channel string) int {
	if h.presence != nil {
		return h.presence.Count(channel)
	}
	// Fallback: count local subscribers via the broadcast index.
	h.chanMu.RLock()
	defer h.chanMu.RUnlock()
	return len(h.chanSubs[channel])
}

// Members returns all presence info for a channel (cross-node via Oni Memory).
func (h *Hub) Members(channel string) []PresenceInfo {
	if h.presence != nil {
		return h.presence.Members(channel)
	}
	return nil
}

// ─────────────────────────── Event dispatch ───────────────────────

// dispatch is called by conn.readLoop when a message arrives from a client.
func (h *Hub) dispatch(c *Conn, msg []byte) {
	var e Event
	if err := json.Unmarshal(msg, &e); err != nil {
		c.sendError("invalid event format")
		return
	}
	e.ConnID = c.id
	e.UserID = c.UserID

	// Handle system events
	switch e.Type {
	case EventTypePing:
		pong := &Event{Type: EventTypePong, Ts: time.Now().Unix()}
		c.Send(pong)
		return
	case EventTypeResume:
		if e.Channel != "" {
			h.replayMissed(c, e.ID)
		}
		return
	case EventTypeSubscribe:
		// Explicit subscribe. If the channel has a registered handler, run it
		// FIRST so its authorization logic applies — the handler may reject the
		// subscription (e.g. "you can't subscribe to another user's channel").
		// Only on success does the framework subscribe the connection. Channels
		// with no handler are open and the connection subscribes directly.
		if e.Channel != "" {
			if msg := c.subscribeError(e.Channel); msg != "" {
				c.sendError(msg)
				return
			}
			if handler, params := h.router.Match(e.Channel); handler != nil {
				e.Params = params
				if err := handler(c, &e); err != nil {
					c.sendError(err.Error())
					return
				}
			}
			c.Subscribe(e.Channel)
			h.updatePresence(c, e.Channel, true)
			c.Send(&Event{Type: EventTypeAck, Channel: e.Channel, Ts: time.Now().Unix()})
		}
		return
	case EventTypeUnsubscribe:
		if e.Channel != "" {
			c.Unsubscribe(e.Channel)
			h.updatePresence(c, e.Channel, false)
		}
		return
	}

	// Route to channel handler
	if e.Channel != "" {
		handler, params := h.router.Match(e.Channel)
		if handler != nil {
			e.Params = params
			if err := handler(c, &e); err != nil {
				c.sendError(err.Error())
			}
			return
		}
		// Auto-subscribe if client sends to a channel with no explicit handler
		if msg := c.subscribeError(e.Channel); msg != "" {
			c.sendError(msg)
			return
		}
		c.Subscribe(e.Channel)
		// Check presence channels
		h.updatePresence(c, e.Channel, true)
	}
}

// replayMissed replays buffered events after lastEventID for a reconnecting
// client. It runs on the conn's read goroutine and blocks on a full send
// buffer instead of tripping the slow-consumer close: a replay can exceed the
// buffer, and the client is draining it.
func (h *Hub) replayMissed(c *Conn, lastEventID string) {
	// Replay from all channels this connection is subscribed to
	c.subsMu.RLock()
	channels := make([]string, 0, len(c.subs))
	for ch := range c.subs {
		channels = append(channels, ch)
	}
	c.subsMu.RUnlock()

	for _, ch := range channels {
		for _, e := range h.buffer.Since(ch, lastEventID) {
			b, err := e.Encode()
			if err != nil {
				continue
			}
			select {
			case c.send <- b:
			case <-c.ctx.Done():
				return
			}
		}
	}
}

// ─────────────────────────── Connection lifecycle ─────────────────

func (h *Hub) register(c *Conn) {
	h.mu.Lock()
	h.conns[c.id] = c
	h.mu.Unlock()
	h.logger.Debug("realtime: connection registered", "conn", c.id, "user", c.UserID)
}

func (h *Hub) unregister(c *Conn) {
	h.mu.Lock()
	delete(h.conns, c.id)
	h.mu.Unlock()

	// Remove the connection from the broadcast index for every channel it was
	// subscribed to (and block re-insertion by a racing Subscribe).
	h.detachConn(c)

	// Leave the presence channels this conn joined (its own subs, not a store scan).
	c.subsMu.RLock()
	for ch := range c.subs {
		h.updatePresence(c, ch, false)
	}
	c.subsMu.RUnlock()

	for _, fn := range h.disconnectHandlers {
		fn(c)
	}
	h.logger.Debug("realtime: connection unregistered", "conn", c.id, "user", c.UserID)
}

// updatePresence writes presence info to Oni Memory for presence-tracked channels.
func (h *Hub) updatePresence(c *Conn, channel string, joining bool) {
	if h.presence == nil {
		return
	}
	for _, pattern := range h.presencePatterns {
		route := &channelRoute{pattern: pattern, segments: parseChannelPattern(pattern)}
		if _, matched := route.match(channel); matched {
			if joining {
				h.presence.Join(channel, PresenceInfo{
					UserID: c.UserID,
					ConnID: c.id,
				})
				c.Subscribe(channel)
			} else {
				h.presence.Leave(channel, c.id)
			}
			return
		}
	}
}

// Shutdown closes all connections and stops the hub.
func (h *Hub) Shutdown() {
	h.cancel()
	if h.memorySub != nil {
		h.memorySub()
	}
	h.mu.Lock()
	for _, c := range h.conns {
		c.Close()
	}
	h.mu.Unlock()
}

// ConnCount returns the number of active connections on this node.
func (h *Hub) ConnCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.conns)
}

// sameOriginCheck is the default CheckOrigin: it allows requests with no Origin
// header (non-browser clients) and requests whose Origin host matches the Host
// header, and denies everything else. This blocks cross-site WebSocket
// hijacking by default; production apps that serve a browser from another origin
// should set Options.CheckOrigin explicitly.
func sameOriginCheck(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // non-browser client (no Origin) — allow
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}
