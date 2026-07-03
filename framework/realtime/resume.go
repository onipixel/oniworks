package realtime

import (
	"sync"
	"sync/atomic"
	"time"
)

// defaultBufferIdleTTL is how long a channel ring may sit untouched before the
// janitor evicts it (overridable via Options.EventBufferIdleTTL).
const defaultBufferIdleTTL = 10 * time.Minute

// EventBuffer stores recent events per channel for reconnect/resume.
// When a client reconnects with a last_event_id, the hub replays all events
// published after that ID — no messages lost during brief disconnects.
//
// Rings are created on demand per channel and evicted again once idle for
// idleTTL (see janitor/evictIdle), so per-user or short-lived channels don't
// grow the buffer map without bound.
type EventBuffer struct {
	mu       sync.RWMutex
	channels map[string]*ringBuffer
	maxSize  int
	maxAge   time.Duration
	idleTTL  time.Duration
}

// NewEventBuffer creates a buffer retaining the last maxSize events per channel,
// up to maxAge old. Channel rings idle beyond the default idle TTL are eligible
// for eviction once a janitor is running (the Hub starts one automatically).
func NewEventBuffer(maxSize int, maxAge time.Duration) *EventBuffer {
	if maxSize <= 0 {
		maxSize = 512
	}
	if maxAge <= 0 {
		maxAge = 2 * time.Minute
	}
	return &EventBuffer{
		channels: make(map[string]*ringBuffer),
		maxSize:  maxSize,
		maxAge:   maxAge,
		idleTTL:  defaultBufferIdleTTL,
	}
}

// Push appends an event to the channel's ring buffer.
//
// lastTouched is stamped while eb.mu is held: evictIdle holds the write lock
// while it checks the stamp, so a ring being pushed to concurrently is always
// seen as fresh and can't be evicted out from under the push.
func (eb *EventBuffer) Push(channel string, e *Event) {
	eb.mu.Lock()
	rb, ok := eb.channels[channel]
	if !ok {
		rb = newRingBuffer(eb.maxSize)
		eb.channels[channel] = rb
	}
	rb.lastTouched.Store(time.Now().UnixNano())
	eb.mu.Unlock()
	rb.push(e)
}

// Since returns all buffered events for channel published after lastEventID.
// Pass "" to get all buffered events.
func (eb *EventBuffer) Since(channel, lastEventID string) []*Event {
	eb.mu.RLock()
	rb, ok := eb.channels[channel]
	if ok {
		rb.lastTouched.Store(time.Now().UnixNano())
	}
	eb.mu.RUnlock()
	if !ok {
		return nil
	}
	return rb.since(lastEventID, time.Now().Add(-eb.maxAge))
}

// evictIdle removes channel rings that have not been touched (pushed to or
// read for resume) within idleTTL. Returns the number of rings evicted.
func (eb *EventBuffer) evictIdle(now time.Time) int {
	if eb.idleTTL <= 0 {
		return 0
	}
	cutoff := now.Add(-eb.idleTTL).UnixNano()
	eb.mu.Lock()
	evicted := 0
	for ch, rb := range eb.channels {
		if rb.lastTouched.Load() < cutoff {
			delete(eb.channels, ch)
			evicted++
		}
	}
	eb.mu.Unlock()
	return evicted
}

// channelCount returns the number of live channel rings (test/introspection).
func (eb *EventBuffer) channelCount() int {
	eb.mu.RLock()
	defer eb.mu.RUnlock()
	return len(eb.channels)
}

// janitor periodically evicts idle channel rings until stop is closed.
// The Hub starts it on construction and stops it on Shutdown.
func (eb *EventBuffer) janitor(stop <-chan struct{}, interval time.Duration) {
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			eb.evictIdle(time.Now())
		}
	}
}

// janitorInterval derives a sensible sweep interval from the idle TTL:
// a quarter of the TTL, clamped to [1s, 1min].
func janitorInterval(idleTTL time.Duration) time.Duration {
	iv := idleTTL / 4
	if iv < time.Second {
		iv = time.Second
	}
	if iv > time.Minute {
		iv = time.Minute
	}
	return iv
}

// ─────────────────────────── ring buffer ──────────────────────────

type ringBuffer struct {
	// lastTouched is the UnixNano of the last push or resume read, used by the
	// EventBuffer janitor to evict idle rings. Written under eb.mu (see Push).
	lastTouched atomic.Int64

	mu     sync.Mutex
	events []*Event
	start  int
	count  int
	cap    int
}

func newRingBuffer(capacity int) *ringBuffer {
	return &ringBuffer{
		events: make([]*Event, capacity),
		cap:    capacity,
	}
}

func (rb *ringBuffer) push(e *Event) {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	pos := (rb.start + rb.count) % rb.cap
	rb.events[pos] = e
	if rb.count == rb.cap {
		rb.start = (rb.start + 1) % rb.cap
	} else {
		rb.count++
	}
}

func (rb *ringBuffer) since(lastEventID string, cutoff time.Time) []*Event {
	rb.mu.Lock()
	defer rb.mu.Unlock()

	// Collect the within-window events and remember where lastEventID sits.
	var window []*Event
	markerAt := -1
	for i := 0; i < rb.count; i++ {
		idx := (rb.start + i) % rb.cap
		e := rb.events[idx]
		if e == nil {
			continue
		}
		if e.Ts > 0 && time.Unix(e.Ts, 0).Before(cutoff) {
			continue
		}
		window = append(window, e)
		if lastEventID != "" && e.ID == lastEventID {
			markerAt = len(window) - 1
		}
	}

	switch {
	case lastEventID == "":
		return window
	case markerAt >= 0:
		// Found the client's last event → replay only what came after it.
		return window[markerAt+1:]
	default:
		// The client's lastEventID has aged out of the buffer. Replay the whole
		// in-window buffer rather than silently sending nothing — at-least-once
		// delivery; the client dedupes by event ID.
		return window
	}
}
