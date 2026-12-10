package database

import (
	"database/sql"
	"database/sql/driver"
	"testing"
	"time"
)

// ForceDelete on an OnlyTrashed builder must keep the trashed-only scope; a
// plain soft-delete builder's ForceDelete must reach trashed rows too.
func TestForceDeleteKeepsOnlyTrashedScope(t *testing.T) {
	db, f := newFakeDB(DriverPostgres)
	if err := db.Table("posts").SoftDelete().OnlyTrashed().WhereRaw("1=1").ForceDelete(); err != nil {
		t.Fatal(err)
	}
	if err := db.Table("posts").SoftDelete().Where("id = ?", 1).ForceDelete(); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`DELETE FROM "posts" WHERE "deleted_at" IS NOT NULL AND ((1=1))`,
		`DELETE FROM "posts" WHERE (id = $1)`,
	}
	for i, w := range want {
		if f.queries[i] != w {
			t.Errorf("query %d = %q, want %q", i, f.queries[i], w)
		}
	}
}

type nullModel struct {
	Name   sql.NullString `db:"name"`
	SeenAt sql.NullTime   `db:"seen_at"`
}

func TestScanSQLScannerFields(t *testing.T) {
	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	cols := []string{"name", "seen_at"}
	db, _ := newFakeDB(DriverPostgres,
		fakeResult{cols: cols, rows: [][]driver.Value{{"alice", ts}, {nil, nil}}},
		fakeResult{cols: cols, rows: [][]driver.Value{{nil, nil}}},
	)

	// Multi-row path (rowBinder).
	var rows []nullModel
	if err := db.Table("t").All(&rows); err != nil {
		t.Fatalf("All: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d rows", len(rows))
	}
	if rows[0].Name != (sql.NullString{String: "alice", Valid: true}) || !rows[0].SeenAt.Valid || !rows[0].SeenAt.Time.Equal(ts) {
		t.Errorf("non-null row = %+v", rows[0])
	}
	if rows[1].Name.Valid || rows[1].SeenAt.Valid {
		t.Errorf("null row = %+v, want Valid=false", rows[1])
	}

	// Single-row path: NULL must reach the Scanner and reset a stale value.
	one := nullModel{Name: sql.NullString{String: "stale", Valid: true}, SeenAt: sql.NullTime{Time: ts, Valid: true}}
	if err := db.Table("t").First(&one); err != nil {
		t.Fatalf("First: %v", err)
	}
	if one.Name.Valid || one.SeenAt.Valid {
		t.Errorf("First null row = %+v, want Valid=false", one)
	}
}

// Conditions the builder appends itself must constrain the whole OR filter.
func TestAppendedWheresBindToWholeOrFilter(t *testing.T) {
	db, f := newFakeDB(DriverPostgres)
	var rows []map[string]any
	if _, err := db.Table("posts").Where("a = ?", 1).OrWhere("b = ?", 2).CursorPaginate("id", int64(5), 2, &rows); err != nil {
		t.Fatal(err)
	}
	want := `SELECT * FROM "posts" WHERE ((a = $1) OR (b = $2)) AND ("id" > $3) ORDER BY "id" ASC LIMIT 3`
	if f.queries[0] != want {
		t.Errorf("query = %q, want %q", f.queries[0], want)
	}

	type post struct {
		ID    int64  `db:"id,primaryKey"`
		Title string `db:"title"`
	}
	if err := db.Table("posts").Where("a = ?", 1).OrWhere("b = ?", 2).Save(&post{ID: 7, Title: "x"}); err != nil {
		t.Fatal(err)
	}
	want = `UPDATE "posts" SET "title" = $1 WHERE ((a = $2) OR (b = $3)) AND (id = $4)`
	if f.queries[1] != want {
		t.Errorf("query = %q, want %q", f.queries[1], want)
	}
}

func TestBuildCountStripsOrderAndPaging(t *testing.T) {
	b := newTestBuilder(DriverPostgres, "posts")
	b.Where("a = ?", 1).OrderBy("id DESC").Limit(10).Offset(20)
	q, _ := b.buildCount()
	if want := `SELECT COUNT(*) FROM "posts" WHERE (a = ?)`; q != want {
		t.Errorf("count = %q, want %q", q, want)
	}
}
