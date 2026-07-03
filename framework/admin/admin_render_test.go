package admin

import (
	"bytes"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// renderContent isolates a single template's "content" define block so the
// shared-name collision in the panel's template set (every *.html defines
// "content") does not interfere with per-template assertions.
func renderContent(t *testing.T, src string, data any) string {
	t.Helper()
	tmpl := template.New("x").Funcs(template.FuncMap{
		"seq": func(n int) []int { return make([]int, n) },
	})
	// Provide a trivial layout so {{template "layout.html" .}} just renders content.
	template.Must(tmpl.New("layout.html").Parse(`{{block "content" .}}{{end}}`))
	template.Must(tmpl.New("t").Parse(src))
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "t", data); err != nil {
		t.Fatalf("render: %v", err)
	}
	return buf.String()
}

// TestListTemplateRendersRowValues covers H1: the list view must render actual
// cell values, not blanks. Before the fix `{{index $ .}}` used the top-level
// page data instead of the current row, so every cell was empty.
func TestListTemplateRendersRowValues(t *testing.T) {
	res := &Resource{Name: "User", Slug: "users", Columns: []string{"id", "email"}}
	out := renderContent(t, listTmpl, map[string]any{
		"Title":    "Oni Admin",
		"Resource": res,
		"Rows": []map[string]any{
			{"id": int64(7), "email": "alice@example.com"},
		},
		"Prefix": "/admin",
	})
	if !strings.Contains(out, "alice@example.com") {
		t.Fatalf("rendered list is missing the row value; got:\n%s", out)
	}
	if !strings.Contains(out, ">7<") {
		t.Fatalf("rendered list is missing the id cell value; got:\n%s", out)
	}
	// Edit link must point at the row id, not the page data.
	if !strings.Contains(out, "/admin/users/7") {
		t.Fatalf("edit link does not use row id; got:\n%s", out)
	}
}

// TestDeleteFormNotNested covers H2: the delete <form> must not be nested inside
// the edit <form>. A nested form is dropped by HTML parsers, causing a Delete
// click to submit the edit form (Save) instead. We assert the delete form's
// closing tag appears such that the edit form is closed first, and that a
// DELETE form carries _method=DELETE independently.
func TestDeleteFormNotNested(t *testing.T) {
	res := &Resource{Name: "User", Slug: "users", Columns: []string{"email"}}
	out := renderContent(t, formTmpl, map[string]any{
		"Title":     "Oni Admin",
		"Resource":  res,
		"Row":       map[string]any{"email": "a@b.com"},
		"ID":        "1",
		"Prefix":    "/admin",
		"CSRFToken": "tok",
	})

	// There must be two independent forms.
	if strings.Count(out, "<form") != 2 {
		t.Fatalf("expected exactly two forms (edit + delete); got:\n%s", out)
	}
	// The DELETE form must carry _method=DELETE.
	if !strings.Contains(out, `name="_method" value="DELETE"`) {
		t.Fatalf("delete form missing _method=DELETE; got:\n%s", out)
	}

	// The delete form must NOT be nested: the edit form's </form> must appear
	// before the delete form's opening <form>.
	editClose := strings.Index(out, "</form>")
	deleteFormOpen := strings.Index(out, `name="_method" value="DELETE"`)
	// Find the <form> that opens the delete form (the second <form>).
	secondForm := strings.Index(out[editClose:], "<form")
	if secondForm < 0 {
		t.Fatalf("could not find second (delete) form; got:\n%s", out)
	}
	if editClose > deleteFormOpen {
		t.Fatalf("delete form appears nested inside edit form; got:\n%s", out)
	}
}

// TestCSRFRejectsPostWithoutToken covers H3: a state-changing POST without a
// valid CSRF token is rejected with 403.
func TestCSRFRejectsPostWithoutToken(t *testing.T) {
	p := New(nil, WithAuth(func(*http.Request) bool { return true }))
	p.Register(&Resource{Name: "User", Slug: "users", Columns: []string{"email"}})
	h := p.Handler()

	// POST to create with no _csrf token.
	form := url.Values{"email": {"x@y.com"}}
	req := httptest.NewRequest(http.MethodPost, "/admin/users/new", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("POST without CSRF token: got %d, want 403", rr.Code)
	}
}

// TestCSRFRejectsCrossOrigin covers H3: even with a matching cookie+form token,
// a cross-site Origin is rejected.
func TestCSRFRejectsCrossOrigin(t *testing.T) {
	p := New(nil, WithAuth(func(*http.Request) bool { return true }))
	p.Register(&Resource{Name: "User", Slug: "users", Columns: []string{"email"}})
	h := p.Handler()

	tok := randomToken()
	form := url.Values{"email": {"x@y.com"}, "_csrf": {tok}}
	req := httptest.NewRequest(http.MethodPost, "/admin/users/new", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: tok})
	req.Header.Set("Origin", "https://evil.example.com")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("cross-origin POST with token: got %d, want 403", rr.Code)
	}
}

// TestCheckCSRFAcceptsValidToken confirms the cookie+form double-submit check
// passes with a matching token and a same-host Origin.
func TestCheckCSRFAcceptsValidToken(t *testing.T) {
	p := New(nil)
	tok := randomToken()
	form := url.Values{"_csrf": {tok}}
	req := httptest.NewRequest(http.MethodPost, "/admin/users/new", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: tok})
	req.Header.Set("Origin", "http://example.com")
	req.Host = "example.com"
	_ = req.ParseForm()
	if !p.checkCSRF(req) {
		t.Fatal("valid same-origin cookie+form token should pass CSRF check")
	}
}

// TestCheckCSRFRejectsCookieFormMismatch confirms a form token that does not
// match the cookie is rejected (double-submit enforcement).
func TestCheckCSRFRejectsCookieFormMismatch(t *testing.T) {
	p := New(nil)
	form := url.Values{"_csrf": {randomToken()}}
	req := httptest.NewRequest(http.MethodPost, "/admin/users/new", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: randomToken()})
	_ = req.ParseForm()
	if p.checkCSRF(req) {
		t.Fatal("mismatched cookie/form tokens must fail CSRF check")
	}
}
