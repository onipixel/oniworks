// Package admin provides Oni Admin — an auto-generated CRUD management panel.
// Resources are registered with their model type and the panel generates
// list, create, edit, and delete routes automatically.
package admin

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/onipixel/oniworks/framework/database"
)

// Resource describes a model that the admin panel should expose.
type Resource struct {
	// Name is the human-readable resource name (e.g. "User").
	Name string
	// Slug is the URL segment (e.g. "users"). Defaults to lowercase Name + "s".
	Slug string
	// Model is a pointer to the model struct (for reflection).
	Model any
	// Columns lists which fields to show in the list view. Empty = all exported.
	Columns []string
	// Searchable is the column name to use for search (default: first string col).
	Searchable string
	// PerPage controls pagination (default: 25).
	PerPage int
	// Writable lists the columns that may be set from form input on create and
	// edit. Empty = all Columns except the primary key ("id"). The primary key
	// is never written from form input regardless of this list — on edit the
	// record is addressed by the URL id only.
	Writable []string

	// softDelete is set by Register when Model has a deleted_at column: reads
	// then skip trashed rows and Delete stamps deleted_at instead of removing.
	softDelete bool
}

// Authorizer decides whether a request may access the admin panel. It runs
// before every admin route (HTML and JSON API). Return true to allow.
type Authorizer func(r *http.Request) bool

// Panel is the Oni Admin panel.
type Panel struct {
	db        *database.DB
	resources []*Resource
	prefix    string // URL prefix, e.g. "/admin"
	title     string
	tmpl      map[string]*template.Template
	authorize Authorizer
}

// New creates an Admin panel bound to the given DB.
//
// The panel exposes full read/write/delete access to every registered table,
// so it MUST be protected by an Authorizer (see WithAuth). If none is
// configured the panel fails closed: every route returns 403 until WithAuth is
// provided. This prevents an unauthenticated admin panel from ever shipping by
// accident.
func New(db *database.DB, opts ...Option) *Panel {
	p := &Panel{
		db:     db,
		prefix: "/admin",
		title:  "Oni Admin",
	}
	for _, o := range opts {
		o(p)
	}
	p.tmpl = buildTemplates()
	return p
}

// ─────────────────────────── CSRF protection ──────────────────────
//
// Per-session double-submit token: a random 32-byte token is stored in an
// HttpOnly, SameSite=Lax cookie set when the panel renders a page, and the
// same token is embedded as a hidden input in every form. A state-changing
// POST must present both, and they must match (constant-time compare). A
// cross-origin attacker can neither read the cookie nor the served form, so
// forged POSTs are rejected with 403.

const (
	csrfCookieName = "oni_admin_csrf"
	csrfFieldName  = "_csrf"
)

// randomToken returns a 32-byte hex-encoded random token used as the
// per-session CSRF secret.
func randomToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failure is catastrophic; without a token every POST is
		// rejected (fail closed), which is the safe outcome here.
		return ""
	}
	return hex.EncodeToString(b)
}

// validTokenFormat reports whether s looks like a token randomToken produced.
func validTokenFormat(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// csrfCookiePath scopes the CSRF cookie to the panel prefix.
func (p *Panel) csrfCookiePath() string {
	if p.prefix == "" {
		return "/"
	}
	return p.prefix
}

// ensureCSRF returns the request's session CSRF token, generating a fresh one
// and setting the cookie when the request doesn't carry a valid token yet.
// Called on GET page renders so every served form embeds a matching token.
func (p *Panel) ensureCSRF(w http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie(csrfCookieName); err == nil && validTokenFormat(c.Value) {
		return c.Value
	}
	token := randomToken()
	if token == "" {
		return ""
	}
	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookieName,
		Value:    token,
		Path:     p.csrfCookiePath(),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil,
	})
	return token
}

// checkCSRF validates a state-changing POST. The submitted form token must
// match the session cookie (constant-time), and — as defense in depth — any
// browser-supplied Origin/Referer/Sec-Fetch-Site must not be cross-site.
// Returns true when the request may proceed.
func (p *Panel) checkCSRF(r *http.Request) bool {
	c, err := r.Cookie(csrfCookieName)
	if err != nil || !validTokenFormat(c.Value) {
		return false
	}
	got := r.FormValue(csrfFieldName)
	if subtle.ConstantTimeCompare([]byte(got), []byte(c.Value)) != 1 {
		return false
	}
	// Defense in depth: if the browser sent an Origin/Referer, it must be
	// same-host. Sec-Fetch-Site (when present) must not be cross-site.
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs == "cross-site" {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		if !sameHost(origin, r.Host) {
			return false
		}
	} else if referer := r.Header.Get("Referer"); referer != "" {
		if !sameHost(referer, r.Host) {
			return false
		}
	}
	return true
}

// sameHost reports whether rawURL's host matches host.
func sameHost(rawURL, host string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return u.Host == host
}

// Option configures the panel.
type Option func(*Panel)

// WithAuth sets the authorizer that guards every admin route. Without it the
// panel denies all requests.
//
//	admin.New(db, admin.WithAuth(func(r *http.Request) bool {
//	    return guard.IsAdmin(r) // your auth check
//	}))
func WithAuth(fn Authorizer) Option {
	return func(p *Panel) { p.authorize = fn }
}

// guard wraps an admin handler with the authorizer check. If no authorizer is
// configured, or it rejects the request, the handler responds 403 and the data
// handler never runs.
func (p *Panel) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p.authorize == nil {
			http.Error(w, "Oni Admin: access denied — no authorizer configured. "+
				"Protect the panel with admin.WithAuth(...).", http.StatusForbidden)
			return
		}
		if !p.authorize(r) {
			http.Error(w, "Oni Admin: forbidden", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// WithPrefix sets the URL prefix (default: "/admin").
func WithPrefix(prefix string) Option {
	return func(p *Panel) { p.prefix = strings.TrimRight(prefix, "/") }
}

// WithTitle sets the panel title.
func WithTitle(title string) Option {
	return func(p *Panel) { p.title = title }
}

// Register adds a model resource to the admin panel.
func (p *Panel) Register(r *Resource) {
	if r.Slug == "" {
		r.Slug = strings.ToLower(r.Name) + "s"
	}
	if r.PerPage <= 0 {
		r.PerPage = 25
	}
	if r.Model != nil {
		r.softDelete = slices.Contains(database.Columns(r.Model), "deleted_at")
	}
	if len(r.Columns) == 0 {
		r.Columns = database.Columns(r.Model)
	}
	if len(r.Writable) == 0 {
		for _, c := range r.Columns {
			switch c {
			case "id", "created_at", "updated_at", "deleted_at":
			default:
				r.Writable = append(r.Writable, c)
			}
		}
	}
	p.resources = append(p.resources, r)
}

// Handler returns an http.Handler for the admin panel.
// Mount it on your router at the panel prefix.
func (p *Panel) Handler() http.Handler {
	mux := http.NewServeMux()

	// Dashboard
	mux.HandleFunc(p.prefix+"/", p.guard(p.handleDashboard))

	for _, r := range p.resources {
		r := r
		slug := r.Slug

		// List
		mux.HandleFunc(p.prefix+"/"+slug, p.guard(func(w http.ResponseWriter, req *http.Request) {
			p.handleList(w, req, r)
		}))
		// Create form
		mux.HandleFunc(p.prefix+"/"+slug+"/new", p.guard(func(w http.ResponseWriter, req *http.Request) {
			p.handleNew(w, req, r)
		}))
		// Edit / Delete
		mux.HandleFunc(p.prefix+"/"+slug+"/", p.guard(func(w http.ResponseWriter, req *http.Request) {
			p.handleEdit(w, req, r)
		}))
	}

	return mux
}

// ─────────────────────────── Handlers ─────────────────────────────

func (p *Panel) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != p.prefix+"/" && r.URL.Path != p.prefix {
		http.NotFound(w, r)
		return
	}
	p.render(w, "dashboard.html", map[string]any{
		"Title":     p.title,
		"Resources": p.resources,
	})
}

func (p *Panel) handleList(w http.ResponseWriter, r *http.Request, res *Resource) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	search := r.URL.Query().Get("q")

	// applyFilter adds the search condition. res.Searchable is validated
	// against the resource's known columns (allow-list) and quoted; the
	// user-supplied search term stays a bound parameter, so neither piece can
	// inject SQL. LOWER(col) LIKE LOWER(?) is used instead of ILIKE so the
	// query is portable across Postgres and MySQL.
	applyFilter := func(qb *database.Builder) *database.Builder {
		if search != "" && res.Searchable != "" && res.hasColumn(res.Searchable) {
			qb = qb.Where("LOWER("+p.db.QuoteIdentifier(res.Searchable)+") LIKE LOWER(?)", "%"+search+"%")
		}
		return qb
	}

	// The total must honor the same search filter as the page query, or the
	// pagination math is wrong whenever a search is active.
	total, err := applyFilter(p.table(res)).Count()
	if err != nil {
		slog.Error("oni admin: count query failed", "resource", res.Slug, "error", err)
	}

	qb := applyFilter(p.table(res)).Limit(res.PerPage).Offset((page - 1) * res.PerPage)

	var rows []map[string]any
	if err := qb.All(&rows); err != nil {
		p.serverError(w, r, "list query failed", res.Slug, err)
		return
	}
	textify(rows...)

	p.render(w, "list.html", map[string]any{
		"Title":    p.title,
		"Resource": res,
		"Rows":     rows,
		"Total":    total,
		"Page":     page,
		"PerPage":  res.PerPage,
		"Search":   search,
		"Prefix":   p.prefix,
	})
}

func (p *Panel) handleNew(w http.ResponseWriter, req *http.Request, res *Resource) {
	if req.Method == http.MethodPost {
		_ = req.ParseForm()
		if !p.checkCSRF(req) {
			http.Error(w, "Oni Admin: CSRF check failed", http.StatusForbidden)
			return
		}
		row := formRow(res, req.FormValue)
		if len(row) == 0 {
			http.Error(w, "no writable columns", http.StatusBadRequest)
			return
		}
		if err := p.db.Table(res.Slug).InsertMap(row); err != nil {
			p.serverError(w, req, "insert failed", res.Slug, err)
			return
		}
		http.Redirect(w, req, p.prefix+"/"+res.Slug, http.StatusFound)
		return
	}
	p.render(w, "form.html", map[string]any{
		"Title":     p.title,
		"Resource":  res,
		"Row":       nil,
		"CSRFToken": p.ensureCSRF(w, req),
	})
}

func (p *Panel) handleEdit(w http.ResponseWriter, req *http.Request, res *Resource) {
	// Extract ID from URL
	parts := strings.Split(strings.TrimPrefix(req.URL.Path, p.prefix+"/"+res.Slug+"/"), "/")
	id := parts[0]
	if id == "" {
		http.NotFound(w, req)
		return
	}

	if req.Method == http.MethodPost {
		_ = req.ParseForm()
		if !p.checkCSRF(req) {
			http.Error(w, "Oni Admin: CSRF check failed", http.StatusForbidden)
			return
		}
		action := req.FormValue("_method")
		if action == "DELETE" {
			if err := p.table(res).Where("id = ?", id).Delete(); err != nil {
				p.serverError(w, req, "delete failed", res.Slug, err)
				return
			}
			http.Redirect(w, req, p.prefix+"/"+res.Slug, http.StatusFound)
			return
		}
		// The record is addressed by the URL id only; formRow never includes
		// the primary key, so form input cannot re-point the update at another
		// row or overwrite the key (mass-assignment protection).
		row := formRow(res, req.FormValue)
		if len(row) == 0 {
			http.Error(w, "no writable columns", http.StatusBadRequest)
			return
		}
		if err := p.table(res).Where("id = ?", id).Update(database.Map(row)); err != nil {
			p.serverError(w, req, "update failed", res.Slug, err)
			return
		}
		http.Redirect(w, req, p.prefix+"/"+res.Slug, http.StatusFound)
		return
	}

	var row map[string]any
	if err := p.table(res).Where("id = ?", id).First(&row); errors.Is(err, database.ErrNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	} else if err != nil {
		p.serverError(w, req, "load failed", res.Slug, err)
		return
	}
	textify(row)
	p.render(w, "form.html", map[string]any{
		"Title":     p.title,
		"Resource":  res,
		"Row":       row,
		"ID":        id,
		"CSRFToken": p.ensureCSRF(w, req),
	})
}

// formRow builds the column→value map written on create/edit, restricted to
// the resource's writable columns. The primary key is always excluded, even if
// it was (mis)listed in Writable.
func formRow(res *Resource, formValue func(string) string) map[string]any {
	row := make(map[string]any, len(res.Writable))
	for _, col := range res.Writable {
		if col == "id" {
			continue
		}
		row[col] = formValue(col)
	}
	return row
}

// serverError logs the real database error and responds with a generic message
// so internal details (DSNs, table structure, driver errors) never reach the
// browser.
func (p *Panel) serverError(w http.ResponseWriter, r *http.Request, msg, resource string, err error) {
	slog.Error("oni admin: "+msg, "resource", resource, "path", r.URL.Path, "error", err)
	http.Error(w, msg, http.StatusInternalServerError)
}

// ─────────────────────────── JSON API (optional) ──────────────────

// APIHandler returns a simple REST JSON API for all registered resources.
// Mount at a separate prefix for headless admin API access.
func (p *Panel) APIHandler() http.Handler {
	mux := http.NewServeMux()
	for _, r := range p.resources {
		r := r
		slug := r.Slug
		mux.HandleFunc("/"+slug, p.guard(func(w http.ResponseWriter, req *http.Request) {
			var rows []map[string]any
			if err := p.table(r).Limit(r.PerPage).All(&rows); err != nil {
				slog.Error("oni admin: api list failed", "resource", slug, "error", err)
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "internal error"})
				return
			}
			textify(rows...)
			writeJSON(w, http.StatusOK, rows)
		}))
	}
	return mux
}

// textify turns []byte values into strings for display: MySQL returns text
// columns as []byte in map scans (Postgres already returns string).
func textify(rows ...map[string]any) {
	for _, row := range rows {
		for k, v := range row {
			if b, ok := v.([]byte); ok {
				row[k] = string(b)
			}
		}
	}
}

// ─────────────────────────── Templates ────────────────────────────

func (p *Panel) render(w http.ResponseWriter, name string, data map[string]any) {
	// Every template gets the configured prefix and the resource list so nav
	// links respect WithPrefix instead of hardcoding "/admin".
	if _, ok := data["Prefix"]; !ok {
		data["Prefix"] = p.prefix
	}
	if _, ok := data["Resources"]; !ok {
		data["Resources"] = p.resources
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	t, ok := p.tmpl[name]
	if !ok {
		http.Error(w, fmt.Sprintf("template error: unknown template %q", name), http.StatusInternalServerError)
		return
	}
	if err := t.ExecuteTemplate(w, name, data); err != nil {
		http.Error(w, fmt.Sprintf("template error: %v", err), http.StatusInternalServerError)
	}
}

// buildTemplates parses each page into its own clone of the layout set. All
// pages define a block named "content", so parsing them into one shared set
// would make the last-parsed page's content block win for every render.
func buildTemplates() map[string]*template.Template {
	base := template.New("admin").Funcs(template.FuncMap{
		"json": func(v any) string {
			b, _ := json.MarshalIndent(v, "", "  ")
			return string(b)
		},
	})
	template.Must(base.New("layout.html").Parse(layoutTmpl))

	pages := map[string]string{
		"dashboard.html": dashboardTmpl,
		"list.html":      listTmpl,
		"form.html":      formTmpl,
	}
	out := make(map[string]*template.Template, len(pages))
	for name, src := range pages {
		c := template.Must(base.Clone())
		template.Must(c.New(name).Parse(src))
		out[name] = c
	}
	return out
}

// ─────────────────────────── Helpers ──────────────────────────────

// hasColumn reports whether name is one of the resource's registered columns.
func (r *Resource) hasColumn(name string) bool {
	for _, c := range r.Columns {
		if c == name {
			return true
		}
	}
	return false
}

// table starts a query on the resource's table, scoped to live rows when the
// model is soft-deletable.
func (p *Panel) table(res *Resource) *database.Builder {
	qb := p.db.Table(res.Slug)
	if res.softDelete {
		qb = qb.SoftDelete()
	}
	return qb
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// ─────────────────────────── HTML templates ───────────────────────

const layoutTmpl = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<style>
*{box-sizing:border-box;margin:0;padding:0}
body{font-family:system-ui,sans-serif;background:#f5f5f5;color:#333}
nav{background:#1a1a2e;color:#fff;padding:1rem 2rem;display:flex;gap:2rem;align-items:center}
nav a{color:#a0c4ff;text-decoration:none;font-weight:500}
nav a:hover{color:#fff}
.container{max-width:1200px;margin:2rem auto;padding:0 2rem}
table{width:100%;border-collapse:collapse;background:#fff;border-radius:8px;overflow:hidden;box-shadow:0 1px 3px rgba(0,0,0,.1)}
th,td{padding:.75rem 1rem;text-align:left;border-bottom:1px solid #e5e7eb}
th{background:#f9fafb;font-weight:600;font-size:.875rem;text-transform:uppercase;letter-spacing:.05em;color:#6b7280}
tr:hover td{background:#f9fafb}
.btn{display:inline-block;padding:.5rem 1rem;border-radius:6px;font-size:.875rem;font-weight:500;cursor:pointer;text-decoration:none;border:none}
.btn-primary{background:#4f46e5;color:#fff}.btn-primary:hover{background:#4338ca}
.btn-danger{background:#ef4444;color:#fff}.btn-danger:hover{background:#dc2626}
.btn-sm{padding:.25rem .75rem;font-size:.8rem}
.card{background:#fff;border-radius:8px;padding:1.5rem;box-shadow:0 1px 3px rgba(0,0,0,.1)}
input,select{padding:.5rem .75rem;border:1px solid #d1d5db;border-radius:6px;font-size:.9rem;width:100%}
.form-group{margin-bottom:1rem}
label{display:block;font-size:.875rem;font-weight:500;margin-bottom:.25rem;color:#374151}
.pagination{display:flex;gap:.5rem;margin-top:1rem}
.page-btn{padding:.375rem .75rem;border:1px solid #d1d5db;border-radius:4px;text-decoration:none;color:#374151;font-size:.875rem}
.page-btn.active{background:#4f46e5;color:#fff;border-color:#4f46e5}
</style>
</head>
<body>
<nav>
<a href="{{.Prefix}}/">{{.Title}}</a>
{{range .Resources}}<a href="{{$.Prefix}}/{{.Slug}}">{{.Name}}</a>{{end}}
</nav>
<div class="container">
{{block "content" .}}{{end}}
</div>
</body>
</html>`

const dashboardTmpl = `{{template "layout.html" .}}
{{define "content"}}
<h2 style="margin-bottom:1.5rem">Dashboard</h2>
<div style="display:grid;grid-template-columns:repeat(auto-fill,minmax(200px,1fr));gap:1rem">
{{range .Resources}}
<a href="{{$.Prefix}}/{{.Slug}}" style="text-decoration:none">
<div class="card" style="text-align:center;cursor:pointer">
<h3 style="color:#4f46e5;font-size:1.5rem">{{.Name}}</h3>
<p style="color:#6b7280;margin-top:.5rem">Manage</p>
</div></a>
{{end}}
</div>
{{end}}`

const listTmpl = `{{template "layout.html" .}}
{{define "content"}}
<div style="display:flex;justify-content:space-between;align-items:center;margin-bottom:1rem">
<h2>{{.Resource.Name}}</h2>
<a href="{{.Prefix}}/{{.Resource.Slug}}/new" class="btn btn-primary">+ New {{.Resource.Name}}</a>
</div>
<form method="GET" style="margin-bottom:1rem">
<input name="q" value="{{.Search}}" placeholder="Search..." style="width:300px">
</form>
<table>
<thead><tr>{{range .Resource.Columns}}<th>{{.}}</th>{{end}}<th>Actions</th></tr></thead>
<tbody>
{{range $row := .Rows}}
<tr>
{{range $.Resource.Columns}}<td>{{index $row .}}</td>{{end}}
<td><a href="{{$.Prefix}}/{{$.Resource.Slug}}/{{index $row "id"}}" class="btn btn-sm btn-primary">Edit</a></td>
</tr>
{{else}}<tr><td colspan="99" style="text-align:center;color:#9ca3af">No records found.</td></tr>
{{end}}
</tbody>
</table>
{{end}}`

const formTmpl = `{{template "layout.html" .}}
{{define "content"}}
<div style="max-width:600px">
<h2 style="margin-bottom:1.5rem">{{if .Row}}Edit{{else}}New{{end}} {{.Resource.Name}}</h2>
<div class="card">
<form method="POST">
<input type="hidden" name="_csrf" value="{{.CSRFToken}}">
{{if .Row}}<input type="hidden" name="_method" value="PUT">{{end}}
{{range .Resource.Columns}}
<div class="form-group">
<label>{{.}}</label>
<input name="{{.}}" value="{{if $.Row}}{{index $.Row .}}{{end}}">
</div>
{{end}}
<div style="display:flex;gap:1rem;margin-top:1rem">
<button type="submit" class="btn btn-primary">Save</button>
<a href="{{.Prefix}}/{{.Resource.Slug}}" class="btn" style="background:#e5e7eb">Cancel</a>
</div>
</form>
{{if .Row}}
<form method="POST" style="display:inline" onsubmit="return confirm('Delete?')">
<input type="hidden" name="_csrf" value="{{.CSRFToken}}">
<input type="hidden" name="_method" value="DELETE">
<button class="btn btn-danger btn-sm">Delete</button>
</form>
{{end}}
</div>
</div>
{{end}}`
