package middleware

import (
	"bufio"
	"compress/gzip"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"

	onihttp "github.com/onipixel/oniworks/framework/http"
)

// Compress returns gzip compression middleware. It only compresses responses
// when the client advertises "gzip" in Accept-Encoding AND the response is a
// compressible type (text/JSON/XML/JS) with content — already-encoded bodies,
// images, and empty 204/304 responses are passed through untouched. When the
// handler never sets a Content-Type, the first written chunk is sniffed with
// http.DetectContentType and the header is set from the UNCOMPRESSED bytes
// (otherwise net/http would sniff the gzipped bytes and mislabel the response
// as application/x-gzip). The optional level (gzip.BestSpeed …
// gzip.BestCompression) is honored.
func Compress(level ...int) onihttp.MiddlewareFunc {
	lvl := gzip.DefaultCompression
	if len(level) > 0 {
		lvl = level[0]
	}
	// One pool per Compress instance so the configured level is actually used.
	pool := &sync.Pool{
		New: func() any {
			w, _ := gzip.NewWriterLevel(io.Discard, lvl)
			return w
		},
	}

	return func(next onihttp.HandlerFunc) onihttp.HandlerFunc {
		return func(c *onihttp.Context) error {
			// Vary must be set even for clients that did NOT send gzip:
			// otherwise a shared cache could store the identity response and
			// serve it to gzip clients (or vice versa) — cache poisoning.
			c.Response.Header().Add("Vary", "Accept-Encoding")

			if !strings.Contains(c.Request.Header.Get("Accept-Encoding"), "gzip") {
				return next(c)
			}

			orig := c.Response.Unwrap()
			gw := &gzipWriter{ResponseWriter: orig, pool: pool, status: http.StatusOK}
			c.Response.Wrap(gw)
			defer func() {
				gw.close()
				// Nothing written (e.g. the handler returned an error): give
				// the error handler the original writer, otherwise its body
				// goes into a gzip stream that is never flushed.
				if !c.Response.Committed() {
					c.Response.Wrap(orig)
				}
			}()

			return next(c)
		}
	}
}

// gzipWriter decides at first write whether to gzip the body, based on the
// response status and Content-Type, so Content-Encoding is never advertised for
// a body that isn't actually gzipped. When the handler writes a body without
// setting Content-Type, sending the header downstream is deferred until the
// first Write so the type can be sniffed from the uncompressed bytes.
type gzipWriter struct {
	http.ResponseWriter
	pool        *sync.Pool
	gz          *gzip.Writer
	status      int
	compress    bool
	wroteHeader bool // the handler fixed the status code
	headerSent  bool // the status line was sent to the underlying writer
}

var (
	_ http.Flusher  = (*gzipWriter)(nil)
	_ http.Hijacker = (*gzipWriter)(nil)
)

func (g *gzipWriter) WriteHeader(code int) {
	if g.wroteHeader {
		return
	}
	g.wroteHeader = true
	g.status = code
	// No Content-Type yet on a response that may carry a body: defer the
	// status line until the first Write so we can sniff the type.
	if g.Header().Get("Content-Type") == "" && bodyAllowedForStatus(code) {
		return
	}
	g.sendHeader(nil)
}

func (g *gzipWriter) Write(b []byte) (int, error) {
	if !g.wroteHeader {
		g.wroteHeader = true
		g.status = http.StatusOK
	}
	g.sendHeader(b)
	if g.compress {
		return g.gz.Write(b)
	}
	return g.ResponseWriter.Write(b)
}

// sendHeader (idempotent) sniffs a missing Content-Type from firstChunk,
// decides on compression, and writes the status line downstream.
func (g *gzipWriter) sendHeader(firstChunk []byte) {
	if g.headerSent {
		return
	}
	g.headerSent = true

	h := g.Header()
	if h.Get("Content-Type") == "" && len(firstChunk) > 0 {
		h.Set("Content-Type", http.DetectContentType(firstChunk))
	}
	g.decide(g.status)
	g.ResponseWriter.WriteHeader(g.status)
}

// decide chooses whether to compress and, if so, sets the headers and acquires
// a gzip.Writer. Called once, just before the status line is written.
func (g *gzipWriter) decide(code int) {
	h := g.ResponseWriter.Header()
	alreadyEncoded := h.Get("Content-Encoding") != ""
	if !bodyAllowedForStatus(code) || alreadyEncoded || !shouldCompress(h.Get("Content-Type")) {
		g.compress = false
		return
	}

	g.compress = true
	h.Set("Content-Encoding", "gzip")
	h.Del("Content-Length") // length changes after compression
	gz := g.pool.Get().(*gzip.Writer)
	gz.Reset(g.ResponseWriter)
	g.gz = gz
}

// Flush sends any deferred header, flushes buffered gzip data, then the
// underlying writer.
func (g *gzipWriter) Flush() {
	if g.wroteHeader && !g.headerSent {
		g.sendHeader(nil)
	}
	if g.gz != nil {
		_ = g.gz.Flush()
	}
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack delegates to the underlying writer so connection upgrades (e.g.
// WebSocket) keep working under a global Compress(). The gzip writer is never
// engaged for hijacked connections: a handler hijacks before writing a body.
func (g *gzipWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := g.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, fmt.Errorf("compress: underlying writer does not implement http.Hijacker")
}

func (g *gzipWriter) close() {
	// A handler that set a status but never wrote a body leaves the header
	// deferred — send it now (nothing to sniff; the body is empty).
	if g.wroteHeader && !g.headerSent {
		g.sendHeader(nil)
	}
	if g.gz != nil {
		_ = g.gz.Close()
		g.pool.Put(g.gz)
		g.gz = nil
	}
}

// bodyAllowedForStatus reports whether the status code permits a body.
func bodyAllowedForStatus(code int) bool {
	return code != http.StatusNoContent && code != http.StatusNotModified
}

// shouldCompress reports whether a Content-Type is worth gzipping. An empty
// type returns false: by the time decide runs, any body-carrying response has
// had its type sniffed, so an empty type means there is no body to compress.
func shouldCompress(ct string) bool {
	for _, prefix := range []string{"text/", "application/json", "application/xml", "application/javascript"} {
		if strings.HasPrefix(ct, prefix) {
			return true
		}
	}
	return false
}
