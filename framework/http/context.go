// Package http provides the HTTP kernel, context, request, and response abstractions.
package http

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/onipixel/oniworks/framework/validation"
)

// HandlerFunc is an OniWorks HTTP handler. Handlers return an error to signal failure;
// the error is dispatched to the registered error handler automatically.
type HandlerFunc func(*Context) error

// MiddlewareFunc wraps a HandlerFunc, returning a new HandlerFunc.
type MiddlewareFunc func(HandlerFunc) HandlerFunc

// Map is a convenience alias for map[string]any used in JSON/template responses.
type Map = map[string]any

// Context holds the request, response writer, URL params, and a per-request store.
// It is the single argument to every handler and middleware.
//
// A Context is only valid for the duration of the request that produced it.
// The router recycles Contexts through a sync.Pool, so handlers MUST NOT retain
// a *Context (or its Request/Response) past the point where they return. Use
// WithContext if you need a derived Context to carry into a goroutine that
// outlives the request — it returns an independent copy that is never pooled.
type Context struct {
	Request  *Request
	Response *Response

	// state holds the per-request key-value store behind a shared pointer so
	// every Context produced by WithContext sees the same lock and map — even
	// when the map is created lazily after the clone was made. (Embedding the
	// mutex by value would let `clone := *c` copy a live lock — a data race
	// flagged by `go vet`.)
	state *ctxState

	// ctx is the underlying context.Context (carries deadlines, cancellations, values).
	ctx context.Context

	// pooled marks a Context that originated from contextPool and may be
	// returned to it. Copies produced by WithContext have this cleared.
	pooled bool
}

// ctxState is the shared per-request store. The map is created lazily on first
// Set to keep the zero-work request path allocation-free.
type ctxState struct {
	mu    sync.RWMutex
	store map[string]any
}

// contextPool recycles Context/Request/Response allocations across requests.
var contextPool = sync.Pool{
	New: func() any {
		return &Context{
			Request:  &Request{},
			Response: &Response{},
			state:    &ctxState{},
		}
	},
}

// AcquireContext returns a pooled Context bound to w and r. The caller must
// return it with ReleaseContext once the request completes. Intended for the
// router; application code receives its Context as a handler argument.
func AcquireContext(w http.ResponseWriter, r *http.Request) *Context {
	c := contextPool.Get().(*Context)
	c.Request.Request = r
	c.Request.params = c.Request.params[:0]
	c.Response.reset(w)
	if c.state.store != nil {
		clear(c.state.store)
	}
	c.ctx = r.Context()
	c.pooled = true
	return c
}

// ReleaseContext returns a pooled Context to the pool. It is a no-op for
// Contexts that did not come from the pool (e.g. WithContext copies) or that
// were Detach()ed because something may still reference them.
func ReleaseContext(c *Context) {
	if c == nil || !c.pooled {
		return
	}
	c.Request.Request = nil
	c.Response.ResponseWriter = nil
	c.ctx = nil
	contextPool.Put(c)
}

// Detach permanently excludes this Context (and everything sharing its
// Request/Response/store, i.e. WithContext copies) from pool recycling. Call it
// when a reference may outlive the request — e.g. the Timeout middleware
// detaches when it abandons a still-running handler goroutine, so the goroutine
// can never race a recycled Context belonging to a later request. The objects
// are then reclaimed by the GC instead of the pool.
func (c *Context) Detach() { c.pooled = false }

// PushParam appends a URL path parameter. Called by the router as it matches;
// it writes into the Request's reused backing array (zero allocation on the
// hot path). Not intended for application code.
func (c *Context) PushParam(key, value string) {
	c.Request.params = append(c.Request.params, paramEntry{key, value})
}

// NewContext creates a standalone (non-pooled) Context from a raw http.Request
// and ResponseWriter. Used by tests and callers that construct a Context
// directly; the router uses AcquireContext for the pooled hot path.
func NewContext(w http.ResponseWriter, r *http.Request, params map[string]string) *Context {
	return &Context{
		Request:  newRequest(r, params),
		Response: newResponse(w),
		state:    &ctxState{},
		ctx:      r.Context(),
	}
}

// --- Context propagation ---

// Ctx returns the request's context.Context.
func (c *Context) Ctx() context.Context { return c.ctx }

// WithContext returns a shallow copy of the Context with a new context.Context.
// The copy shares the underlying store, Request and Response with the original,
// so BOTH are excluded from the pool (the original too, or its recycled state
// would leak into a later request) — safe to carry beyond the request lifecycle.
func (c *Context) WithContext(ctx context.Context) *Context {
	c.pooled = false
	clone := *c
	clone.ctx = ctx
	return &clone
}

// --- Per-request store ---

// Set stores a value in the per-request key-value store.
func (c *Context) Set(key string, value any) {
	s := c.state
	s.mu.Lock()
	if s.store == nil {
		s.store = make(map[string]any, 4)
	}
	s.store[key] = value
	s.mu.Unlock()
}

// Get retrieves a value from the per-request store.
func (c *Context) Get(key string) (any, bool) {
	s := c.state
	s.mu.RLock()
	if s.store == nil {
		s.mu.RUnlock()
		return nil, false
	}
	v, ok := s.store[key]
	s.mu.RUnlock()
	return v, ok
}

// MustGet retrieves a value and panics if the key is absent.
func (c *Context) MustGet(key string) any {
	v, ok := c.Get(key)
	if !ok {
		panic(fmt.Sprintf("context: key %q not found in store", key))
	}
	return v
}

// --- Response helpers ---

// JSON writes a JSON-encoded body with the given status code.
func (c *Context) JSON(status int, v any) error {
	c.Response.Header().Set("Content-Type", "application/json; charset=utf-8")
	c.Response.WriteHeader(status)
	return json.NewEncoder(c.Response).Encode(v)
}

// XML writes an XML-encoded body with the given status code.
func (c *Context) XML(status int, v any) error {
	c.Response.Header().Set("Content-Type", "application/xml; charset=utf-8")
	c.Response.WriteHeader(status)
	if _, err := fmt.Fprint(c.Response, xml.Header); err != nil {
		return err
	}
	return xml.NewEncoder(c.Response).Encode(v)
}

// String writes a plain-text body.
func (c *Context) String(status int, format string, args ...any) error {
	c.Response.Header().Set("Content-Type", "text/plain; charset=utf-8")
	c.Response.WriteHeader(status)
	_, err := fmt.Fprintf(c.Response, format, args...)
	return err
}

// HTML writes an HTML body.
func (c *Context) HTML(status int, html string) error {
	c.Response.Header().Set("Content-Type", "text/html; charset=utf-8")
	c.Response.WriteHeader(status)
	_, err := fmt.Fprint(c.Response, html)
	return err
}

// Data writes a raw byte body with an explicit content type.
func (c *Context) Data(status int, contentType string, b []byte) error {
	c.Response.Header().Set("Content-Type", contentType)
	c.Response.WriteHeader(status)
	_, err := c.Response.Write(b)
	return err
}

// NoContent sends a 204 No Content response.
func (c *Context) NoContent() error {
	c.Response.WriteHeader(http.StatusNoContent)
	return nil
}

// Redirect sends a redirect response.
func (c *Context) Redirect(status int, url string) error {
	http.Redirect(c.Response, c.Request.Request, url, status)
	return nil
}

// File serves a file from the local filesystem.
func (c *Context) File(path string) error {
	http.ServeFile(c.Response, c.Request.Request, path)
	return nil
}

// --- Cookies ---

// Cookie returns the value of the named request cookie, or an error if absent.
func (c *Context) Cookie(name string) (string, error) {
	ck, err := c.Request.Cookie(name)
	if err != nil {
		return "", err
	}
	return ck.Value, nil
}

// SetCookie writes a Set-Cookie header on the response.
func (c *Context) SetCookie(cookie *http.Cookie) {
	http.SetCookie(c.Response, cookie)
}

// --- Request helpers (delegated for ergonomics) ---

// Param returns a URL path parameter by name (e.g. ":id").
func (c *Context) Param(name string) string { return c.Request.Param(name) }

// ParamInt returns a URL path parameter parsed as an int.
func (c *Context) ParamInt(name string) (int, error) { return strconv.Atoi(c.Param(name)) }

// Query returns a URL query parameter by name.
func (c *Context) Query(name string) string { return c.Request.URL.Query().Get(name) }

// QueryD returns a URL query parameter, or def if absent.
func (c *Context) QueryD(name, def string) string { return c.DefaultQuery(name, def) }

// DefaultQuery returns a URL query parameter, or def if absent/empty.
func (c *Context) DefaultQuery(name, def string) string {
	if v := c.Request.URL.Query().Get(name); v != "" {
		return v
	}
	return def
}

// QueryInt returns a URL query parameter parsed as an int, or def if
// absent/unparseable.
func (c *Context) QueryInt(name string, def int) int {
	if v := c.Request.URL.Query().Get(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// QueryBool returns a URL query parameter parsed as a bool (false if
// absent/unparseable).
func (c *Context) QueryBool(name string) bool {
	b, _ := strconv.ParseBool(c.Request.URL.Query().Get(name))
	return b
}

// Header returns a request header by name.
func (c *Context) Header(name string) string { return c.Request.Header.Get(name) }

// Bind decodes the request body (JSON, XML, or form) into dest.
func (c *Context) Bind(dest any) error { return c.Request.Bind(dest) }

// Validate binds the request body into dest and then validates it against
// `validate` struct tags. On validation failure it returns a *ValidationError,
// which the router's error handler renders as a 422 with the field-level error
// map. Validate does NOT write to the response itself — returning the error is
// what triggers the single, correctly-formed response.
//
//	var req struct {
//	    Email    string `json:"email"    validate:"required,email"`
//	    Password string `json:"password" validate:"required,min=8"`
//	}
//	if err := c.Validate(&req); err != nil {
//	    return err // automatic 422 with {"errors":{"email":["..."]}}
//	}
func (c *Context) Validate(dest any) error {
	if err := c.Request.Bind(dest); err != nil {
		return NewHTTPError(http.StatusBadRequest, "invalid request body: "+err.Error())
	}
	if err := validation.Default().Validate(dest); err != nil {
		if verr, ok := err.(validation.Errors); ok {
			return &ValidationError{Fields: verr}
		}
		return NewHTTPError(http.StatusUnprocessableEntity, err.Error())
	}
	return nil
}

// FormValue returns a form field value.
func (c *Context) FormValue(name string) string { return c.Request.FormValue(name) }

// FormFile returns the first file uploaded under the given field name.
func (c *Context) FormFile(name string) (*multipart.FileHeader, error) {
	_, fh, err := c.Request.FormFile(name)
	return fh, err
}

// IsJSON reports whether the request content type is application/json.
func (c *Context) IsJSON() bool {
	return strings.Contains(c.Request.Header.Get("Content-Type"), "application/json")
}

// IsAJAX reports whether the request was made via XMLHttpRequest.
func (c *Context) IsAJAX() bool {
	return c.Request.Header.Get("X-Requested-With") == "XMLHttpRequest"
}

// IP returns the client's real IP address, respecting X-Forwarded-For only from
// trusted proxies (see SetTrustedProxies).
func (c *Context) IP() string { return c.Request.IP() }

// Method returns the HTTP method in uppercase.
func (c *Context) Method() string { return c.Request.Method }

// Path returns the request URL path.
func (c *Context) Path() string { return c.Request.URL.Path }

// --- Error helpers ---

// Abort returns an HTTPError with the given status and message. Returning it
// from a handler or middleware stops the chain and renders the error.
func (c *Context) Abort(status int, message string) error {
	return NewHTTPError(status, message)
}

// HTTPError represents an HTTP error with a status code and message.
type HTTPError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.Code, e.Message)
}

// NewHTTPError creates an HTTPError.
func NewHTTPError(code int, message string) *HTTPError {
	return &HTTPError{Code: code, Message: message}
}

// ValidationError carries field-level validation failures. The router's error
// handler renders it as a 422 Unprocessable Entity with the errors map.
type ValidationError struct {
	Fields validation.Errors
}

func (e *ValidationError) Error() string { return "validation failed" }
