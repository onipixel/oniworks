package middleware

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	onihttp "github.com/onipixel/oniworks/framework/http"
	"github.com/onipixel/oniworks/framework/routing"
)

func runCompress(t *testing.T, acceptGzip bool, h onihttp.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	if acceptGzip {
		req.Header.Set("Accept-Encoding", "gzip")
	}
	c := onihttp.NewContext(rr, req, nil)
	wrapped := Compress()(h)
	if err := wrapped(c); err != nil {
		t.Fatalf("handler: %v", err)
	}
	return rr
}

// TestCompressGzipsJSON verifies compressible content IS gzipped and decodes back.
func TestCompressGzipsJSON(t *testing.T) {
	body := strings.Repeat("oniworks ", 200)
	rr := runCompress(t, true, func(c *onihttp.Context) error {
		return c.JSON(200, onihttp.Map{"data": body})
	})
	if rr.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip encoding, got %q", rr.Header().Get("Content-Encoding"))
	}
	gr, err := gzip.NewReader(bytes.NewReader(rr.Body.Bytes()))
	if err != nil {
		t.Fatalf("body is not valid gzip: %v", err)
	}
	out, _ := io.ReadAll(gr)
	if !strings.Contains(string(out), "oniworks") {
		t.Fatal("decompressed body missing content")
	}
}

// TestCompressSkipsImages is the double-encode regression: an already-compressed
// content type must NOT be gzipped or labeled Content-Encoding: gzip.
func TestCompressSkipsImages(t *testing.T) {
	rr := runCompress(t, true, func(c *onihttp.Context) error {
		c.Response.Header().Set("Content-Type", "image/png")
		_, _ = c.Response.Write([]byte("\x89PNG fake image bytes"))
		return nil
	})
	if rr.Header().Get("Content-Encoding") == "gzip" {
		t.Fatal("image/png must not be gzipped")
	}
	if !strings.Contains(rr.Body.String(), "PNG") {
		t.Fatalf("image body should pass through unchanged, got %q", rr.Body.String())
	}
}

// TestCompressSkipsNoContent verifies a 204 isn't labeled gzip.
func TestCompressSkipsNoContent(t *testing.T) {
	rr := runCompress(t, true, func(c *onihttp.Context) error {
		return c.NoContent()
	})
	if rr.Header().Get("Content-Encoding") == "gzip" {
		t.Fatal("204 No Content must not advertise gzip")
	}
}

// TestCompressSkipsWithoutAcceptEncoding verifies no compression when the client
// doesn't accept gzip.
func TestCompressSkipsWithoutAcceptEncoding(t *testing.T) {
	rr := runCompress(t, false, func(c *onihttp.Context) error {
		return c.JSON(200, onihttp.Map{"x": strings.Repeat("y", 500)})
	})
	if rr.Header().Get("Content-Encoding") == "gzip" {
		t.Fatal("must not gzip when client does not accept it")
	}
}

// TestCompressLevelHonored verifies the configured level produces a valid
// gzip stream (and doesn't panic) — the level arg was previously a no-op.
func TestCompressLevelHonored(t *testing.T) {
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	c := onihttp.NewContext(rr, req, nil)
	h := Compress(gzip.BestCompression)(func(c *onihttp.Context) error {
		return c.JSON(200, onihttp.Map{"d": strings.Repeat("z", 1000)})
	})
	if err := h(c); err != nil {
		t.Fatal(err)
	}
	if rr.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal("expected gzip with BestCompression")
	}
	if _, err := gzip.NewReader(bytes.NewReader(rr.Body.Bytes())); err != nil {
		t.Fatalf("invalid gzip stream at BestCompression: %v", err)
	}
}

// TestCompressSniffsMissingContentType is the mislabel regression: a handler
// that writes a body without setting Content-Type used to get its COMPRESSED
// bytes sniffed by net/http and be served as application/x-gzip. The middleware
// must sniff the uncompressed first chunk and set the real type itself.
func TestCompressSniffsMissingContentType(t *testing.T) {
	body := strings.Repeat("plain text payload for sniffing ", 50)
	rr := runCompress(t, true, func(c *onihttp.Context) error {
		_, err := c.Response.Write([]byte(body)) // no Content-Type set
		return err
	})

	ct := rr.Header().Get("Content-Type")
	if !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("sniffed Content-Type = %q, want text/plain*", ct)
	}
	if rr.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal("sniffed text should still be compressed")
	}
	gr, err := gzip.NewReader(bytes.NewReader(rr.Body.Bytes()))
	if err != nil {
		t.Fatalf("body is not valid gzip: %v", err)
	}
	out, _ := io.ReadAll(gr)
	if string(out) != body {
		t.Fatal("decompressed body does not round-trip")
	}
}

// TestCompressSniffsBinaryAndSkips verifies binary content written without a
// Content-Type is sniffed (image/png) and NOT compressed.
func TestCompressSniffsBinaryAndSkips(t *testing.T) {
	png := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0x00}, 100)...)
	rr := runCompress(t, true, func(c *onihttp.Context) error {
		_, err := c.Response.Write(png) // no Content-Type set
		return err
	})
	if got := rr.Header().Get("Content-Type"); got != "image/png" {
		t.Fatalf("sniffed Content-Type = %q, want image/png", got)
	}
	if rr.Header().Get("Content-Encoding") == "gzip" {
		t.Fatal("sniffed binary must not be gzipped")
	}
	if !bytes.Equal(rr.Body.Bytes(), png) {
		t.Fatal("binary body should pass through unchanged")
	}
}

// TestCompressVaryAlwaysSet is the cache-poisoning regression: Vary must be
// present even when the client did NOT send Accept-Encoding: gzip.
func TestCompressVaryAlwaysSet(t *testing.T) {
	rr := runCompress(t, false, func(c *onihttp.Context) error {
		return c.String(200, "hi")
	})
	if got := rr.Header().Get("Vary"); got != "Accept-Encoding" {
		t.Fatalf("Vary = %q, want Accept-Encoding even without gzip clients", got)
	}
}

// fakeHijacker is a ResponseWriter that records Hijack calls.
type fakeHijacker struct {
	http.ResponseWriter
	hijacked bool
}

func (f *fakeHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	f.hijacked = true
	return nil, nil, nil
}

// TestCompressHijackDelegates verifies WebSocket-style upgrades work under
// Compress: Hijack must be forwarded to the underlying writer.
func TestCompressHijackDelegates(t *testing.T) {
	fh := &fakeHijacker{ResponseWriter: httptest.NewRecorder()}
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	c := onihttp.NewContext(fh, req, nil)

	h := Compress()(func(c *onihttp.Context) error {
		_, _, err := c.Response.Hijack()
		return err
	})
	if err := h(c); err != nil {
		t.Fatalf("Hijack through Compress failed: %v", err)
	}
	if !fh.hijacked {
		t.Fatal("Hijack was not delegated to the underlying writer")
	}
}

var (
	_ http.Flusher  = (*gzipWriter)(nil) // gzipWriter must remain a Flusher
	_ http.Hijacker = (*gzipWriter)(nil) // and a Hijacker (WebSocket upgrades)
)

// TestCompressErrorResponseThroughRouter is the empty-error-body regression:
// a handler error under Compress must reach the client intact (uncompressed,
// no Content-Encoding) when the router's error handler writes it.
func TestCompressErrorResponseThroughRouter(t *testing.T) {
	r := routing.New()
	r.Use(Compress())
	r.Get("/", func(c *onihttp.Context) error {
		return onihttp.NewHTTPError(http.StatusBadRequest, "bad thing")
	})
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rr.Code)
	}
	if ce := rr.Header().Get("Content-Encoding"); ce != "" {
		t.Fatalf("Content-Encoding = %q, want none for the error response", ce)
	}
	if !strings.Contains(rr.Body.String(), "bad thing") {
		t.Fatalf("body = %q, want the error message", rr.Body.String())
	}
}
