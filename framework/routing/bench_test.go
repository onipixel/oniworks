package routing

import (
	"net/http"
	"testing"

	onihttp "github.com/onipixel/oniworks/framework/http"
)

// mockWriter is a no-op ResponseWriter so benchmarks measure the router,
// not httptest.Recorder bookkeeping.
type mockWriter struct{ h http.Header }

func (m *mockWriter) Header() http.Header       { return m.h }
func (m *mockWriter) Write(b []byte) (int, error) { return len(b), nil }
func (m *mockWriter) WriteHeader(int)             {}

func benchHandler(c *onihttp.Context) error { return nil }

// benchRouter registers a realistic route table: a mix of static and
// parameterized routes across several resource groups.
func benchRouter(mw ...onihttp.MiddlewareFunc) *Router {
	r := New()
	if len(mw) > 0 {
		r.Use(mw...)
	}
	resources := []string{
		"users", "posts", "comments", "likes", "follows", "stories",
		"messages", "notifications", "bookmarks", "tags", "media", "search",
	}
	for _, res := range resources {
		r.Get("/"+res, benchHandler)
		r.Post("/"+res, benchHandler)
		r.Get("/"+res+"/:id", benchHandler)
		r.Put("/"+res+"/:id", benchHandler)
		r.Delete("/"+res+"/:id", benchHandler)
	}
	r.Get("/", benchHandler)
	r.Get("/health", benchHandler)
	r.Get("/static/*filepath", benchHandler)
	return r
}

func benchRequest(method, path string) *http.Request {
	req, _ := http.NewRequest(method, path, nil)
	return req
}

func BenchmarkRouterStaticFirst(b *testing.B) {
	r := benchRouter()
	req := benchRequest("GET", "/users")
	w := &mockWriter{h: http.Header{}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.ServeHTTP(w, req)
	}
}

func BenchmarkRouterStaticLast(b *testing.B) {
	r := benchRouter()
	req := benchRequest("GET", "/health")
	w := &mockWriter{h: http.Header{}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.ServeHTTP(w, req)
	}
}

func BenchmarkRouterParam(b *testing.B) {
	r := benchRouter()
	req := benchRequest("GET", "/notifications/12345")
	w := &mockWriter{h: http.Header{}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.ServeHTTP(w, req)
	}
}

func BenchmarkRouterWildcard(b *testing.B) {
	r := benchRouter()
	req := benchRequest("GET", "/static/js/app/main.js")
	w := &mockWriter{h: http.Header{}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.ServeHTTP(w, req)
	}
}

func BenchmarkRouterNotFound(b *testing.B) {
	r := benchRouter()
	req := benchRequest("GET", "/nope/nothing/here")
	w := &mockWriter{h: http.Header{}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.ServeHTTP(w, req)
	}
}

func passthrough(next onihttp.HandlerFunc) onihttp.HandlerFunc {
	return func(c *onihttp.Context) error { return next(c) }
}

func BenchmarkRouterWithMiddleware(b *testing.B) {
	r := benchRouter(passthrough, passthrough, passthrough)
	req := benchRequest("GET", "/notifications/12345")
	w := &mockWriter{h: http.Header{}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.ServeHTTP(w, req)
	}
}

func BenchmarkRouterParamAccess(b *testing.B) {
	r := New()
	r.Get("/users/:id/posts/:postID", func(c *onihttp.Context) error {
		_ = c.Param("id")
		_ = c.Param("postID")
		return nil
	})
	req := benchRequest("GET", "/users/42/posts/99")
	w := &mockWriter{h: http.Header{}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.ServeHTTP(w, req)
	}
}

func BenchmarkRouterJSON(b *testing.B) {
	r := New()
	r.Get("/users/:id", func(c *onihttp.Context) error {
		return c.JSON(200, onihttp.Map{"id": c.Param("id"), "name": "user"})
	})
	req := benchRequest("GET", "/users/42")
	w := &mockWriter{h: http.Header{}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.ServeHTTP(w, req)
	}
}

// BenchmarkRouterParallel exercises the read-lock path under contention.
func BenchmarkRouterParallel(b *testing.B) {
	r := benchRouter()
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		req := benchRequest("GET", "/notifications/12345")
		w := &mockWriter{h: http.Header{}}
		for pb.Next() {
			r.ServeHTTP(w, req)
		}
	})
}
