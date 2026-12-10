package routing

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	onihttp "github.com/onipixel/oniworks/framework/http"
)

// Router is the OniWorks HTTP router. It matches incoming requests against a
// per-method segment tree and dispatches them through a precomposed middleware
// chain. Route matching is O(path depth), independent of the number of routes.
type Router struct {
	mu          sync.RWMutex
	trees       map[string]*tree // method → routing tree
	allRoutes   []*compiledRoute
	namedRoutes map[string]*compiledRoute

	// globalMW holds router-wide middleware behind an atomic pointer so the
	// request path reads it without locking. Use replaces it copy-on-write and
	// bumps mwGen, invalidating cached per-route chains.
	globalMW atomic.Pointer[[]onihttp.MiddlewareFunc]
	mwGen    atomic.Uint64

	notFoundHandler onihttp.HandlerFunc
	errorHandler    func(*onihttp.Context, error)
}

// New creates a new Router with sensible defaults.
func New() *Router {
	r := &Router{
		trees:       make(map[string]*tree),
		namedRoutes: make(map[string]*compiledRoute),
	}
	r.notFoundHandler = defaultNotFound
	r.errorHandler = defaultErrorHandler
	return r
}

// Use appends global middleware that runs before every route handler.
func (r *Router) Use(mw ...onihttp.MiddlewareFunc) {
	if len(mw) == 0 {
		return
	}
	r.mu.Lock()
	var s []onihttp.MiddlewareFunc
	if cur := r.globalMW.Load(); cur != nil {
		s = append(s, *cur...)
	}
	s = append(s, mw...)
	r.globalMW.Store(&s)
	r.mwGen.Add(1) // invalidate cached route chains
	r.mu.Unlock()
}

// Group creates a route group with a shared prefix and optional middleware.
func (r *Router) Group(prefix string, fn func(*Group), mw ...onihttp.MiddlewareFunc) {
	g := &Group{
		prefix:      prefix,
		middlewares: mw,
		router:      r,
	}
	fn(g)
}

// --- Route registration shortcuts ---

func (r *Router) Get(path string, handler onihttp.HandlerFunc, mw ...onihttp.MiddlewareFunc) *Route {
	return r.addRoute("GET", path, handler, mw)
}
func (r *Router) Post(path string, handler onihttp.HandlerFunc, mw ...onihttp.MiddlewareFunc) *Route {
	return r.addRoute("POST", path, handler, mw)
}
func (r *Router) Put(path string, handler onihttp.HandlerFunc, mw ...onihttp.MiddlewareFunc) *Route {
	return r.addRoute("PUT", path, handler, mw)
}
func (r *Router) Patch(path string, handler onihttp.HandlerFunc, mw ...onihttp.MiddlewareFunc) *Route {
	return r.addRoute("PATCH", path, handler, mw)
}
func (r *Router) Delete(path string, handler onihttp.HandlerFunc, mw ...onihttp.MiddlewareFunc) *Route {
	return r.addRoute("DELETE", path, handler, mw)
}
func (r *Router) Head(path string, handler onihttp.HandlerFunc, mw ...onihttp.MiddlewareFunc) *Route {
	return r.addRoute("HEAD", path, handler, mw)
}
func (r *Router) Options(path string, handler onihttp.HandlerFunc, mw ...onihttp.MiddlewareFunc) *Route {
	return r.addRoute("OPTIONS", path, handler, mw)
}
func (r *Router) Any(path string, handler onihttp.HandlerFunc, mw ...onihttp.MiddlewareFunc) []*Route {
	methods := []string{"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"}
	routes := make([]*Route, 0, len(methods))
	for _, m := range methods {
		routes = append(routes, r.addRoute(m, path, handler, mw))
	}
	return routes
}

// NotFound sets a custom handler for unmatched routes.
func (r *Router) NotFound(h onihttp.HandlerFunc) {
	r.mu.Lock()
	r.notFoundHandler = h
	r.mu.Unlock()
}

// OnError sets a global error handler invoked when a handler returns error.
func (r *Router) OnError(h func(*onihttp.Context, error)) {
	r.mu.Lock()
	r.errorHandler = h
	r.mu.Unlock()
}

// addRoute registers a route internally and returns the *Route for chaining.
func (r *Router) addRoute(method, pattern string, handler onihttp.HandlerFunc, mw []onihttp.MiddlewareFunc) *Route {
	cr := &compiledRoute{
		method:   strings.ToUpper(method),
		pattern:  pattern,
		segments: parsePattern(pattern),
		handler:  handler,
	}
	if len(mw) > 0 {
		cp := append([]onihttp.MiddlewareFunc(nil), mw...)
		cr.mw.Store(&cp)
	}

	r.mu.Lock()
	t := r.trees[cr.method]
	if t == nil {
		t = &tree{}
		r.trees[cr.method] = t
	}
	t.insert(cr)
	r.allRoutes = append(r.allRoutes, cr)
	r.mu.Unlock()

	return &Route{compiled: cr, router: r}
}

// URL generates a URL for a named route, substituting params.
//
//	r.URL("user.show", "id", "42") → "/users/42"
//
// Param values are path-escaped, so "a/b" stays one segment ("a%2Fb").
func (r *Router) URL(name string, params ...string) (string, error) {
	r.mu.RLock()
	cr, ok := r.namedRoutes[name]
	r.mu.RUnlock()
	if !ok {
		return "", fmt.Errorf("router: no route named %q", name)
	}
	kv := make(map[string]string, len(params)/2)
	for i := 0; i+1 < len(params); i += 2 {
		kv[params[i]] = params[i+1]
	}
	var b strings.Builder
	for _, seg := range cr.segments {
		b.WriteByte('/')
		switch {
		case seg.wild:
			if v, ok := kv[seg.param]; ok {
				// A catch-all spans segments: escape each, keep the slashes.
				b.WriteString(strings.ReplaceAll(url.PathEscape(v), "%2F", "/"))
			}
		case seg.param != "":
			if v, ok := kv[seg.param]; ok {
				b.WriteString(url.PathEscape(v))
			} else {
				return "", fmt.Errorf("router: missing param %q for route %q", seg.param, name)
			}
		default:
			b.WriteString(seg.lit)
		}
	}
	if b.Len() == 0 {
		return "/", nil
	}
	return b.String(), nil
}

// Routes returns a snapshot of all registered routes (for `oni route:list`).
func (r *Router) Routes() []*Route {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Route, len(r.allRoutes))
	for i, cr := range r.allRoutes {
		out[i] = &Route{compiled: cr, router: r}
	}
	return out
}

// ServeHTTP implements http.Handler so Router can be passed directly to http.Server.
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	path := req.URL.Path
	if path == "" {
		path = "/"
	}

	// Tree access is under the read lock so concurrent route registration can
	// never race a lock-free tree walk. The lock is released before any
	// middleware/handler runs. globalMW is read lock-free via its atomic ptr.
	r.mu.RLock()
	var matched *compiledRoute
	if t := r.trees[req.Method]; t != nil {
		matched = t.match(path)
	}
	headFallback := false
	if matched == nil && req.Method == http.MethodHead {
		if gt := r.trees[http.MethodGet]; gt != nil {
			matched = gt.match(path)
			headFallback = matched != nil
		}
	}
	var allowed []string
	if matched == nil {
		allowed = r.allowedMethods(path)
	}
	notFound := r.notFoundHandler
	onErr := r.errorHandler
	r.mu.RUnlock()

	if matched == nil {
		// The path may exist under other methods → 405 / auto-OPTIONS rather
		// than 404. These still run global middleware so CORS can answer
		// preflight (OPTIONS) requests itself.
		c := onihttp.AcquireContext(w, req)
		defer onihttp.ReleaseContext(c)
		var handler onihttp.HandlerFunc
		switch {
		case len(allowed) > 0 && req.Method == http.MethodOptions:
			handler = autoOptions(allowed)
		case len(allowed) > 0:
			handler = methodNotAllowed(allowed)
		default:
			handler = notFound
		}
		if err := r.globalChain(handler)(c); err != nil {
			onErr(c, err)
		}
		return
	}

	// Expose the matched pattern like ServeMux does (metrics labels use it).
	req.Pattern = matched.pattern
	if headFallback {
		w = &headWriter{ResponseWriter: w}
	}
	c := onihttp.AcquireContext(w, req)
	defer onihttp.ReleaseContext(c)
	fillParams(matched, path, c)

	if err := r.chainFor(matched)(c); err != nil {
		onErr(c, err)
	}
}

// chainFor returns the composed global→route→handler pipeline for cr, building
// and caching it on first use (and after any Use that bumps mwGen).
func (r *Router) chainFor(cr *compiledRoute) onihttp.HandlerFunc {
	gen := r.mwGen.Load()
	if bc := cr.chain.Load(); bc != nil && bc.gen == gen {
		return bc.h
	}
	h := cr.handler
	if m := cr.mw.Load(); m != nil {
		route := *m
		for i := len(route) - 1; i >= 0; i-- {
			h = route[i](h)
		}
	}
	if g := r.globalMW.Load(); g != nil {
		global := *g
		for i := len(global) - 1; i >= 0; i-- {
			h = global[i](h)
		}
	}
	cr.chain.Store(&builtChain{gen: gen, h: h})
	return h
}

// globalChain wraps h in only the global middleware (used for 404/405/OPTIONS).
func (r *Router) globalChain(h onihttp.HandlerFunc) onihttp.HandlerFunc {
	if g := r.globalMW.Load(); g != nil {
		global := *g
		for i := len(global) - 1; i >= 0; i-- {
			h = global[i](h)
		}
	}
	return h
}

// allowedMethods returns the sorted set of HTTP methods registered for path.
// Caller holds r.mu (at least RLock).
func (r *Router) allowedMethods(path string) []string {
	var methods []string
	hasGet, hasHead := false, false
	for method, t := range r.trees {
		if t.match(path) != nil {
			methods = append(methods, method)
			if method == http.MethodGet {
				hasGet = true
			}
			if method == http.MethodHead {
				hasHead = true
			}
		}
	}
	if hasGet && !hasHead {
		methods = append(methods, http.MethodHead)
	}
	sort.Strings(methods)
	return methods
}

func methodNotAllowed(allowed []string) onihttp.HandlerFunc {
	return func(c *onihttp.Context) error {
		c.Response.Header().Set("Allow", strings.Join(allowed, ", "))
		return c.JSON(http.StatusMethodNotAllowed, onihttp.Map{
			"error":   "method not allowed",
			"allowed": allowed,
		})
	}
}

// autoOptions answers an OPTIONS request for a known path with 204 + Allow,
// unless an earlier middleware (e.g. CORS) already handled it.
func autoOptions(allowed []string) onihttp.HandlerFunc {
	return func(c *onihttp.Context) error {
		if c.Response.Committed() {
			return nil
		}
		c.Response.Header().Set("Allow", strings.Join(allowed, ", "))
		return c.NoContent()
	}
}

// headWriter discards the response body so a GET handler can serve a HEAD
// request without sending a payload (headers and status still flow).
type headWriter struct{ http.ResponseWriter }

func (h *headWriter) Write(b []byte) (int, error) { return len(b), nil }

// registerNamed is called by Route.Name() to register the compiled route by name.
func (r *Router) registerNamed(name string, cr *compiledRoute) {
	r.mu.Lock()
	r.namedRoutes[name] = cr
	r.mu.Unlock()
}

func defaultNotFound(c *onihttp.Context) error {
	return c.JSON(http.StatusNotFound, onihttp.Map{
		"error": "not found",
		"path":  c.Path(),
	})
}

func defaultErrorHandler(c *onihttp.Context, err error) {
	// Never write to an already-committed response — doing so appends a second
	// JSON body to whatever the handler already sent (corrupting the payload).
	if c.Response.Committed() {
		return
	}

	var verr *onihttp.ValidationError
	if errors.As(err, &verr) {
		_ = c.JSON(http.StatusUnprocessableEntity, onihttp.Map{
			"message": "validation failed",
			"errors":  verr.Fields,
		})
		return
	}

	code := http.StatusInternalServerError
	msg := "internal server error"
	var httpErr *onihttp.HTTPError
	if errors.As(err, &httpErr) {
		code = httpErr.Code
		msg = httpErr.Message
	}
	_ = c.JSON(code, onihttp.Map{"error": msg})
}
