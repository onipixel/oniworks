package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	onihttp "github.com/onipixel/oniworks/framework/http"
)

func corsResult(t *testing.T, cfg CORSConfig, origin string) (*httptest.ResponseRecorder) {
	t.Helper()
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Origin", origin)
	c := onihttp.NewContext(rr, req, nil)
	h := CORS(cfg)(func(c *onihttp.Context) error { return c.JSON(200, onihttp.Map{}) })
	if err := h(c); err != nil {
		t.Fatalf("handler: %v", err)
	}
	return rr
}

// TestCORSWildcardWithCredentialsNeverEmitsCredentials is the core regression:
// "*" + AllowCredentials must NOT send Access-Control-Allow-Credentials, since
// that would let any site read credentialed responses.
func TestCORSWildcardWithCredentialsNeverEmitsCredentials(t *testing.T) {
	rr := corsResult(t, CORSConfig{AllowOrigins: []string{"*"}, AllowCredentials: true}, "https://evil.example")
	if rr.Header().Get("Access-Control-Allow-Credentials") == "true" {
		t.Fatal("wildcard origin must never grant credentials")
	}
	// It may still reflect the origin (for non-credentialed use) but must Vary.
	if rr.Header().Get("Access-Control-Allow-Origin") == "https://evil.example" &&
		rr.Header().Get("Vary") == "" {
		t.Fatal("reflected origin must set Vary: Origin")
	}
}

// TestCORSExplicitOriginGetsCredentials verifies an explicitly allowed origin
// does receive credentials and a Vary header.
func TestCORSExplicitOriginGetsCredentials(t *testing.T) {
	rr := corsResult(t, CORSConfig{
		AllowOrigins:     []string{"https://app.example"},
		AllowCredentials: true,
	}, "https://app.example")
	if rr.Header().Get("Access-Control-Allow-Origin") != "https://app.example" {
		t.Fatalf("expected origin reflected, got %q", rr.Header().Get("Access-Control-Allow-Origin"))
	}
	if rr.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatal("explicit origin should receive credentials")
	}
	if rr.Header().Get("Vary") == "" {
		t.Fatal("explicit origin reflection must set Vary: Origin")
	}
}

// TestCORSWildcardNoCredentialsUsesLiteralStar verifies non-credentialed
// wildcard uses a cacheable literal "*".
func TestCORSWildcardNoCredentialsUsesLiteralStar(t *testing.T) {
	rr := corsResult(t, CORSConfig{AllowOrigins: []string{"*"}}, "https://anything.example")
	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("got %q, want literal *", got)
	}
}

// TestCORSDisallowedOrigin verifies an origin not in the list gets no CORS
// allow header.
func TestCORSDisallowedOrigin(t *testing.T) {
	rr := corsResult(t, CORSConfig{AllowOrigins: []string{"https://app.example"}}, "https://other.example")
	if rr.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("disallowed origin must not receive an allow-origin header")
	}
}

// corsOptions runs an OPTIONS request through CORS and reports whether the
// wrapped handler was reached.
func corsOptions(t *testing.T, cfg CORSConfig, origin, acrm string) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodOptions, "/", nil)
	req.Header.Set("Origin", origin)
	if acrm != "" {
		req.Header.Set("Access-Control-Request-Method", acrm)
	}
	c := onihttp.NewContext(rr, req, nil)
	called := false
	h := CORS(cfg)(func(c *onihttp.Context) error {
		called = true
		return c.String(http.StatusOK, "options body")
	})
	if err := h(c); err != nil {
		t.Fatalf("handler: %v", err)
	}
	return rr, called
}

// TestCORSPlainOptionsReachesHandler is the preflight-detection regression:
// an OPTIONS request WITHOUT Access-Control-Request-Method is not a preflight
// and must fall through to the route handler instead of being swallowed.
func TestCORSPlainOptionsReachesHandler(t *testing.T) {
	rr, called := corsOptions(t, CORSConfig{AllowOrigins: []string{"https://app.example"}},
		"https://app.example", "")
	if !called {
		t.Fatal("plain OPTIONS (no Access-Control-Request-Method) must reach the handler")
	}
	if rr.Code != http.StatusOK {
		t.Fatalf("got status %d, want the handler's 200", rr.Code)
	}
}

// TestCORSRealPreflightShortCircuits verifies a genuine preflight (OPTIONS +
// Access-Control-Request-Method) is answered 204 with allow headers and does
// not reach the handler.
func TestCORSRealPreflightShortCircuits(t *testing.T) {
	rr, called := corsOptions(t, CORSConfig{AllowOrigins: []string{"https://app.example"}},
		"https://app.example", "POST")
	if called {
		t.Fatal("preflight must not reach the handler")
	}
	if rr.Code != http.StatusNoContent {
		t.Fatalf("got status %d, want 204", rr.Code)
	}
	if rr.Header().Get("Access-Control-Allow-Methods") == "" {
		t.Fatal("allowed preflight must include Access-Control-Allow-Methods")
	}
}

// TestCORSDisallowedPreflightHasNoAllowHeaders verifies Echo semantics: a
// preflight from a disallowed origin gets 204 but NO CORS allow headers.
func TestCORSDisallowedPreflightHasNoAllowHeaders(t *testing.T) {
	rr, called := corsOptions(t, CORSConfig{AllowOrigins: []string{"https://app.example"}},
		"https://evil.example", "POST")
	if called {
		t.Fatal("preflight must not reach the handler")
	}
	if rr.Code != http.StatusNoContent {
		t.Fatalf("got status %d, want 204", rr.Code)
	}
	for _, hdr := range []string{
		"Access-Control-Allow-Origin",
		"Access-Control-Allow-Methods",
		"Access-Control-Allow-Headers",
		"Access-Control-Max-Age",
	} {
		if got := rr.Header().Get(hdr); got != "" {
			t.Fatalf("disallowed preflight must not emit %s (got %q)", hdr, got)
		}
	}
}
