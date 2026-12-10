package memory

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

const gossipChannel = "oni:memory:sync"

// redisSyncAdapter uses Redis pub/sub as the cross-node sync transport.
// Use this instead of the built-in gossip when Redis is already in your stack.
type redisSyncAdapter struct {
	store  *Store
	client *redis.Client
	ctx    context.Context
	cancel context.CancelFunc
	logger *slog.Logger
}

type redisDelta struct {
	Type      string          `json:"t"`
	Key       string          `json:"k,omitempty"`
	Value     json.RawMessage `json:"v,omitempty"`
	ExpiresAt int64           `json:"exp,omitempty"` // unix nano
	Topic     string          `json:"tp,omitempty"`
	// Origin is the nodeID that published this delta. Used to drop our own
	// messages, which Redis fans back to every subscriber (including us).
	Origin string `json:"o,omitempty"`
	// Clock carries the sender's vector clock so remote sets keep their real
	// clock for last-write-wins instead of an empty (always-losing) clock.
	Clock *ClockValue `json:"c,omitempty"`
	// Counter carries a counter's full state (type "counter").
	Counter *counter `json:"ctr,omitempty"`
}

func newRedisSyncAdapter(store *Store, redisURL string) *redisSyncAdapter {
	opt, err := redis.ParseURL(redisURL)
	if err != nil {
		slog.Error("memory: invalid Redis URL", "url", redisURL, "error", err)
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := &redisSyncAdapter{
		store:  store,
		client: redis.NewClient(opt),
		ctx:    ctx,
		cancel: cancel,
		logger: slog.Default(),
	}
	go a.subscribe()
	return a
}

func (a *redisSyncAdapter) subscribe() {
	pubsub := a.client.Subscribe(a.ctx, gossipChannel)
	defer pubsub.Close()
	ch := pubsub.Channel()

	for {
		select {
		case <-a.ctx.Done():
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			a.applyMsg(msg.Payload)
		}
	}
}

func (a *redisSyncAdapter) applyMsg(raw string) {
	var delta redisDelta
	if err := json.Unmarshal([]byte(raw), &delta); err != nil {
		a.logger.Warn("memory: redis sync: bad message", "error", err)
		return
	}
	// Redis delivers our own publishes back to us. Drop them, otherwise every
	// local Publish/Set is applied twice on the originating node.
	if delta.Origin != "" && delta.Origin == a.store.nodeID {
		return
	}
	switch delta.Type {
	case "set":
		var value any
		if err := json.Unmarshal(delta.Value, &value); err != nil {
			return
		}
		var exp time.Time
		if delta.ExpiresAt > 0 {
			exp = time.Unix(0, delta.ExpiresAt)
		}
		clock := ClockValue{}
		if delta.Clock != nil {
			clock = *delta.Clock
		}
		a.store.applyRemoteSet(delta.Key, value, exp, clock)
	case "delete":
		clock := ClockValue{}
		if delta.Clock != nil {
			clock = *delta.Clock
		}
		a.store.applyRemoteDelete(delta.Key, clock, time.Time{})
	case "counter":
		if delta.Clock != nil {
			var exp time.Time
			if delta.ExpiresAt > 0 {
				exp = time.Unix(0, delta.ExpiresAt)
			}
			a.store.applyRemoteCounter(delta.Key, *delta.Clock, exp, delta.Counter)
		}
	case "publish":
		var value any
		if err := json.Unmarshal(delta.Value, &value); err != nil {
			return
		}
		a.store.applyRemotePublish(delta.Topic, value)
	}
}

func (a *redisSyncAdapter) publish(delta redisDelta) {
	b, err := json.Marshal(delta)
	if err != nil {
		return
	}
	if err := a.client.Publish(a.ctx, gossipChannel, string(b)).Err(); err != nil {
		a.logger.Warn("memory: redis publish failed", "error", err)
	}
}

func (a *redisSyncAdapter) broadcastSet(key string, e *entry) {
	b, _ := json.Marshal(e.Value)
	var exp int64
	if !e.ExpiresAt.IsZero() {
		exp = e.ExpiresAt.UnixNano()
	}
	clock := e.Clock
	a.publish(redisDelta{
		Type:      "set",
		Key:       key,
		Value:     json.RawMessage(b),
		ExpiresAt: exp,
		Origin:    a.store.nodeID,
		Clock:     &clock,
	})
}

// shortcut: Redis pub/sub has no per-peer link, so there is no catch-up on
// reconnect for this transport; the built-in gossip transport has it.
func (a *redisSyncAdapter) broadcastCounter(key string, e *entry) {
	var exp int64
	if !e.ExpiresAt.IsZero() {
		exp = e.ExpiresAt.UnixNano()
	}
	clock := e.Clock
	a.publish(redisDelta{Type: "counter", Key: key, ExpiresAt: exp, Origin: a.store.nodeID, Clock: &clock, Counter: e.Counter})
}

func (a *redisSyncAdapter) broadcastDelete(key string, clock ClockValue) {
	c := clock
	a.publish(redisDelta{Type: "delete", Key: key, Origin: a.store.nodeID, Clock: &c})
}

func (a *redisSyncAdapter) broadcastPublish(topic string, payload any) {
	b, _ := json.Marshal(payload)
	a.publish(redisDelta{Type: "publish", Topic: topic, Value: json.RawMessage(b), Origin: a.store.nodeID})
}

func (a *redisSyncAdapter) stop() {
	a.cancel()
	_ = a.client.Close()
}
