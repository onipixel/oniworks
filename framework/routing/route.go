package routing

import onihttp "github.com/onipixel/oniworks/framework/http"

// Route is a handle to a registered route, used for post-registration
// configuration (naming, route-level middleware) and introspection.
type Route struct {
	compiled *compiledRoute
	router   *Router
}

// Name sets a symbolic name for the route (used by URL generation via r.URL("name",...)).
func (r *Route) Name(name string) *Route {
	if r.compiled != nil {
		r.compiled.name = name
		if r.router != nil {
			r.router.registerNamed(name, r.compiled)
		}
	}
	return r
}

// Middleware appends route-level middleware (runs after global middleware).
func (r *Route) Middleware(mw ...onihttp.MiddlewareFunc) *Route {
	if r.compiled == nil || len(mw) == 0 {
		return r
	}
	cr := r.compiled
	// Copy-on-write: the request path reads cr.mw lock-free, so it must never
	// observe a partially-appended slice.
	var s []onihttp.MiddlewareFunc
	if cur := cr.mw.Load(); cur != nil {
		s = append(s, *cur...)
	}
	s = append(s, mw...)
	cr.mw.Store(&s)
	cr.chain.Store(nil) // force chainFor to recompose with the new middleware
	return r
}

// GetMethod returns the HTTP method.
func (r *Route) GetMethod() string { return r.compiled.method }

// GetPath returns the URL pattern.
func (r *Route) GetPath() string { return r.compiled.pattern }

// GetName returns the route name.
func (r *Route) GetName() string { return r.compiled.name }
