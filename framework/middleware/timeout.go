package middleware

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"sync"
	"time"

	onihttp "github.com/onipixel/oniworks/framework/http"
)

// Timeout returns a middleware that cancels the request context after d and, if
// the handler has not finished by then, responds 503 Service Unavailable.
//
// It follows http.TimeoutHandler semantics: the handler writes into an
// in-memory buffer rather than straight to the socket. If the handler finishes
// in time, the buffered response is replayed to the real writer; if it times
// out, a 503 is written and the handler's continued writes are discarded. The
// handler goroutine gets its own Response wrapping the buffer, so it never
// shares mutable state with the timeout path — and outer middleware (Logger,
// Recovery) observe the true final status on c.Response. A panic in the
// handler is re-raised on the request goroutine so an outer Recovery can catch
// it (a recover cannot cross goroutines). As with the standard library, a
// handler that ignores context cancellation may keep running in the
// background, and response streaming/Hijack are not supported under Timeout.
func Timeout(d time.Duration) onihttp.MiddlewareFunc {
	return func(next onihttp.HandlerFunc) onihttp.HandlerFunc {
		return func(c *onihttp.Context) error {
			ctx, cancel := context.WithTimeout(c.Ctx(), d)
			defer cancel()

			// Start from headers outer middleware already set (Set-Cookie, Vary)
			// so the handler's Add extends them instead of replacing them.
			orig := c.Response.Header().Clone()
			tw := &timeoutWriter{header: orig.Clone(), status: http.StatusOK}

			// Give the handler goroutine its OWN Response wrapping the buffer.
			// c.Response keeps pointing at the real writer and is only touched
			// by this (parent) goroutine; the buffer is the only thing the
			// handler goroutine and the parent share, and it is mutex-guarded.
			cw := *c.Response
			cw.Wrap(tw)
			tc := c.WithContext(ctx)
			tc.Response = &cw

			done := make(chan error, 1)
			panicChan := make(chan any, 1)
			go func() {
				defer func() {
					if p := recover(); p != nil {
						panicChan <- p
					}
				}()
				done <- next(tc)
			}()

			select {
			case p := <-panicChan:
				// Re-panic on the request goroutine so an outer Recovery
				// middleware can catch it; otherwise the panic would kill the
				// whole process.
				panic(p)

			case err := <-done:
				// Handler fully returned — safe to replay its buffered output.
				// Copy headers unconditionally: a handler may set headers
				// without ever writing a status or body.
				// Only replay keys the handler changed, so a write made straight
				// to the real writer meanwhile (e.g. an outer session's
				// Regenerate cookie) is not reverted to the snapshot.
				dst := c.Response.Header()
				for k, vv := range tw.header {
					if !slices.Equal(vv, orig[k]) {
						dst[k] = vv
					}
				}
				if tw.wroteHeader {
					c.Response.WriteHeader(tw.status)
					if tw.buf.Len() > 0 {
						_, _ = c.Response.Write(tw.buf.Bytes())
					}
				}
				return err

			case <-ctx.Done():
				// Timed out. The abandoned handler goroutine still holds tc,
				// which shares this Context's Request and store — detach so the
				// router's pool never recycles them into a later request while
				// the goroutine can still touch them.
				c.Detach()
				// Mark the buffer dead so the still-running handler's writes
				// are dropped, then answer 503 through c.Response
				// (parent-owned) so outer middleware such as Logger observe
				// the real status instead of the handler's buffered one.
				tw.mu.Lock()
				tw.timedOut = true
				tw.mu.Unlock()
				c.Response.Header().Set("Content-Type", "application/json; charset=utf-8")
				c.Response.WriteHeader(http.StatusServiceUnavailable)
				_, _ = c.Response.Write([]byte(`{"error":"request timeout"}`))
				return nil
			}
		}
	}
}

// timeoutWriter is an in-memory http.ResponseWriter used by Timeout. All writes
// are buffered and guarded by mu; once timedOut is set, further writes are
// dropped so they can never reach the real socket.
type timeoutWriter struct {
	mu          sync.Mutex
	header      http.Header
	buf         bytes.Buffer
	status      int
	wroteHeader bool
	timedOut    bool
}

func (tw *timeoutWriter) Header() http.Header { return tw.header }

func (tw *timeoutWriter) WriteHeader(code int) {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	if tw.timedOut || tw.wroteHeader {
		return
	}
	tw.status = code
	tw.wroteHeader = true
}

func (tw *timeoutWriter) Write(b []byte) (int, error) {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	if tw.timedOut {
		return 0, http.ErrHandlerTimeout
	}
	if !tw.wroteHeader {
		tw.status = http.StatusOK
		tw.wroteHeader = true
	}
	return tw.buf.Write(b)
}
