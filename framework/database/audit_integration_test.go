package database

import (
	"database/sql"
	"fmt"
	"testing"
	"time"
)

// Real-Postgres checks for the audit-pass fixes that were first verified only
// against the fake driver. Gated on ONIWORKS_TEST_DSN like the rest.

type itTag struct {
	ID   int64  `db:"tag_pk,primaryKey"`
	Name string `db:"name"`
}

type itPost struct {
	ID    int64   `db:"id,primaryKey"`
	Title string  `db:"title"`
	Tags  []itTag `db:"many_to_many:it_tags,join_table:it_post_tags,join_key:post_id,ref_key:tag_id"`
}

func TestIntegrationManyToManyEagerLoad(t *testing.T) {
	db := openIntegrationDB(t)
	mustExec(t, db, `DROP TABLE IF EXISTS it_post_tags, it_posts, it_tags`)
	mustExec(t, db, `CREATE TABLE it_posts (id BIGINT PRIMARY KEY, title TEXT NOT NULL)`)
	mustExec(t, db, `CREATE TABLE it_tags (tag_pk BIGINT PRIMARY KEY, name TEXT NOT NULL)`)
	mustExec(t, db, `CREATE TABLE it_post_tags (post_id BIGINT NOT NULL, tag_id BIGINT NOT NULL)`)
	mustExec(t, db, `INSERT INTO it_posts VALUES (1, 'a'), (2, 'b'), (3, 'none')`)
	mustExec(t, db, `INSERT INTO it_tags VALUES (10, 'go'), (11, 'db')`)
	mustExec(t, db, `INSERT INTO it_post_tags VALUES (1, 10), (1, 11), (2, 10)`)

	var posts []itPost
	if err := db.Table("it_posts").OrderBy("id").With("Tags").All(&posts); err != nil {
		t.Fatal(err)
	}
	if len(posts) != 3 || len(posts[0].Tags) != 2 || len(posts[1].Tags) != 1 || len(posts[2].Tags) != 0 {
		t.Fatalf("tags not attached to the right posts: %+v", posts)
	}
	if posts[1].Tags[0].Name != "go" {
		t.Fatalf("post 2 tag = %+v", posts[1].Tags[0])
	}
}

type itNulls struct {
	ID    int64          `db:"id,primaryKey"`
	Note  sql.NullString `db:"note"`
	Seen  sql.NullTime   `db:"seen"`
	Alias *string        `db:"alias"`
}

func TestIntegrationSQLNullTypes(t *testing.T) {
	db := openIntegrationDB(t)
	mustExec(t, db, `DROP TABLE IF EXISTS it_nulls`)
	mustExec(t, db, `CREATE TABLE it_nulls (id BIGINT PRIMARY KEY, note TEXT, seen TIMESTAMPTZ, alias TEXT)`)
	mustExec(t, db, `INSERT INTO it_nulls VALUES (1, 'hi', now(), 'x'), (2, NULL, NULL, NULL)`)

	var rows []itNulls
	if err := db.Table("it_nulls").OrderBy("id").All(&rows); err != nil {
		t.Fatal(err)
	}
	if !rows[0].Note.Valid || rows[0].Note.String != "hi" || !rows[0].Seen.Valid || rows[0].Alias == nil {
		t.Fatalf("non-NULL row: %+v", rows[0])
	}
	if rows[1].Note.Valid || rows[1].Seen.Valid || rows[1].Alias != nil {
		t.Fatalf("NULL row: %+v", rows[1])
	}
}

func TestIntegrationForceDeleteOnlyTrashed(t *testing.T) {
	db := openIntegrationDB(t)
	mustExec(t, db, `DROP TABLE IF EXISTS it_trash`)
	mustExec(t, db, `CREATE TABLE it_trash (id BIGINT PRIMARY KEY, deleted_at TIMESTAMPTZ)`)
	mustExec(t, db, `INSERT INTO it_trash VALUES (1, NULL), (2, now()), (3, NULL)`)

	if err := db.Table("it_trash").SoftDelete().OnlyTrashed().WhereRaw("1=1").ForceDelete(); err != nil {
		t.Fatal(err)
	}
	n, err := db.Table("it_trash").Count()
	if err != nil || n != 2 {
		t.Fatalf("emptying the trash left %d rows (want the 2 live ones), err %v", n, err)
	}
}

func TestIntegrationCountIgnoresPaging(t *testing.T) {
	db := openIntegrationDB(t)
	mustExec(t, db, `DROP TABLE IF EXISTS it_count`)
	mustExec(t, db, `CREATE TABLE it_count (id BIGINT PRIMARY KEY)`)
	mustExec(t, db, `INSERT INTO it_count SELECT g FROM generate_series(1, 50) g`)
	n, err := db.Table("it_count").OrderBy("id DESC").Limit(10).Offset(20).Count()
	if err != nil || n != 50 {
		t.Fatalf("Count with paging = %d, %v; want 50", n, err)
	}
}

func TestIntegrationWhereInQualifiedColumn(t *testing.T) {
	db := openIntegrationDB(t)
	mustExec(t, db, `DROP TABLE IF EXISTS it_orders, it_users`)
	mustExec(t, db, `CREATE TABLE it_users (id BIGINT PRIMARY KEY, name TEXT)`)
	mustExec(t, db, `CREATE TABLE it_orders (id BIGINT PRIMARY KEY, user_id BIGINT)`)
	mustExec(t, db, `INSERT INTO it_users VALUES (1, 'a'), (2, 'b'), (3, 'c')`)
	mustExec(t, db, `INSERT INTO it_orders VALUES (100, 1), (101, 2), (102, 3)`)
	n, err := db.Table("it_orders").Join("it_users ON it_users.id = it_orders.user_id").
		WhereIn("it_users.id", 1, 3).WhereNotNull("it_orders.user_id").Count()
	if err != nil || n != 2 {
		t.Fatalf("WhereIn on a qualified column = %d, %v; want 2", n, err)
	}
}

// TestIntegrationCursorPaginateWithOr: the cursor condition must apply to the
// whole OR filter, or every page repeats the rows matching the first branch.
func TestIntegrationCursorPaginateWithOr(t *testing.T) {
	db := openIntegrationDB(t)
	mustExec(t, db, `DROP TABLE IF EXISTS it_cursor`)
	mustExec(t, db, `CREATE TABLE it_cursor (id BIGINT PRIMARY KEY, tenant INT, public BOOL)`)
	mustExec(t, db, `INSERT INTO it_cursor SELECT g, g % 3, g % 5 = 0 FROM generate_series(1, 60) g`)

	want, err := db.Table("it_cursor").Where("tenant = ?", 1).OrWhere("public = ?", true).Count()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int64]bool{}
	var after any
	for page := 0; page < 20; page++ {
		var rows []struct {
			ID int64 `db:"id"`
		}
		next, err := db.Table("it_cursor").Where("tenant = ?", 1).OrWhere("public = ?", true).
			CursorPaginate("id", after, 7, &rows)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if seen[r.ID] {
				t.Fatalf("row %d returned on two pages", r.ID)
			}
			seen[r.ID] = true
		}
		if next == nil {
			break
		}
		after = next
	}
	if int64(len(seen)) != want {
		t.Fatalf("paged %d rows, filter matches %d", len(seen), want)
	}
}

// TestIntegrationInsertMapsChunks: 40k rows x 4 columns (InsertMaps stamps
// created_at/updated_at) = 160k bind values, past Postgres's 65,535 limit for
// one statement.
func TestIntegrationInsertMapsChunks(t *testing.T) {
	db := openIntegrationDB(t)
	mustExec(t, db, `DROP TABLE IF EXISTS it_bulk`)
	mustExec(t, db, `CREATE TABLE it_bulk (id BIGINT PRIMARY KEY, label TEXT, created_at TIMESTAMPTZ, updated_at TIMESTAMPTZ)`)
	rows := make([]map[string]any, 40000)
	for i := range rows {
		rows[i] = map[string]any{"id": int64(i + 1), "label": fmt.Sprintf("r%d", i)}
	}
	start := time.Now()
	if err := db.Table("it_bulk").InsertMaps(rows); err != nil {
		t.Fatal(err)
	}
	n, err := db.Table("it_bulk").Count()
	if err != nil || n != 40000 {
		t.Fatalf("inserted %d rows, %v", n, err)
	}
	t.Logf("40k rows in %v", time.Since(start))
}
