package http

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"strconv"
	"strings"
)

// maxBodyBytes caps how much of a request body Bind/BodyBytes will read into
// memory, guarding against memory-exhaustion via oversized payloads.
const maxBodyBytes = 32 << 20 // 32 MB

// paramEntry is one URL path parameter. Params are stored as a small slice
// rather than a map so the router can fill them into a pooled, reused backing
// array with zero per-request allocation (a route rarely has more than a few
// params, so linear lookup is faster than hashing anyway).
type paramEntry struct {
	key   string
	value string
}

// Request wraps *http.Request with additional helpers.
type Request struct {
	*http.Request
	params []paramEntry
}

func newRequest(r *http.Request, params map[string]string) *Request {
	req := &Request{Request: r}
	for k, v := range params {
		req.params = append(req.params, paramEntry{k, v})
	}
	return req
}

// Param returns a path parameter value (e.g. for route "/users/:id", Param("id")).
func (r *Request) Param(name string) string {
	for i := range r.params {
		if r.params[i].key == name {
			return r.params[i].value
		}
	}
	return ""
}

// Params returns all path parameters as a map (allocates; prefer Param for hot paths).
func (r *Request) Params() map[string]string {
	out := make(map[string]string, len(r.params))
	for i := range r.params {
		out[r.params[i].key] = r.params[i].value
	}
	return out
}

// IP returns the client IP address.
//
// X-Forwarded-For is only honored when the direct peer (RemoteAddr) is a
// configured trusted proxy — see SetTrustedProxies. By default no proxies are
// trusted, so the header is ignored and the direct peer address is returned.
// The header is walked right to left and the first hop that is not a trusted
// proxy is the client: entries left of it are client-controlled and could be
// spoofed to bypass IP-based rate limiting or forge audit logs.
func (r *Request) IP() string {
	ip := r.remoteIP()
	if !r.trustsPeer(ip) {
		return ip
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		if hop := strings.TrimSpace(hops[i]); hop != "" {
			ip = hop
			if !r.trustsPeer(ip) {
				return ip
			}
		}
	}
	return ip // every hop is trusted: the leftmost is the origin
}

// trustsPeer reports whether the direct peer is a configured trusted proxy,
// meaning its forwarding headers (X-Forwarded-*) may be believed.
func (r *Request) trustsPeer(peer string) bool {
	cfg := trustedProxyConfig.Load()
	return cfg != nil && (cfg.trustAll || ipInNets(peer, cfg.nets))
}

// remoteIP returns the direct peer IP from RemoteAddr (host portion only).
func (r *Request) remoteIP() string {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}

// Bind decodes the request body based on the Content-Type header.
// Supports application/json, application/xml, application/x-www-form-urlencoded, multipart/form-data.
func (r *Request) Bind(dest any) error {
	ct := r.Header.Get("Content-Type")
	switch {
	case strings.Contains(ct, "application/json"):
		return r.bindJSON(dest)
	case strings.Contains(ct, "application/xml"), strings.Contains(ct, "text/xml"):
		return r.bindXML(dest)
	case strings.Contains(ct, "application/x-www-form-urlencoded"),
		strings.Contains(ct, "multipart/form-data"):
		return r.bindForm(dest)
	default:
		return r.bindJSON(dest)
	}
}

func (r *Request) bindJSON(dest any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
	if err != nil {
		return fmt.Errorf("request: reading body: %w", err)
	}
	if len(body) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, dest); err != nil {
		return fmt.Errorf("request: JSON decode: %w", err)
	}
	return nil
}

func (r *Request) bindXML(dest any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
	if err != nil {
		return fmt.Errorf("request: reading body: %w", err)
	}
	if err := xml.Unmarshal(body, dest); err != nil {
		return fmt.Errorf("request: XML decode: %w", err)
	}
	return nil
}

// bindForm maps url-encoded / multipart form fields onto dest using `form`
// struct tags (falling back to the lowercased field name). Supported field
// kinds: string, bool, all int/uint/float widths, and slices of those.
func (r *Request) bindForm(dest any) error {
	// Cap the whole body: ParseMultipartForm's limit only bounds memory, file
	// parts beyond it spill to temp disk.
	r.Body = http.MaxBytesReader(nil, r.Body, maxBodyBytes)
	if err := r.ParseMultipartForm(maxBodyBytes); err != nil {
		if errors.As(err, new(*http.MaxBytesError)) {
			return NewHTTPError(http.StatusRequestEntityTooLarge, "request body too large")
		}
		// Not multipart, or no file parts — fall back to plain form parsing.
		if err2 := r.ParseForm(); err2 != nil {
			return fmt.Errorf("request: parse form: %w", err2)
		}
	}

	rv := reflect.ValueOf(dest)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return fmt.Errorf("request: bind form: dest must be a non-nil pointer to struct")
	}
	rv = rv.Elem()
	if rv.Kind() != reflect.Struct {
		return fmt.Errorf("request: bind form: dest must point to a struct, got %s", rv.Kind())
	}
	rt := rv.Type()

	for i := 0; i < rt.NumField(); i++ {
		field := rt.Field(i)
		if !field.IsExported() {
			continue
		}
		name := field.Tag.Get("form")
		if name == "" {
			name = strings.ToLower(field.Name)
		}
		if name == "-" {
			continue
		}
		values, ok := r.Form[name]
		if !ok || len(values) == 0 {
			continue
		}
		if err := setFormField(rv.Field(i), values); err != nil {
			return fmt.Errorf("request: bind form field %q: %w", name, err)
		}
	}
	return nil
}

func setFormField(fv reflect.Value, values []string) error {
	if fv.Kind() == reflect.Slice {
		slice := reflect.MakeSlice(fv.Type(), len(values), len(values))
		for i, v := range values {
			if err := setScalar(slice.Index(i), v); err != nil {
				return err
			}
		}
		fv.Set(slice)
		return nil
	}
	return setScalar(fv, values[0])
}

func setScalar(fv reflect.Value, v string) error {
	switch fv.Kind() {
	case reflect.String:
		fv.SetString(v)
	case reflect.Bool:
		b, err := strconv.ParseBool(v)
		if err != nil {
			return err
		}
		fv.SetBool(b)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return err
		}
		fv.SetInt(n)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			return err
		}
		fv.SetUint(n)
	case reflect.Float32, reflect.Float64:
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return err
		}
		fv.SetFloat(f)
	default:
		return fmt.Errorf("unsupported field kind %s", fv.Kind())
	}
	return nil
}

// BodyBytes reads and returns the request body as raw bytes. The body is
// restored afterward so a later Bind (or re-read) still sees the full payload.
func (r *Request) BodyBytes() ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	return b, nil
}

// IsSecure reports whether the request was made over HTTPS.
//
// The X-Forwarded-Proto header is only believed when the direct peer is a
// configured trusted proxy (see SetTrustedProxies); otherwise a client could
// spoof the scheme, influencing secure-cookie or HTTPS-redirect decisions.
func (r *Request) IsSecure() bool {
	if r.TLS != nil {
		return true
	}
	if r.trustsPeer(r.remoteIP()) {
		return strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	}
	return false
}

// WantsJSON reports whether the client prefers a JSON response (via Accept
// header). An explicit text/html preference wins over a wildcard */*, so
// browsers (which send "*/*") are not treated as JSON clients.
func (r *Request) WantsJSON() bool {
	accept := r.Header.Get("Accept")
	if strings.Contains(accept, "application/json") {
		return true
	}
	if strings.Contains(accept, "text/html") {
		return false
	}
	return strings.Contains(accept, "*/*")
}

// BearerToken extracts the Bearer token from the Authorization header.
func (r *Request) BearerToken() string {
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimPrefix(auth, "Bearer ")
	}
	return ""
}
