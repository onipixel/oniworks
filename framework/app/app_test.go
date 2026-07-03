package app

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	onihttp "github.com/onipixel/oniworks/framework/http"
)

// TestRebindEvictsCachedSingleton is the stale-instance regression: re-binding
// over an already-resolved singleton must evict the cached instance.
func TestRebindEvictsCachedSingleton(t *testing.T) {
	c := NewContainer()
	c.Singleton("svc", func(*Container) (any, error) { return "v1", nil })

	if v, _ := c.Make("svc"); v != "v1" {
		t.Fatalf("got %v, want v1", v)
	}

	c.Singleton("svc", func(*Container) (any, error) { return "v2", nil })
	if v, _ := c.Make("svc"); v != "v2" {
		t.Fatalf("re-bound singleton returned stale instance: %v", v)
	}

	// Bind (transient) over a resolved singleton must also evict.
	c.Bind("svc", func(*Container) (any, error) { return "v3", nil })
	if v, _ := c.Make("svc"); v != "v3" {
		t.Fatalf("Bind over singleton returned stale instance: %v", v)
	}
}

// TestCircularDependencyDetected verifies a factory cycle returns a clear
// error instead of overflowing the stack.
func TestCircularDependencyDetected(t *testing.T) {
	c := NewContainer()
	c.Bind("a", func(c *Container) (any, error) { return c.Make("b") })
	c.Bind("b", func(c *Container) (any, error) { return c.Make("a") })

	_, err := c.Make("a")
	if err == nil {
		t.Fatal("expected circular dependency error")
	}
	if !strings.Contains(err.Error(), "circular dependency") {
		t.Fatalf("error should mention the cycle: %v", err)
	}

	// The container must still be usable afterwards.
	c.Bind("ok", func(*Container) (any, error) { return 42, nil })
	if v, err := c.Make("ok"); err != nil || v != 42 {
		t.Fatalf("container unusable after cycle: %v, %v", v, err)
	}
}

// TestSelfCycleDetected covers the direct self-reference case.
func TestSelfCycleDetected(t *testing.T) {
	c := NewContainer()
	c.Singleton("self", func(c *Container) (any, error) { return c.Make("self") })
	if _, err := c.Make("self"); err == nil || !strings.Contains(err.Error(), "circular") {
		t.Fatalf("got %v, want circular dependency error", err)
	}
}

type recordProvider struct {
	registered bool
	booted     bool
}

func (p *recordProvider) Register(*Application) { p.registered = true }
func (p *recordProvider) Boot(*Application)     { p.booted = true }

// TestLateRegisteredProviderIsBooted is the never-booted regression: a
// provider registered after Boot() must be booted immediately.
func TestLateRegisteredProviderIsBooted(t *testing.T) {
	a := New()
	early := &recordProvider{}
	a.Register(early)
	a.Boot()
	if !early.booted {
		t.Fatal("early provider not booted")
	}

	late := &recordProvider{}
	a.Register(late)
	if !late.registered {
		t.Fatal("late provider not registered")
	}
	if !late.booted {
		t.Fatal("provider registered after Boot() was never booted")
	}
}

// TestBootRunsOnce verifies repeated Boot calls don't re-boot providers.
func TestBootRunsOnce(t *testing.T) {
	a := New()
	count := 0
	p := &countBootProvider{n: &count}
	a.Register(p)
	a.Boot()
	a.Boot()
	if count != 1 {
		t.Fatalf("Boot ran provider %d times, want 1", count)
	}
}

type countBootProvider struct{ n *int }

func (p *countBootProvider) Register(*Application) {}
func (p *countBootProvider) Boot(*Application)     { *p.n++ }

// TestLoadErrorFailsFast is the log-and-continue regression: a config load
// failure must be recorded and abort Serve.
func TestLoadErrorFailsFast(t *testing.T) {
	a := New().Load("does-not-exist-config.yaml")
	if a.Err() == nil {
		t.Fatal("Load of missing config file should record an error")
	}
	if err := a.Serve(); err == nil {
		t.Fatal("Serve should refuse to start with a config load error")
	}
	if err := a.ServeAddr("127.0.0.1:0"); err == nil {
		t.Fatal("ServeAddr should refuse to start with a config load error")
	}
}

// TestWireDefaultsRecoversPanicsAndHidesInternals verifies the default chain
// converts a panicking handler into a 500 and, outside dev environments, an
// error response never leaks internal details.
func TestWireDefaultsRecoversPanicsAndHidesInternals(t *testing.T) {
	a := New()
	a.Config.Set("app.env", "production")

	a.Router.Get("/panic", func(c *onihttp.Context) error {
		panic("kaboom secret detail")
	})
	a.Router.Get("/fail", func(c *onihttp.Context) error {
		return fmt.Errorf("secret internal failure")
	})
	a.wireDefaults()

	rr := httptest.NewRecorder()
	a.Router.ServeHTTP(rr, httptest.NewRequest("GET", "/panic", nil))
	if rr.Code != 500 {
		t.Fatalf("panicking handler returned %d, want 500", rr.Code)
	}

	rr = httptest.NewRecorder()
	a.Router.ServeHTTP(rr, httptest.NewRequest("GET", "/fail", nil))
	if body := rr.Body.String(); strings.Contains(body, "secret internal failure") {
		t.Fatalf("production error handler leaked internals: %s", body)
	}
}
