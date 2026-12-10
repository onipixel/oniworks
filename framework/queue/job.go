package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"
)

// Job is the interface every queueable job must implement.
type Job interface {
	// Handle executes the job. Returning a non-nil error triggers retries.
	// It must return promptly once ctx is done: a Handle that outlives the
	// driver's visibility timeout gets the job delivered twice (see Driver).
	Handle(ctx context.Context) error
}

// Payload wraps a Job for wire transport (JSON encoding).
type Payload struct {
	// Class is the fully-qualified job type name (used by the registry to reconstruct it).
	Class string `json:"class"`
	// Data is the JSON-encoded job struct.
	Data json.RawMessage `json:"data"`
	// ID is a unique job identifier.
	ID string `json:"id"`
	// Attempts is the number of times this job has been attempted.
	Attempts int `json:"attempts"`
	// MaxAttempts is the maximum number of attempts before moving to dead-letter.
	MaxAttempts int `json:"max_attempts"`
	// Queue is the queue name this job was dispatched on.
	Queue string `json:"queue"`
	// AvailableAt is the UTC time after which the job may be picked up.
	AvailableAt time.Time `json:"available_at"`
}

// registry maps class names to factory functions for deserializing jobs.
// registryMu guards it: Register may be called from init() while workers
// concurrently look up factories in Unmarshal.
var (
	registryMu sync.RWMutex
	registry   = map[string]func() Job{}
)

// ClassNamer is an optional interface a Job may implement to override the
// class name stamped on its payloads at dispatch time. Register the job under
// the same custom name.
type ClassNamer interface {
	// Class returns the class name to use for this job type.
	Class() string
}

// CanonicalName returns the canonical class name for a job value. If the job
// implements ClassNamer, that override wins. Otherwise it is the bare struct
// type name with any pointer and package qualifier stripped
// (e.g. *main.WelcomeEmailJob → "WelcomeEmailJob"). Dispatch stamps this name
// on the payload, so Register must be called with the same name.
//
//	queue.Register(queue.CanonicalName(&WelcomeEmailJob{}), func() queue.Job { return &WelcomeEmailJob{} })
func CanonicalName(job Job) string {
	if c, ok := job.(ClassNamer); ok {
		return c.Class()
	}
	t := reflect.TypeOf(job)
	for t != nil && t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if t == nil {
		return ""
	}
	if name := t.Name(); name != "" {
		return name
	}
	// Anonymous/unnamed types: fall back to the full type string.
	return t.String()
}

// Register maps a class name to a factory for that job type.
// Call this once per job type, typically in an init() function. The class name
// must match what Dispatch stamps — the bare struct name, e.g. "WelcomeEmailJob"
// (see CanonicalName), or the job's Class() value if it implements ClassNamer.
// A raw package-qualified name will never match a dispatched job and every
// such job will dead-letter on Unmarshal.
//
//	queue.Register("WelcomeEmailJob", func() queue.Job { return &WelcomeEmailJob{} })
func Register(class string, factory func() Job) {
	registryMu.Lock()
	registry[class] = factory
	registryMu.Unlock()
}

// ErrUnknownClass is returned (wrapped) by Unmarshal when no job is
// registered for the payload's class.
var ErrUnknownClass = errors.New("queue: unknown job class")

// Unmarshal reconstructs a Job from a Payload using the registry.
func (p *Payload) Unmarshal() (Job, error) {
	registryMu.RLock()
	factory, ok := registry[p.Class]
	registryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownClass, p.Class)
	}
	j := factory()
	if err := json.Unmarshal(p.Data, j); err != nil {
		return nil, fmt.Errorf("queue: unmarshal job %q: %w", p.Class, err)
	}
	return j, nil
}
