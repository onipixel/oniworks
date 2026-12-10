package database

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"log/slog"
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

// Where* helpers must quote "table.col" as two identifiers (join-safe).
func TestWhereHelpersQuoteQualifiedColumns(t *testing.T) {
	db, _ := newFakeDB(DriverPostgres)
	q, _, err := db.Table("users").Join("posts ON posts.user_id = users.id").
		WhereIn("users.id", 1, 2).WhereNotIn("posts.id", 3).
		WhereNull("posts.deleted_at").WhereNotNull("users.email").ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	want := `SELECT * FROM "users" JOIN posts ON posts.user_id = users.id WHERE ("users"."id" IN ($1,$2)) AND ("posts"."id" NOT IN ($3)) AND ("posts"."deleted_at" IS NULL) AND ("users"."email" IS NOT NULL)`
	if q != want {
		t.Errorf("got  %q\nwant %q", q, want)
	}
	if _, _, err := db.Table("users").WhereNull("id; DROP TABLE users").ToSQL(); err == nil {
		t.Error("unsafe column must fail")
	}
}

type m2mTag struct {
	ID   int64  `db:"tag_pk,primaryKey"`
	Name string `db:"name"`
}

type m2mPost struct {
	ID   int64    `db:"id,primaryKey"`
	Tags []m2mTag `db:"many_to_many:tags,join_table:post_tags,join_key:post_id,ref_key:tag_id"`
}

func TestEagerLoadManyToManyGroupsByPivotKey(t *testing.T) {
	db, f := newFakeDB(DriverPostgres, fakeResult{
		cols: []string{"post_id", "tag_pk", "name"},
		rows: [][]driver.Value{{int64(1), int64(10), "go"}, {int64(1), int64(11), "db"}, {int64(2), int64(10), "go"}},
	})
	posts := []m2mPost{{ID: 1}, {ID: 2}}
	if err := db.Load(&posts, "Tags"); err != nil {
		t.Fatal(err)
	}
	want := `SELECT jt."post_id", r.* FROM "post_tags" jt JOIN "tags" r ON jt."tag_id" = r."tag_pk" WHERE jt."post_id" IN ($1, $2)`
	if f.queries[0] != want {
		t.Errorf("got  %q\nwant %q", f.queries[0], want)
	}
	if len(posts[0].Tags) != 2 || posts[0].Tags[1].Name != "db" || len(posts[1].Tags) != 1 || posts[1].Tags[0].ID != 10 {
		t.Errorf("tags not grouped by pivot key: %+v", posts)
	}
}

type findErrModel struct {
	ID int64 `db:"id"`
}

func (m *findErrModel) AfterFind(*DB) error { return errors.New("after find failed") }

func TestAfterFindErrorIsReturned(t *testing.T) {
	res := fakeResult{cols: []string{"id"}, rows: [][]driver.Value{{int64(1)}}}
	db, _ := newFakeDB(DriverPostgres, res, res)
	var one findErrModel
	if err := db.Table("t").First(&one); err == nil || err.Error() != "after find failed" {
		t.Errorf("First err = %v", err)
	}
	var all []findErrModel
	if err := db.Table("t").All(&all); err == nil || err.Error() != "after find failed" {
		t.Errorf("All err = %v", err)
	}
}

func TestTransactionKeepsLogLevel(t *testing.T) {
	db, _ := newFakeDB(DriverPostgres)
	db.SetLogLevel(slog.LevelDebug - 4)
	err := db.Transaction(func(tx *DB) error {
		if tx.logLevel != db.logLevel {
			t.Errorf("tx logLevel = %v", tx.logLevel)
		}
		return tx.Transaction(func(sp *DB) error {
			if sp.logLevel != db.logLevel {
				t.Errorf("savepoint logLevel = %v", sp.logLevel)
			}
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Inserts past the bind-parameter limit split into statements inside one tx.
func TestInsertMapsChunksUnderBindLimit(t *testing.T) {
	db, f := newFakeDB(DriverPostgres)
	per := maxBindParams / 4 // a, b, created_at, updated_at
	rows := make([]map[string]any, per+1)
	for i := range rows {
		rows[i] = map[string]any{"a": i, "b": i}
	}
	if err := db.Table("t").InsertMaps(rows); err != nil {
		t.Fatal(err)
	}
	if len(f.queries) != 4 || f.queries[0] != "BEGIN" || f.queries[3] != "COMMIT" {
		t.Fatalf("statements = %d, want BEGIN, 2 INSERTs, COMMIT", len(f.queries))
	}
	if len(f.args[1]) != per*4 || len(f.args[2]) != 4 {
		t.Errorf("chunk args = %d, %d", len(f.args[1]), len(f.args[2]))
	}

	// One chunk: a single statement, no transaction.
	db, f = newFakeDB(DriverPostgres)
	if err := db.Table("t").InsertMaps(rows[:2]); err != nil {
		t.Fatal(err)
	}
	if len(f.queries) != 1 {
		t.Errorf("small insert ran %d statements", len(f.queries))
	}
}

func TestEagerLoadChunksINList(t *testing.T) {
	db, f := newFakeDB(DriverPostgres)
	users := make([]collConvo, maxBindParams+1)
	for i := range users {
		users[i].ID = int64(i + 1)
	}
	if err := db.Load(&users, "Sent"); err != nil {
		t.Fatal(err)
	}
	if len(f.queries) != 2 || len(f.args[0]) != maxBindParams || len(f.args[1]) != 1 {
		t.Fatalf("queries = %d, want 2 chunks", len(f.queries))
	}
}

func TestToSnakeAcronyms(t *testing.T) {
	for in, want := range map[string]string{
		"Name": "name", "AuthorID": "author_id", "ID": "id", "HTTPCode": "http_code",
		"UserIDs": "user_ids", "CreatedAt": "created_at", "APIKey": "api_key",
		"Base64Data": "base64_data", "IDsCount": "ids_count", "URL": "url",
	} {
		if got := toSnake(in); got != want {
			t.Errorf("toSnake(%q) = %q, want %q", in, got, want)
		}
	}
}
