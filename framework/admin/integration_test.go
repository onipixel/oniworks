package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/onipixel/oniworks/framework/database"
)

// Real-Postgres check of the admin read paths, gated on ONIWORKS_TEST_DSN.
// The list, edit and JSON API pages used a single-column Scan and failed on
// every real query; the unit tests could only see the SQL.

type itArticle struct {
	ID        int64      `db:"id,primaryKey,autoIncrement"`
	Title     string     `db:"title"`
	CreatedAt time.Time  `db:"created_at"`
	DeletedAt *time.Time `db:"deleted_at"`
}

func TestIntegrationAdminReadPaths(t *testing.T) {
	dsn := os.Getenv("ONIWORKS_TEST_DSN")
	if dsn == "" {
		t.Skip("ONIWORKS_TEST_DSN not set; skipping admin integration test")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(u.Port())
	pass, _ := u.User.Password()
	db, err := database.Open(database.Config{Driver: database.DriverPostgres, Host: u.Hostname(), Port: port,
		User: u.User.Username(), Password: pass, Name: strings.TrimPrefix(u.Path, "/"), SSLMode: "disable"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	exec := func(q string) {
		if _, err := db.SQLDB().Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`DROP TABLE IF EXISTS it_articles`)
	exec(`CREATE TABLE it_articles (id BIGSERIAL PRIMARY KEY, title TEXT NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT now(), deleted_at TIMESTAMPTZ)`)
	exec(`INSERT INTO it_articles (title) VALUES ('live one'), ('live two')`)
	exec(`INSERT INTO it_articles (title, deleted_at) VALUES ('trashed', now())`)
	t.Cleanup(func() { exec(`DROP TABLE IF EXISTS it_articles`) })

	p := New(db, WithAuth(func(*http.Request) bool { return true }))
	p.Register(&Resource{Name: "Article", Slug: "it_articles", Model: &itArticle{}})
	h := p.Handler()

	get := func(path string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		return rr
	}

	list := get("/admin/it_articles")
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), "live two") {
		t.Fatalf("list: %d\n%.300s", list.Code, list.Body.String())
	}
	if strings.Contains(list.Body.String(), "trashed") {
		t.Fatal("list shows a soft-deleted row")
	}

	edit := get("/admin/it_articles/1")
	if edit.Code != http.StatusOK || !strings.Contains(edit.Body.String(), "live one") {
		t.Fatalf("edit: %d\n%.300s", edit.Code, edit.Body.String())
	}
	if gone := get("/admin/it_articles/3"); gone.Code != http.StatusNotFound {
		t.Fatalf("edit of a soft-deleted row: %d, want 404", gone.Code)
	}

	rr := httptest.NewRecorder()
	p.APIHandler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/it_articles", nil))
	var rows []map[string]any
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &rows) != nil || len(rows) != 2 {
		t.Fatalf("api: %d %.300s", rr.Code, rr.Body.String())
	}
}
