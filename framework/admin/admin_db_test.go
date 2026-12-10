package admin

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

type adminPost struct {
	ID         int64      `db:"id,primaryKey,autoIncrement"`
	AuthorName string     // untagged: snake_case column
	Title      string     `db:"title"`
	Author     *struct{}  `db:"belongs_to:users,foreign_key:author_id"`
	Secret     string     `db:"-"`
	CreatedAt  time.Time  `db:"created_at"`
	DeletedAt  *time.Time `db:"deleted_at"`
}

func TestRegisterDerivesColumnsFromDBTags(t *testing.T) {
	p := New(nil)
	res := &Resource{Name: "Post", Model: &adminPost{}}
	p.Register(res)
	if want := []string{"id", "author_name", "title", "created_at", "deleted_at"}; !slices.Equal(res.Columns, want) {
		t.Errorf("Columns = %v, want %v", res.Columns, want)
	}
	if want := []string{"author_name", "title"}; !slices.Equal(res.Writable, want) {
		t.Errorf("Writable = %v, want %v", res.Writable, want)
	}
	if !res.softDelete {
		t.Error("model with deleted_at column not detected as soft-deletable")
	}
}

// List and edit must use row-scanning queries (not single-column Scan) and
// honor soft deletes. The dead DB logs the SQL before failing; a load failure
// is a 500, not a misleading 404.
// shortcut: no in-process driver is reachable from this package, so the
// successful scan path is covered only in the database package's map tests.
func TestListAndEditQueriesSoftDeleteScoped(t *testing.T) {
	p, logBuf := newDeadDBPanel(t)
	p.Register(&Resource{Name: "Post", Model: &adminPost{}})
	h := p.Handler()

	for _, path := range []string{"/admin/posts", "/admin/posts/5"} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != http.StatusInternalServerError {
			t.Errorf("%s: got %d, want 500 from dead DB", path, rr.Code)
		}
	}
	log := logBuf.String()
	for _, want := range []string{
		"SELECT * FROM `posts` WHERE `deleted_at` IS NULL LIMIT 25",
		"SELECT * FROM `posts` WHERE `deleted_at` IS NULL AND ((id = ?)) LIMIT 1",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("missing query %q in log:\n%s", want, log)
		}
	}
}

func TestTextifyConvertsMySQLByteColumns(t *testing.T) {
	row := map[string]any{"title": []byte("hello"), "id": int64(1), "note": nil}
	textify(row)
	if row["title"] != "hello" || row["id"] != int64(1) || row["note"] != nil {
		t.Errorf("textify = %#v", row)
	}
}
