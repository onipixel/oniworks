package admin

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/onipixel/oniworks/framework/database"
)

// newDeadDBPanel returns a panel bound to a DB whose server does not exist.
// sql.Open is lazy, so the handle is valid; every query is logged (via the
// DB's query logger) BEFORE the connection attempt fails, which lets tests
// assert the exact SQL the panel generates without a live database.
func newDeadDBPanel(t *testing.T, opts ...Option) (*Panel, *bytes.Buffer) {
	t.Helper()
	db, err := database.Open(database.Config{
		Driver: database.DriverMySQL,
		Host:   "127.0.0.1",
		Port:   9, // discard port — nothing listens here
		Name:   "oni_admin_test",
		User:   "u",
	})
	if err != nil {
		t.Fatalf("open dead db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	logBuf := &bytes.Buffer{}
	db.WithLogger(slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))

	opts = append([]Option{WithAuth(func(*http.Request) bool { return true })}, opts...)
	return New(db, opts...), logBuf
}

func userResource() *Resource {
	return &Resource{
		Name:       "User",
		Slug:       "users",
		Columns:    []string{"id", "email"},
		Searchable: "email",
	}
}

func postForm(t *testing.T, h http.Handler, path string, form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

// ─────────────────────────── CSRF (item 1) ─────────────────────────

// TestCSRFTokenIssuedOnFormRender verifies GET form pages set a per-session
// HttpOnly SameSite=Lax cookie and embed the same token as a hidden input.
func TestCSRFTokenIssuedOnFormRender(t *testing.T) {
	p, _ := newDeadDBPanel(t)
	p.Register(userResource())

	rr := httptest.NewRecorder()
	p.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin/users/new", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET new form: got %d, want 200 (body: %s)", rr.Code, rr.Body.String())
	}

	var csrf *http.Cookie
	for _, c := range rr.Result().Cookies() {
		if c.Name == csrfCookieName {
			csrf = c
		}
	}
	if csrf == nil {
		t.Fatal("no CSRF cookie set on form render")
	}
	if !csrf.HttpOnly {
		t.Error("CSRF cookie must be HttpOnly")
	}
	if csrf.SameSite != http.SameSiteLaxMode {
		t.Errorf("CSRF cookie SameSite = %v, want Lax", csrf.SameSite)
	}
	if !validTokenFormat(csrf.Value) {
		t.Errorf("CSRF cookie value %q is not a 32-byte hex token", csrf.Value)
	}
	want := `name="_csrf" value="` + csrf.Value + `"`
	if !strings.Contains(rr.Body.String(), want) {
		t.Errorf("form body does not embed the cookie token as hidden input %q", want)
	}
}

// TestCSRFRejectsPOSTWithoutToken verifies plain POSTs — including
// _method=DELETE — are rejected with 403 before any database write.
func TestCSRFRejectsPOSTWithoutToken(t *testing.T) {
	p, logBuf := newDeadDBPanel(t)
	p.Register(userResource())
	h := p.Handler()

	rr := postForm(t, h, "/admin/users/new", url.Values{"email": {"evil@x.com"}})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("create without token: got %d, want 403", rr.Code)
	}

	rr = postForm(t, h, "/admin/users/5", url.Values{"_method": {"DELETE"}})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("delete without token: got %d, want 403", rr.Code)
	}

	log := logBuf.String()
	if strings.Contains(log, "INSERT") || strings.Contains(log, "DELETE") {
		t.Errorf("database was touched despite failed CSRF check:\n%s", log)
	}
}

// TestCSRFRejectsMismatchedToken verifies a valid-format token that doesn't
// match the cookie is rejected.
func TestCSRFRejectsMismatchedToken(t *testing.T) {
	p, _ := newDeadDBPanel(t)
	p.Register(userResource())

	cookieTok := strings.Repeat("ab", 32)
	formTok := strings.Repeat("cd", 32)
	rr := postForm(t, p.Handler(), "/admin/users/new",
		url.Values{"email": {"x@y.z"}, csrfFieldName: {formTok}},
		&http.Cookie{Name: csrfCookieName, Value: cookieTok})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("mismatched token: got %d, want 403", rr.Code)
	}
}

// TestCSRFAcceptsValidToken verifies a matching cookie+form token passes the
// CSRF check (the request then proceeds to the DB, which is dead → 500, not 403).
func TestCSRFAcceptsValidToken(t *testing.T) {
	p, logBuf := newDeadDBPanel(t)
	p.Register(userResource())

	tok := strings.Repeat("ef", 32)
	rr := postForm(t, p.Handler(), "/admin/users/new",
		url.Values{"email": {"ok@y.z"}, csrfFieldName: {tok}},
		&http.Cookie{Name: csrfCookieName, Value: tok})
	if rr.Code == http.StatusForbidden {
		t.Fatalf("valid token rejected with 403: %s", rr.Body.String())
	}
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("got %d, want 500 (dead DB after passing CSRF)", rr.Code)
	}
	if !strings.Contains(logBuf.String(), "INSERT INTO") {
		t.Errorf("insert was never attempted; CSRF check did not pass?\n%s", logBuf.String())
	}
}

// ─────────────────────── List rendering (item 2) ───────────────────

// TestListTemplateRendersCellValues is the regression test for the blank-cell
// bug: `{{index $ .}}` indexed the top-level data map instead of the row.
func TestListTemplateRendersCellValues(t *testing.T) {
	p := New(nil, WithAuth(func(*http.Request) bool { return true }))
	res := userResource()
	p.Register(res)

	rr := httptest.NewRecorder()
	p.render(rr, "list.html", map[string]any{
		"Title":    "T",
		"Resource": res,
		"Rows": []map[string]any{
			{"id": int64(7), "email": "alice@example.com"},
			{"id": int64(8), "email": "bob@example.com"},
		},
		"Total": 2, "Page": 1, "PerPage": 25, "Search": "",
	})
	body := rr.Body.String()
	for _, want := range []string{"<td>7</td>", "<td>alice@example.com</td>", "<td>8</td>", "<td>bob@example.com</td>"} {
		if !strings.Contains(body, want) {
			t.Errorf("list body missing cell %q\nbody:\n%s", want, body)
		}
	}
	// Edit link must use the row id, not a lookup on the data map.
	if !strings.Contains(body, `href="/admin/users/7"`) {
		t.Errorf("list body missing edit link for row id 7")
	}
}

// ─────────────────── Delete form structure (item 3) ────────────────

// TestFormTemplateDeleteFormIsSibling verifies the delete <form> is not nested
// inside the edit <form> — HTML drops nested form tags, which made the Delete
// button submit the edit form (a Save) instead of a DELETE.
func TestFormTemplateDeleteFormIsSibling(t *testing.T) {
	p := New(nil, WithAuth(func(*http.Request) bool { return true }))
	res := userResource()
	p.Register(res)

	rr := httptest.NewRecorder()
	p.render(rr, "form.html", map[string]any{
		"Title":     "T",
		"Resource":  res,
		"Row":       map[string]any{"id": int64(7), "email": "a@b.c"},
		"ID":        "7",
		"CSRFToken": strings.Repeat("ab", 32),
	})
	body := rr.Body.String()

	if got := strings.Count(body, "<form"); got != 2 {
		t.Fatalf("expected 2 forms (edit + delete), found %d\nbody:\n%s", got, body)
	}
	firstOpen := strings.Index(body, "<form")
	firstClose := strings.Index(body, "</form>")
	secondOpen := strings.Index(body[firstOpen+1:], "<form") + firstOpen + 1
	if secondOpen < firstClose {
		t.Fatalf("delete form opens at %d before edit form closes at %d — still nested", secondOpen, firstClose)
	}
	deleteInput := strings.Index(body, `name="_method" value="DELETE"`)
	if deleteInput == -1 {
		t.Fatal("delete form missing _method=DELETE input")
	}
	if deleteInput < firstClose {
		t.Errorf("_method=DELETE input at %d is inside the edit form (closes at %d)", deleteInput, firstClose)
	}
	// Both forms must carry the CSRF token.
	if got := strings.Count(body, `name="_csrf"`); got != 2 {
		t.Errorf("expected CSRF token in both forms, found %d occurrences", got)
	}
}

// ──────────────── Search / errors / mass-assignment (item 4) ───────

// TestListSearchUsesPortableLowerLike verifies the search filter uses
// LOWER(col) LIKE LOWER(?) (works on MySQL and Postgres) instead of the
// Postgres-only ILIKE, and that the COUNT query applies the same filter.
func TestListSearchUsesPortableLowerLike(t *testing.T) {
	p, logBuf := newDeadDBPanel(t)
	p.Register(userResource())

	rr := httptest.NewRecorder()
	p.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin/users?q=Ali", nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("got %d, want 500 from dead DB", rr.Code)
	}

	log := logBuf.String()
	if strings.Contains(log, "ILIKE") {
		t.Errorf("query still uses Postgres-only ILIKE:\n%s", log)
	}
	filter := "LOWER(`email`) LIKE LOWER(?)"
	var countHasFilter, selectHasFilter bool
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, "COUNT(*)") && strings.Contains(line, filter) {
			countHasFilter = true
		}
		if strings.Contains(line, "LIMIT") && strings.Contains(line, filter) {
			selectHasFilter = true
		}
	}
	if !selectHasFilter {
		t.Errorf("page query missing portable filter %q:\n%s", filter, log)
	}
	if !countHasFilter {
		t.Errorf("COUNT query does not apply the active search filter:\n%s", log)
	}
}

// TestDBErrorsNotEchoedToBrowser verifies raw database error strings never
// reach the response body — only a generic message.
func TestDBErrorsNotEchoedToBrowser(t *testing.T) {
	p, _ := newDeadDBPanel(t)
	p.Register(userResource())
	h := p.Handler()

	// List (GET, no CSRF needed)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin/users", nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("got %d, want 500", rr.Code)
	}
	assertNoDriverDetail(t, "list", rr.Body.String())

	// Create / update / delete (valid CSRF so the request reaches the DB)
	tok := strings.Repeat("ab", 32)
	cookie := &http.Cookie{Name: csrfCookieName, Value: tok}
	for name, req := range map[string]*httptest.ResponseRecorder{
		"insert": postForm(t, h, "/admin/users/new", url.Values{"email": {"x"}, csrfFieldName: {tok}}, cookie),
		"update": postForm(t, h, "/admin/users/5", url.Values{"email": {"x"}, csrfFieldName: {tok}}, cookie),
		"delete": postForm(t, h, "/admin/users/5", url.Values{"_method": {"DELETE"}, csrfFieldName: {tok}}, cookie),
	} {
		if req.Code != http.StatusInternalServerError {
			t.Errorf("%s: got %d, want 500", name, req.Code)
		}
		assertNoDriverDetail(t, name, req.Body.String())
	}
}

func assertNoDriverDetail(t *testing.T, op, body string) {
	t.Helper()
	for _, leak := range []string{"dial", "tcp", "127.0.0.1", "connect", "sql"} {
		if strings.Contains(strings.ToLower(body), leak) {
			t.Errorf("%s response echoes driver detail (%q): %s", op, leak, body)
		}
	}
}

// TestWritableDefaultsExcludeID verifies Register defaults Writable to all
// columns except the primary key.
func TestWritableDefaultsExcludeID(t *testing.T) {
	p := New(nil, WithAuth(func(*http.Request) bool { return true }))
	res := &Resource{Name: "User", Columns: []string{"id", "email", "name"}}
	p.Register(res)
	want := []string{"email", "name"}
	if len(res.Writable) != len(want) {
		t.Fatalf("Writable = %v, want %v", res.Writable, want)
	}
	for i, w := range want {
		if res.Writable[i] != w {
			t.Fatalf("Writable = %v, want %v", res.Writable, want)
		}
	}
}

// TestFormRowNeverIncludesPrimaryKey verifies the primary key is excluded from
// the written columns even when explicitly (mis)listed as writable.
func TestFormRowNeverIncludesPrimaryKey(t *testing.T) {
	res := &Resource{Name: "User", Columns: []string{"id", "email"}, Writable: []string{"id", "email"}}
	form := url.Values{"id": {"999"}, "email": {"a@b.c"}}
	row := formRow(res, form.Get)
	if _, ok := row["id"]; ok {
		t.Error("formRow must never include the primary key")
	}
	if row["email"] != "a@b.c" {
		t.Errorf("formRow lost writable column: %v", row)
	}
}

// TestEditNeverWritesPrimaryKeyFromForm exercises the full handler: an edit
// POST smuggling id=999 must produce an UPDATE whose SET clause does not touch
// the id column, and whose WHERE uses the URL id.
func TestEditNeverWritesPrimaryKeyFromForm(t *testing.T) {
	p, logBuf := newDeadDBPanel(t)
	p.Register(userResource())

	tok := strings.Repeat("ab", 32)
	postForm(t, p.Handler(), "/admin/users/5",
		url.Values{"id": {"999"}, "email": {"a@b.c"}, csrfFieldName: {tok}},
		&http.Cookie{Name: csrfCookieName, Value: tok})

	log := logBuf.String()
	updateLine := ""
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, "UPDATE") {
			updateLine = line
		}
	}
	if updateLine == "" {
		t.Fatalf("no UPDATE query logged:\n%s", log)
	}
	if regexp.MustCompile("SET.*`id` = \\?").MatchString(updateLine) {
		t.Errorf("UPDATE writes the primary key from form input: %s", updateLine)
	}
	if !strings.Contains(updateLine, "`email` = ?") {
		t.Errorf("UPDATE missing writable column: %s", updateLine)
	}
	if !strings.Contains(updateLine, "id = ?") {
		t.Errorf("UPDATE missing WHERE on URL id: %s", updateLine)
	}
}

// ───────────────────────── Prefix (item 5) ─────────────────────────

// TestWithPrefixTemplatesUseConfiguredPrefix verifies nav and dashboard links
// honor WithPrefix instead of hardcoding "/admin".
func TestWithPrefixTemplatesUseConfiguredPrefix(t *testing.T) {
	p := New(nil, WithPrefix("/panel"), WithAuth(func(*http.Request) bool { return true }))
	p.Register(userResource())

	rr := httptest.NewRecorder()
	p.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/panel/", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("dashboard: got %d, want 200 (body: %s)", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if !strings.Contains(body, `href="/panel/users"`) {
		t.Errorf("dashboard/nav links missing configured prefix:\n%s", body)
	}
	if strings.Contains(body, "/admin") {
		t.Errorf("templates still hardcode /admin:\n%s", body)
	}
}
