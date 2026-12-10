package testing

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	stdtesting "testing"
	"time"

	"github.com/onipixel/oniworks/framework/mail"
	"github.com/onipixel/oniworks/framework/queue"
	"github.com/onipixel/oniworks/framework/storage"
)

var (
	_ mail.Transport = (*FakeMail)(nil)
	_ queue.Driver   = (*FakeQueue)(nil)
	_ storage.Disk   = (*FakeStorage)(nil)
)

// ─────────────────────────── FakeMail ─────────────────────────────

// FakeMail records outgoing emails for use in tests. It is a mail.Transport:
// mailer.WithTransport(fake) sends nothing and records every message.
type FakeMail struct {
	mu   sync.RWMutex
	Sent []FakeMessage
}

// FakeMessage holds a recorded email.
type FakeMessage struct {
	To      []string
	Subject string
	HTML    string
	Text    string
	SentAt  time.Time
}

// Record adds a message to the sent list.
func (f *FakeMail) Record(msg FakeMessage) {
	msg.SentAt = time.Now()
	f.mu.Lock()
	f.Sent = append(f.Sent, msg)
	f.mu.Unlock()
}

// Send implements mail.Transport by recording msg.
func (f *FakeMail) Send(msg *mail.Message) error {
	f.Record(FakeMessage{To: msg.Recipients(), Subject: msg.SubjectLine(), HTML: msg.HTMLBody(), Text: msg.TextBody()})
	return nil
}

// Count returns the number of emails sent.
func (f *FakeMail) Count() int {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return len(f.Sent)
}

// Last returns the most recently recorded message.
func (f *FakeMail) Last() (FakeMessage, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if len(f.Sent) == 0 {
		return FakeMessage{}, false
	}
	return f.Sent[len(f.Sent)-1], true
}

// AssertSent fails the test if no email was sent to the given address.
func (f *FakeMail) AssertSent(t *stdtesting.T, to string) {
	t.Helper()
	f.mu.RLock()
	defer f.mu.RUnlock()
	for _, m := range f.Sent {
		for _, r := range m.To {
			if r == to {
				return
			}
		}
	}
	t.Errorf("fake mail: no email sent to %q", to)
}

// AssertNotSent fails the test if any email was sent to the given address.
func (f *FakeMail) AssertNotSent(t *stdtesting.T, to string) {
	t.Helper()
	f.mu.RLock()
	defer f.mu.RUnlock()
	for _, m := range f.Sent {
		for _, r := range m.To {
			if r == to {
				t.Errorf("fake mail: unexpected email sent to %q", to)
				return
			}
		}
	}
}

// Reset clears all recorded messages.
func (f *FakeMail) Reset() {
	f.mu.Lock()
	f.Sent = f.Sent[:0]
	f.mu.Unlock()
}

// ─────────────────────────── FakeQueue ────────────────────────────

// FakeQueue is a queue.Driver that records dispatched jobs for use in tests.
// It never hands jobs back to workers: wrap it in queue.NewManager and assert
// on what was dispatched.
type FakeQueue struct {
	mu   sync.RWMutex
	Jobs []FakeJob
}

// FakeJob records a dispatched job.
type FakeJob struct {
	Class   string
	Queue   string
	Payload any
	Delay   time.Duration
}

// Record adds a job to the fake queue.
func (fq *FakeQueue) Record(job FakeJob) {
	fq.mu.Lock()
	fq.Jobs = append(fq.Jobs, job)
	fq.mu.Unlock()
}

// Push records p (queue.Driver). Payload is the job's JSON (json.RawMessage).
func (fq *FakeQueue) Push(_ context.Context, q string, p *queue.Payload) error {
	fq.Record(FakeJob{Class: p.Class, Queue: q, Payload: p.Data, Delay: max(time.Until(p.AvailableAt), 0)})
	return nil
}

// Pop always reports an empty queue: recorded jobs are never executed.
func (fq *FakeQueue) Pop(context.Context, string) (*queue.Payload, error) { return nil, nil }

// Ack is a no-op (queue.Driver).
func (fq *FakeQueue) Ack(context.Context, *queue.Payload) error { return nil }

// Dead is a no-op (queue.Driver).
func (fq *FakeQueue) Dead(context.Context, *queue.Payload) error { return nil }

// Release is a no-op (queue.Driver).
func (fq *FakeQueue) Release(context.Context, *queue.Payload, time.Duration) error { return nil }

// Count returns the number of dispatched jobs.
func (fq *FakeQueue) Count() int {
	fq.mu.RLock()
	defer fq.mu.RUnlock()
	return len(fq.Jobs)
}

// AssertDispatched fails if no job of the given class was dispatched.
func (fq *FakeQueue) AssertDispatched(t *stdtesting.T, class string) {
	t.Helper()
	fq.mu.RLock()
	defer fq.mu.RUnlock()
	for _, j := range fq.Jobs {
		if j.Class == class {
			return
		}
	}
	t.Errorf("fake queue: job %q was not dispatched", class)
}

// AssertNotDispatched fails if a job of the given class was dispatched.
func (fq *FakeQueue) AssertNotDispatched(t *stdtesting.T, class string) {
	t.Helper()
	fq.mu.RLock()
	defer fq.mu.RUnlock()
	for _, j := range fq.Jobs {
		if j.Class == class {
			t.Errorf("fake queue: job %q was unexpectedly dispatched", class)
			return
		}
	}
}

// Reset clears all recorded jobs.
func (fq *FakeQueue) Reset() {
	fq.mu.Lock()
	fq.Jobs = fq.Jobs[:0]
	fq.mu.Unlock()
}

// ─────────────────────────── FakeStorage ──────────────────────────

// FakeStorage is an in-memory storage.Disk for use in tests.
type FakeStorage struct {
	mu      sync.RWMutex
	Objects map[string][]byte
}

// NewFakeStorage creates an empty FakeStorage.
func NewFakeStorage() *FakeStorage {
	return &FakeStorage{Objects: make(map[string][]byte)}
}

// Has reports whether the given path has been stored.
func (fs *FakeStorage) Has(path string) bool {
	fs.mu.RLock()
	defer fs.mu.RUnlock()
	_, ok := fs.Objects[path]
	return ok
}

// Contents returns the stored bytes for path.
func (fs *FakeStorage) Contents(path string) ([]byte, bool) {
	fs.mu.RLock()
	defer fs.mu.RUnlock()
	b, ok := fs.Objects[path]
	return b, ok
}

func notFound(path string) error { return fmt.Errorf("fake storage: %q: %w", path, os.ErrNotExist) }

// Put stores the contents of r at path (storage.Disk).
func (fs *FakeStorage) Put(_ context.Context, path string, r io.Reader, _ ...storage.PutOptions) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.Objects == nil {
		fs.Objects = make(map[string][]byte)
	}
	fs.Objects[path] = b
	return nil
}

// Get returns a reader for the object at path (storage.Disk).
func (fs *FakeStorage) Get(_ context.Context, path string) (io.ReadCloser, error) {
	b, ok := fs.Contents(path)
	if !ok {
		return nil, notFound(path)
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

// Delete removes path; deleting a missing object is not an error (storage.Disk).
func (fs *FakeStorage) Delete(_ context.Context, path string) error {
	fs.mu.Lock()
	delete(fs.Objects, path)
	fs.mu.Unlock()
	return nil
}

// Exists reports whether path is stored (storage.Disk).
func (fs *FakeStorage) Exists(_ context.Context, path string) (bool, error) {
	return fs.Has(path), nil
}

// URL returns "/" + path (storage.Disk).
func (fs *FakeStorage) URL(path string) string { return "/" + path }

// SignedURL returns URL(path) (storage.Disk).
func (fs *FakeStorage) SignedURL(_ context.Context, path string, _ time.Duration) (string, error) {
	return fs.URL(path), nil
}

// List returns the stored keys under prefix, sorted (storage.Disk).
func (fs *FakeStorage) List(_ context.Context, prefix string) ([]string, error) {
	fs.mu.RLock()
	defer fs.mu.RUnlock()
	var keys []string
	for k := range fs.Objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys, nil
}

// Size returns the byte size of path (storage.Disk).
func (fs *FakeStorage) Size(_ context.Context, path string) (int64, error) {
	b, ok := fs.Contents(path)
	if !ok {
		return 0, notFound(path)
	}
	return int64(len(b)), nil
}

// Copy duplicates src to dst (storage.Disk).
func (fs *FakeStorage) Copy(_ context.Context, src, dst string) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	b, ok := fs.Objects[src]
	if !ok {
		return notFound(src)
	}
	fs.Objects[dst] = bytes.Clone(b)
	return nil
}

// Move renames src to dst (storage.Disk).
func (fs *FakeStorage) Move(_ context.Context, src, dst string) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	b, ok := fs.Objects[src]
	if !ok {
		return notFound(src)
	}
	delete(fs.Objects, src)
	fs.Objects[dst] = b
	return nil
}

// AssertStored fails if path was not stored.
func (fs *FakeStorage) AssertStored(t *stdtesting.T, path string) {
	t.Helper()
	if !fs.Has(path) {
		t.Errorf("fake storage: %q was not stored", path)
	}
}

// AssertNotStored fails if path was stored.
func (fs *FakeStorage) AssertNotStored(t *stdtesting.T, path string) {
	t.Helper()
	if fs.Has(path) {
		t.Errorf("fake storage: %q was unexpectedly stored", path)
	}
}

// Reset removes all stored objects.
func (fs *FakeStorage) Reset() {
	fs.mu.Lock()
	fs.Objects = make(map[string][]byte)
	fs.mu.Unlock()
}
