package realtime

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	writeWait      = 10 * time.Second
	pongWait       = 60 * time.Second
	pingPeriod     = (pongWait * 9) / 10
	maxMessageSize = 512 * 1024 // 512 KB
	sendBufSize    = 256        // buffered send channel capacity
	maxSubsPerConn = 256        // channel subscriptions a client may hold
)

// connCounter numbers connections within this process; IDs are prefixed with
// the hub ID because presence keys are cluster-shared.
var connCounter uint64

// Conn represents a single WebSocket connection to a client.
// It runs two goroutines: a read loop and a write loop.
// The send channel provides backpressure — a client whose send buffer fills is
// disconnected (it reconnects and resumes) instead of silently missing events.
type Conn struct {
	id     string
	ws     *websocket.Conn
	hub    *Hub
	send   chan []byte
	ctx    context.Context
	cancel context.CancelFunc

	// Authenticated user (0 = anonymous)
	UserID int64

	// overflowed is set the first time the send buffer fills (see enqueue).
	overflowed atomic.Bool

	// subscriptions is the set of channel patterns this connection is subscribed to.
	// subsMu also guards detached. Lock ordering: subsMu is always acquired
	// BEFORE hub.chanMu (never the reverse) — Subscribe/Unsubscribe/detach hold
	// subsMu while updating the hub's broadcast index.
	subsMu sync.RWMutex
	subs   map[string]bool
	// detached is set once the hub has unregistered this connection; after that,
	// Subscribe must not re-insert the conn into the hub's broadcast index.
	detached bool

	// metadata is arbitrary per-connection data set by auth/middleware hooks.
	metaMu sync.RWMutex
	meta   map[string]any
}

func newConn(ws *websocket.Conn, hub *Hub, userID int64) *Conn {
	ctx, cancel := context.WithCancel(context.Background())
	n := atomic.AddUint64(&connCounter, 1)
	return &Conn{
		id:     hub.id + "-" + strconv.FormatUint(n, 16),
		ws:     ws,
		hub:    hub,
		send:   make(chan []byte, sendBufSize),
		ctx:    ctx,
		cancel: cancel,
		UserID: userID,
		subs:   make(map[string]bool),
		meta:   make(map[string]any),
	}
}

// ID returns the unique connection identifier.
func (c *Conn) ID() string { return c.id }

// Set stores a value in the per-connection metadata bag.
func (c *Conn) Set(key string, value any) {
	c.metaMu.Lock()
	c.meta[key] = value
	c.metaMu.Unlock()
}

// Get retrieves a value from the per-connection metadata bag.
func (c *Conn) Get(key string) (any, bool) {
	c.metaMu.RLock()
	v, ok := c.meta[key]
	c.metaMu.RUnlock()
	return v, ok
}

// Subscribe marks this connection as interested in a channel pattern.
// It also maintains the hub's channel→conns broadcast index so Broadcast only
// touches subscribers instead of scanning every connection on the node.
func (c *Conn) Subscribe(channel string) {
	c.subsMu.Lock()
	already := c.subs[channel]
	c.subs[channel] = true
	if !already && !c.detached && c.hub != nil {
		c.hub.indexSubscribe(channel, c)
	}
	c.subsMu.Unlock()
}

// subscribeError returns why the client may not subscribe to channel, or "".
func (c *Conn) subscribeError(channel string) string {
	if !validChannel(channel) {
		return "invalid channel name"
	}
	c.subsMu.RLock()
	defer c.subsMu.RUnlock()
	if !c.subs[channel] && len(c.subs) >= maxSubsPerConn {
		return "too many subscriptions"
	}
	return ""
}

// Unsubscribe removes a channel subscription (and the broadcast-index entry).
func (c *Conn) Unsubscribe(channel string) {
	c.subsMu.Lock()
	if _, ok := c.subs[channel]; ok {
		delete(c.subs, channel)
		if c.hub != nil {
			c.hub.indexUnsubscribe(channel, c)
		}
	}
	c.subsMu.Unlock()
}

// IsSubscribed reports whether this connection is subscribed to a channel.
func (c *Conn) IsSubscribed(channel string) bool {
	c.subsMu.RLock()
	ok := c.subs[channel]
	c.subsMu.RUnlock()
	return ok
}

// Send queues an event for delivery. Non-blocking — if the send buffer is
// full the connection is closed (see enqueue).
func (c *Conn) Send(e *Event) bool {
	b, err := e.Encode()
	if err != nil {
		return false
	}
	return c.enqueue(b)
}

// enqueue queues an encoded frame. On a full buffer it closes the connection
// rather than drop the frame: a silent drop leaves a gap the client can't see,
// while a reconnect resumes from its last received event ID.
func (c *Conn) enqueue(b []byte) bool {
	select {
	case c.send <- b:
		return true
	default:
		if c.overflowed.CompareAndSwap(false, true) {
			slog.Warn("realtime: send buffer full, closing slow connection", "conn", c.id)
			c.cancel()
		}
		return false
	}
}

// Close terminates the connection gracefully.
func (c *Conn) Close() {
	c.cancel()
}

// readLoop reads messages from the WebSocket and dispatches them to the hub.
func (c *Conn) readLoop() {
	defer func() {
		c.hub.unregister(c)
		c.cancel()
		c.ws.Close()
	}()

	c.ws.SetReadLimit(maxMessageSize)
	_ = c.ws.SetReadDeadline(time.Now().Add(pongWait))
	c.ws.SetPongHandler(func(string) error {
		return c.ws.SetReadDeadline(time.Now().Add(pongWait))
	})

	for {
		_, msg, err := c.ws.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				slog.Warn("realtime: unexpected close", "conn", c.id, "error", err)
			}
			return
		}
		c.hub.dispatch(c, msg)
	}
}

// writeLoop flushes the send queue to the WebSocket.
func (c *Conn) writeLoop() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		c.cancel() // unblock a replay waiting on c.send
		c.ws.Close()
	}()

	for {
		select {
		case <-c.ctx.Done():
			_ = c.ws.WriteMessage(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
			return

		case msg, ok := <-c.send:
			_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				_ = c.ws.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			if err := c.ws.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}

		case <-ticker.C:
			_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.ws.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

// sendError sends an error event to the client.
func (c *Conn) sendError(msg string) {
	e := &Event{
		Type:    EventTypeError,
		Payload: json.RawMessage(`{"error":` + fmt.Sprintf("%q", msg) + `}`),
		Ts:      time.Now().Unix(),
	}
	b, _ := e.Encode()
	c.enqueue(b)
}
