// Package routing provides a high-performance segment-tree HTTP router.
package routing

import (
	"strings"
	"sync/atomic"

	onihttp "github.com/onipixel/oniworks/framework/http"
)

// segment represents one path component after splitting on "/".
type segment struct {
	lit   string // literal text (if not param/wild)
	param string // parameter name (non-empty for :name segments)
	wild  bool   // true for *rest wildcard (matches everything remaining)
}

// builtChain is a fully-composed middleware+handler pipeline for a route,
// tagged with the router middleware generation it was built for. Rebuilt only
// when global middleware changes (Router.Use), so the request path reads it
// lock-free.
type builtChain struct {
	gen uint64
	h   onihttp.HandlerFunc
}

// compiledRoute is a route with its path parsed into matchable segments.
type compiledRoute struct {
	method   string
	pattern  string
	segments []segment
	handler  onihttp.HandlerFunc
	name     string

	// mw holds the route-level middleware (group + route). Stored behind an
	// atomic pointer so Route.Middleware can replace it without racing the
	// lock-free request path.
	mw atomic.Pointer[[]onihttp.MiddlewareFunc]

	// chain caches the composed global+route pipeline (see builtChain).
	chain atomic.Pointer[builtChain]
}

// node is one level of the routing tree. Matching precedence at each node is
// static child → parameter child → wildcard child.
type node struct {
	static map[string]*node // literal segment → child
	param  *node            // ":name" child (matches any single segment)
	wild   *node            // "*rest" child (terminal; matches the remainder)
	route  *compiledRoute   // non-nil if a route terminates here
}

// tree is the root of a per-method routing tree.
type tree struct {
	root node
}

// parsePattern splits a URL pattern into typed segments.
// Both ":name" and "{name}" are accepted as named parameters.
// "/users/:id/posts/*rest" → [{lit:"users"}, {param:"id"}, {lit:"posts"}, {wild:true,param:"rest"}]
func parsePattern(pattern string) []segment {
	parts := splitPath(pattern)
	segs := make([]segment, 0, len(parts))
	for _, p := range parts {
		switch {
		case p == "":
			continue
		case strings.HasPrefix(p, "*"):
			name := p[1:]
			if name == "" {
				name = "*"
			}
			segs = append(segs, segment{wild: true, param: name})
			return segs // wildcard eats the rest; ignore any trailing segments
		case strings.HasPrefix(p, ":"):
			segs = append(segs, segment{param: p[1:]})
		case strings.HasPrefix(p, "{") && strings.HasSuffix(p, "}"):
			segs = append(segs, segment{param: p[1 : len(p)-1]})
		default:
			segs = append(segs, segment{lit: p})
		}
	}
	return segs
}

// insert adds cr's segments into the tree, returning the terminal node. It
// panics on a duplicate exact route (a real bug that first-match-wins would
// otherwise hide).
func (t *tree) insert(cr *compiledRoute) {
	n := &t.root
	for _, seg := range cr.segments {
		switch {
		case seg.wild:
			if n.wild == nil {
				n.wild = &node{}
			}
			n = n.wild
			// wildcard is terminal — stop descending
			if n.route != nil {
				panic("routing: duplicate route " + cr.method + " " + cr.pattern)
			}
			n.route = cr
			return
		case seg.param != "":
			if n.param == nil {
				n.param = &node{}
			}
			n = n.param
		default:
			if n.static == nil {
				n.static = make(map[string]*node)
			}
			child := n.static[seg.lit]
			if child == nil {
				child = &node{}
				n.static[seg.lit] = child
			}
			n = child
		}
	}
	if n.route != nil {
		panic("routing: duplicate route " + cr.method + " " + cr.pattern)
	}
	n.route = cr
}

// match walks the tree for path (no query string), returning the matched route.
// It backtracks: a static branch that dead-ends falls through to the parameter
// and wildcard branches, so overlapping patterns resolve correctly.
func (t *tree) match(path string) *compiledRoute {
	return t.root.match(trimPath(path))
}

func (n *node) match(rest string) *compiledRoute {
	if rest == "" {
		return n.route
	}
	seg, tail := splitFirst(rest)

	if n.static != nil {
		if child, ok := n.static[seg]; ok {
			if r := child.match(tail); r != nil {
				return r
			}
		}
	}
	if n.param != nil {
		if r := n.param.match(tail); r != nil {
			return r
		}
	}
	if n.wild != nil {
		return n.wild.route
	}
	return nil
}

// fillParams extracts path parameters for an already-matched route, pushing
// them into the pooled Context. Because the route is known to match, this is a
// single deterministic pass with no backtracking.
func fillParams(cr *compiledRoute, path string, c *onihttp.Context) {
	if len(cr.segments) == 0 {
		return
	}
	p := trimPath(path)
	for _, seg := range cr.segments {
		if seg.wild {
			c.PushParam(seg.param, p)
			return
		}
		s, tail := splitFirst(p)
		if seg.param != "" {
			c.PushParam(seg.param, s)
		}
		p = tail
	}
}

// trimPath strips one leading slash and any trailing slash so "/users/" and
// "/users" match the same route.
func trimPath(p string) string {
	if len(p) > 0 && p[0] == '/' {
		p = p[1:]
	}
	if len(p) > 0 && p[len(p)-1] == '/' {
		p = p[:len(p)-1]
	}
	return p
}

// splitFirst returns the first "/"-delimited segment of p (which has no leading
// slash) and the remainder, without allocating.
func splitFirst(p string) (seg, rest string) {
	i := strings.IndexByte(p, '/')
	if i < 0 {
		return p, ""
	}
	return p[:i], p[i+1:]
}

// splitPath splits a URL path by "/" ignoring leading/trailing slashes.
// Used only at registration time (parsePattern), never on the request path.
func splitPath(p string) []string {
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimSuffix(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}
