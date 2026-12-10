package database

import (
	"database/sql/driver"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// dialects is the table every SQL-generation test iterates over so both
// Postgres and MySQL grammars are exercised.
var dialects = []struct {
	name string
	drv  Driver
}{
	{"postgres", DriverPostgres},
	{"mysql", DriverMySQL},
}

// ─────────────────────────── Aggregates ────────────────────────────

func TestAggregateSQL(t *testing.T) {
	cases := []struct {
		name string
		drv  Driver
		fn   string
		col  string
		want string
	}{
		{"sum_pg", DriverPostgres, "SUM", "amount", `SELECT SUM("amount") FROM "orders" WHERE (status = ?)`},
		{"avg_pg", DriverPostgres, "AVG", "amount", `SELECT AVG("amount") FROM "orders" WHERE (status = ?)`},
		{"min_pg", DriverPostgres, "MIN", "amount", `SELECT MIN("amount") FROM "orders" WHERE (status = ?)`},
		{"max_pg", DriverPostgres, "MAX", "amount", `SELECT MAX("amount") FROM "orders" WHERE (status = ?)`},
		{"qualified_pg", DriverPostgres, "SUM", "orders.amount", `SELECT SUM("orders"."amount") FROM "orders" WHERE (status = ?)`},
		{"sum_mysql", DriverMySQL, "SUM", "amount", "SELECT SUM(`amount`) FROM `orders` WHERE (status = ?)"},
		{"avg_mysql", DriverMySQL, "AVG", "amount", "SELECT AVG(`amount`) FROM `orders` WHERE (status = ?)"},
		{"min_mysql", DriverMySQL, "MIN", "amount", "SELECT MIN(`amount`) FROM `orders` WHERE (status = ?)"},
		{"max_mysql", DriverMySQL, "MAX", "amount", "SELECT MAX(`amount`) FROM `orders` WHERE (status = ?)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBuilder(tc.drv, "orders")
			b.Where("status = ?", "paid")
			q, args, err := b.buildAggregate(tc.fn, tc.col)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if q != tc.want {
				t.Fatalf("got %q, want %q", q, tc.want)
			}
			if len(args) != 1 || args[0] != "paid" {
				t.Fatalf("args = %v, want [paid]", args)
			}
		})
	}
}

func TestAggregateStripsOrderAndPaging(t *testing.T) {
	b := newTestBuilder(DriverPostgres, "orders")
	b.OrderBy("created_at DESC").Limit(10).Offset(5)
	q, _, err := b.buildAggregate("SUM", "amount")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, bad := range []string{"ORDER BY", "LIMIT", "OFFSET"} {
		if strings.Contains(q, bad) {
			t.Fatalf("aggregate SQL should not contain %s: %q", bad, q)
		}
	}
}

func TestAggregateRejectsUnsafeColumn(t *testing.T) {
	for _, col := range []string{"amount; DROP TABLE orders", "*", "orders.*", "SUM(x)"} {
		t.Run(col, func(t *testing.T) {
			b := newTestBuilder(DriverPostgres, "orders")
			b.Where("1=1")
			if _, _, err := b.buildAggregate("SUM", col); err == nil {
				t.Fatalf("expected error for column %q", col)
			}
		})
	}
}

func TestAggregateExec(t *testing.T) {
	cases := []struct {
		name string
		val  driver.Value
		want float64
	}{
		{"float64", float64(42.5), 42.5},
		{"int64", int64(7), 7},
		{"numeric_bytes", []byte("12.25"), 12.25}, // Postgres NUMERIC arrives as text
		{"null_no_rows", nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, f := newFakeDB(DriverPostgres, fakeResult{cols: []string{"sum"}, rows: [][]driver.Value{{tc.val}}})
			got, err := db.Table("orders").Where("status = ?", "paid").Sum("amount")
			if err != nil {
				t.Fatalf("Sum: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			if want := `SELECT SUM("amount") FROM "orders" WHERE (status = $1)`; f.queries[0] != want {
				t.Fatalf("query = %q, want %q", f.queries[0], want)
			}
		})
	}
}

// ─────────────────────────────── Exists ────────────────────────────

func TestExistsSQL(t *testing.T) {
	cases := []struct {
		drv  Driver
		want string
	}{
		{DriverPostgres, `SELECT EXISTS(SELECT 1 FROM "users" WHERE (active = ?))`},
		{DriverMySQL, "SELECT EXISTS(SELECT 1 FROM `users` WHERE (active = ?))"},
	}
	for _, tc := range cases {
		t.Run(string(tc.drv), func(t *testing.T) {
			b := newTestBuilder(tc.drv, "users")
			b.Where("active = ?", true)
			q, args := b.buildExists()
			if q != tc.want {
				t.Fatalf("got %q, want %q", q, tc.want)
			}
			if len(args) != 1 {
				t.Fatalf("args = %v, want 1 arg", args)
			}
		})
	}
}

func TestExistsSQLSoftDelete(t *testing.T) {
	b := newTestBuilder(DriverPostgres, "posts")
	b.softDelete = true
	b.Where("id = ?", 1)
	q, _ := b.buildExists()
	if !strings.Contains(q, `"deleted_at" IS NULL`) {
		t.Fatalf("exists should carry the soft-delete scope: %q", q)
	}
}

func TestExistsStripsOrderAndPaging(t *testing.T) {
	b := newTestBuilder(DriverPostgres, "users")
	b.Where("1=1").OrderBy("id ASC").Limit(5).Offset(10)
	q, _ := b.buildExists()
	for _, bad := range []string{"ORDER BY", "LIMIT", "OFFSET"} {
		if strings.Contains(q, bad) {
			t.Fatalf("exists SQL should not contain %s: %q", bad, q)
		}
	}
}

func TestExistsExec(t *testing.T) {
	cases := []struct {
		name string
		drv  Driver
		val  driver.Value
		want bool
	}{
		{"pg_bool_true", DriverPostgres, true, true},
		{"pg_bool_false", DriverPostgres, false, false},
		{"mysql_int_true", DriverMySQL, int64(1), true},
		{"mysql_int_false", DriverMySQL, int64(0), false},
		{"text_true", DriverPostgres, []byte("t"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, f := newFakeDB(tc.drv, fakeResult{cols: []string{"exists"}, rows: [][]driver.Value{{tc.val}}})
			got, err := db.Table("users").Where("id = ?", 1).Exists()
			if err != nil {
				t.Fatalf("Exists: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			if !strings.HasPrefix(f.queries[0], "SELECT EXISTS(SELECT 1 FROM ") {
				t.Fatalf("expected SELECT EXISTS(SELECT 1 ...), got %q", f.queries[0])
			}
		})
	}
}

// ─────────────────────── Increment / Decrement ─────────────────────

func TestIncrementSQL(t *testing.T) {
	cases := []struct {
		drv  Driver
		want string
	}{
		{DriverPostgres, `UPDATE "posts" SET "views" = "views" + ? WHERE (id = ?)`},
		{DriverMySQL, "UPDATE `posts` SET `views` = `views` + ? WHERE (id = ?)"},
	}
	for _, tc := range cases {
		t.Run(string(tc.drv), func(t *testing.T) {
			b := newTestBuilder(tc.drv, "posts")
			b.Where("id = ?", 5)
			q, args, err := b.buildIncrement("Increment", "views", 1)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if q != tc.want {
				t.Fatalf("got %q, want %q", q, tc.want)
			}
			if len(args) != 2 || args[0] != 1 || args[1] != 5 {
				t.Fatalf("args = %v, want [1 5]", args)
			}
		})
	}
}

func TestIncrementHonorsSoftDelete(t *testing.T) {
	b := newTestBuilder(DriverPostgres, "posts")
	b.softDelete = true
	b.Where("id = ?", 5)
	q, _, err := b.buildIncrement("Increment", "views", 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(q, `"deleted_at" IS NULL AND ((id = ?))`) {
		t.Fatalf("increment should carry the soft-delete scope: %q", q)
	}
}

func TestIncrementRequiresWhere(t *testing.T) {
	b := newTestBuilder(DriverPostgres, "posts")
	if _, _, err := b.buildIncrement("Increment", "views", 1); err == nil {
		t.Fatalf("expected no-WHERE guard error")
	}
}

func TestIncrementRejectsUnsafeColumn(t *testing.T) {
	b := newTestBuilder(DriverPostgres, "posts")
	b.Where("id = ?", 1)
	if _, _, err := b.buildIncrement("Increment", "views = 0; --", 1); err == nil {
		t.Fatalf("expected error for unsafe column")
	}
}

func TestDecrementExecNegatesAmount(t *testing.T) {
	db, f := newFakeDB(DriverMySQL)
	if err := db.Table("users").Where("id = ?", 9).Decrement("credits", 3); err != nil {
		t.Fatalf("Decrement: %v", err)
	}
	want := "UPDATE `users` SET `credits` = `credits` + ? WHERE (id = ?)"
	if f.queries[0] != want {
		t.Fatalf("query = %q, want %q", f.queries[0], want)
	}
	if f.args[0][0] != int64(-3) {
		t.Fatalf("first arg = %v, want -3", f.args[0][0])
	}
}

// ─────────────────────────── Bulk insert ───────────────────────────

func TestInsertMapsSQL(t *testing.T) {
	cases := []struct {
		drv  Driver
		want string
	}{
		{DriverPostgres, `INSERT INTO "logs" ("created_at", "level", "msg", "updated_at") VALUES (?, ?, ?, ?), (?, ?, ?, ?)`},
		{DriverMySQL, "INSERT INTO `logs` (`created_at`, `level`, `msg`, `updated_at`) VALUES (?, ?, ?, ?), (?, ?, ?, ?)"},
	}
	for _, tc := range cases {
		t.Run(string(tc.drv), func(t *testing.T) {
			b := newTestBuilder(tc.drv, "logs")
			rows := []map[string]any{
				{"level": "info", "msg": "a"},
				{"level": "warn", "msg": "b"},
			}
			cols, vals, err := b.insertMapsRows(rows)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			q, args := b.buildInsertMulti(cols, vals)
			if q != tc.want {
				t.Fatalf("got %q, want %q", q, tc.want)
			}
			if len(args) != 8 {
				t.Fatalf("got %d args, want 8", len(args))
			}
			// Sorted column order: created_at, level, msg, updated_at.
			if args[1] != "info" || args[2] != "a" || args[5] != "warn" || args[6] != "b" {
				t.Fatalf("args in wrong order: %v", args)
			}
		})
	}
}

func TestInsertMapsRejectsMismatchedKeys(t *testing.T) {
	cases := []struct {
		name string
		rows []map[string]any
	}{
		{"missing_key", []map[string]any{{"a": 1, "b": 2}, {"a": 1}}},
		{"extra_key", []map[string]any{{"a": 1}, {"a": 1, "b": 2}}},
		{"different_key", []map[string]any{{"a": 1, "b": 2}, {"a": 1, "c": 3}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBuilder(DriverPostgres, "t")
			if _, _, err := b.insertMapsRows(tc.rows); err == nil {
				t.Fatalf("expected mismatched-keys error")
			}
		})
	}
}

func TestInsertMapsEmptyIsNoop(t *testing.T) {
	db, f := newFakeDB(DriverPostgres)
	if err := db.Table("t").InsertMaps(nil); err != nil {
		t.Fatalf("InsertMaps(nil): %v", err)
	}
	if len(f.queries) != 0 {
		t.Fatalf("expected no queries, got %v", f.queries)
	}
}

type extPerson struct {
	ID   int64  `db:"id,primaryKey,autoIncrement"`
	Name string `db:"name"`
	Age  int    `db:"age"`
}

func TestInsertManySQL(t *testing.T) {
	cases := []struct {
		drv  Driver
		want string
	}{
		{DriverPostgres, `INSERT INTO "people" ("age", "name") VALUES ($1, $2), ($3, $4)`},
		{DriverMySQL, "INSERT INTO `people` (`age`, `name`) VALUES (?, ?), (?, ?)"},
	}
	for _, tc := range cases {
		t.Run(string(tc.drv), func(t *testing.T) {
			db, f := newFakeDB(tc.drv)
			people := []extPerson{{Name: "ana", Age: 30}, {Name: "bo", Age: 40}}
			if err := db.Table("people").InsertMany(&people); err != nil {
				t.Fatalf("InsertMany: %v", err)
			}
			if f.queries[0] != tc.want {
				t.Fatalf("query = %q, want %q", f.queries[0], tc.want)
			}
			wantArgs := []driver.Value{int64(30), "ana", int64(40), "bo"}
			if !reflect.DeepEqual(f.args[0], wantArgs) {
				t.Fatalf("args = %v, want %v", f.args[0], wantArgs)
			}
		})
	}
}

func TestInsertManyRejectsNonSlice(t *testing.T) {
	db, _ := newFakeDB(DriverPostgres)
	if err := db.Table("people").InsertMany(extPerson{Name: "x"}); err == nil {
		t.Fatalf("expected error for non-slice src")
	}
}

func TestInsertManyEmptyIsNoop(t *testing.T) {
	db, f := newFakeDB(DriverPostgres)
	if err := db.Table("people").InsertMany(&[]extPerson{}); err != nil {
		t.Fatalf("InsertMany(empty): %v", err)
	}
	if len(f.queries) != 0 {
		t.Fatalf("expected no queries, got %v", f.queries)
	}
}

// ─────────────────────────────── Upsert ────────────────────────────

func TestUpsertMapSQL(t *testing.T) {
	cases := []struct {
		drv  Driver
		want string
	}{
		{DriverPostgres, `INSERT INTO "settings" ("created_at", "key", "updated_at", "value") VALUES (?, ?, ?, ?) ON CONFLICT ("key") DO UPDATE SET "value" = EXCLUDED."value", "updated_at" = EXCLUDED."updated_at"`},
		{DriverMySQL, "INSERT INTO `settings` (`created_at`, `key`, `updated_at`, `value`) VALUES (?, ?, ?, ?) ON DUPLICATE KEY UPDATE `value` = VALUES(`value`), `updated_at` = VALUES(`updated_at`)"},
	}
	for _, tc := range cases {
		t.Run(string(tc.drv), func(t *testing.T) {
			b := newTestBuilder(tc.drv, "settings")
			data := map[string]any{"key": "theme", "value": "dark"}
			q, args, err := b.buildUpsertMap(data, []string{"key"}, []string{"value", "updated_at"})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if q != tc.want {
				t.Fatalf("got  %q\nwant %q", q, tc.want)
			}
			if len(args) != 4 {
				t.Fatalf("got %d args, want 4", len(args))
			}
		})
	}
}

func TestUpsertMapValidation(t *testing.T) {
	cases := []struct {
		name       string
		data       map[string]any
		conflict   []string
		updateCols []string
	}{
		{"empty_data", map[string]any{}, []string{"key"}, []string{"value"}},
		{"empty_update_cols", map[string]any{"key": "k"}, []string{"key"}, nil},
		{"unsafe_conflict_col", map[string]any{"key": "k", "value": "v"}, []string{"key; --"}, []string{"value"}},
		{"unsafe_update_col", map[string]any{"key": "k", "value": "v"}, []string{"key"}, []string{"value = 1; --"}},
		{"unsafe_data_key", map[string]any{"key; --": "k", "value": "v"}, []string{"key"}, []string{"value"}},
		{"update_col_not_inserted", map[string]any{"key": "k"}, []string{"key"}, []string{"missing"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBuilder(DriverPostgres, "settings")
			if _, _, err := b.buildUpsertMap(tc.data, tc.conflict, tc.updateCols); err == nil {
				t.Fatalf("expected validation error")
			}
		})
	}
}

func TestUpsertMapPostgresRequiresConflictCols(t *testing.T) {
	b := newTestBuilder(DriverPostgres, "settings")
	_, _, err := b.buildUpsertMap(map[string]any{"key": "k", "value": "v"}, nil, []string{"value"})
	if err == nil {
		t.Fatalf("expected error: Postgres upsert needs conflict columns")
	}
	// MySQL ignores conflictCols and must succeed without them.
	b2 := newTestBuilder(DriverMySQL, "settings")
	if _, _, err := b2.buildUpsertMap(map[string]any{"key": "k", "value": "v"}, nil, []string{"value"}); err != nil {
		t.Fatalf("MySQL upsert without conflictCols should work: %v", err)
	}
}

// ─────────────────── Soft-delete completions ───────────────────────

func TestOnlyTrashedSQL(t *testing.T) {
	cases := []struct {
		drv  Driver
		want string
	}{
		{DriverPostgres, `SELECT * FROM "posts" WHERE "deleted_at" IS NOT NULL AND ((user_id = ?))`},
		{DriverMySQL, "SELECT * FROM `posts` WHERE `deleted_at` IS NOT NULL AND ((user_id = ?))"},
	}
	for _, tc := range cases {
		t.Run(string(tc.drv), func(t *testing.T) {
			b := newTestBuilder(tc.drv, "posts")
			b.OnlyTrashed().Where("user_id = ?", 3)
			q, _ := b.buildSelect()
			if q != tc.want {
				t.Fatalf("got %q, want %q", q, tc.want)
			}
		})
	}
}

func TestOnlyTrashedComposesWithSoftDelete(t *testing.T) {
	// SoftDelete().OnlyTrashed() must scope to trashed rows, not both clauses.
	b := newTestBuilder(DriverPostgres, "posts")
	b.SoftDelete().OnlyTrashed()
	q, _ := b.buildSelect()
	if !strings.Contains(q, `"deleted_at" IS NOT NULL`) || strings.Contains(q, `"deleted_at" IS NULL`) {
		t.Fatalf("OnlyTrashed scope wrong: %q", q)
	}
	// OnlyTrashed wins over WithTrashed.
	b2 := newTestBuilder(DriverPostgres, "posts")
	b2.WithTrashed().OnlyTrashed()
	q2, _ := b2.buildSelect()
	if !strings.Contains(q2, `"deleted_at" IS NOT NULL`) {
		t.Fatalf("OnlyTrashed should take precedence over WithTrashed: %q", q2)
	}
}

func TestRestoreSQL(t *testing.T) {
	cases := []struct {
		drv  Driver
		want string
	}{
		{DriverPostgres, `UPDATE "posts" SET "deleted_at" = ? WHERE "deleted_at" IS NOT NULL AND ((id = ?))`},
		{DriverMySQL, "UPDATE `posts` SET `deleted_at` = ? WHERE `deleted_at` IS NOT NULL AND ((id = ?))"},
	}
	for _, tc := range cases {
		t.Run(string(tc.drv), func(t *testing.T) {
			b := newTestBuilder(tc.drv, "posts")
			b.SoftDelete().Where("id = ?", 7)
			q, args, err := b.buildRestore()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if q != tc.want {
				t.Fatalf("got %q, want %q", q, tc.want)
			}
			if len(args) != 2 || args[0] != nil || args[1] != 7 {
				t.Fatalf("args = %v, want [<nil> 7]", args)
			}
		})
	}
}

func TestRestoreRequiresWhere(t *testing.T) {
	b := newTestBuilder(DriverPostgres, "posts")
	b.SoftDelete()
	if _, _, err := b.buildRestore(); err == nil {
		t.Fatalf("expected no-WHERE guard error")
	}
}

// ─────────────────────── Nested where groups ───────────────────────

func TestWhereGroupSQL(t *testing.T) {
	cases := []struct {
		drv  Driver
		want string
	}{
		{DriverPostgres, `SELECT * FROM "users" WHERE (active = ?) AND ((role = ?) OR (role = ?))`},
		{DriverMySQL, "SELECT * FROM `users` WHERE (active = ?) AND ((role = ?) OR (role = ?))"},
	}
	for _, tc := range cases {
		t.Run(string(tc.drv), func(t *testing.T) {
			b := newTestBuilder(tc.drv, "users")
			b.Where("active = ?", true).WhereGroup(func(g *Builder) {
				g.Where("role = ?", "admin").OrWhere("role = ?", "owner")
			})
			if b.err != nil {
				t.Fatalf("unexpected builder error: %v", b.err)
			}
			q, args := b.buildSelect()
			if q != tc.want {
				t.Fatalf("got %q, want %q", q, tc.want)
			}
			wantArgs := []any{true, "admin", "owner"}
			if !reflect.DeepEqual(args, wantArgs) {
				t.Fatalf("args = %v, want %v", args, wantArgs)
			}
		})
	}
}

func TestOrWhereGroupSQL(t *testing.T) {
	b := newTestBuilder(DriverPostgres, "users")
	b.Where("active = ?", true).OrWhereGroup(func(g *Builder) {
		g.Where("banned = ?", false).Where("score > ?", 10)
	})
	q, _ := b.buildSelect()
	want := `SELECT * FROM "users" WHERE (active = ?) OR ((banned = ?) AND (score > ?))`
	if q != want {
		t.Fatalf("got %q, want %q", q, want)
	}
}

func TestWhereGroupPlaceholderNormalization(t *testing.T) {
	b := newTestBuilder(DriverPostgres, "users")
	b.Where("active = ?", true).WhereGroup(func(g *Builder) {
		g.Where("role = ?", "admin").OrWhere("role = ?", "owner")
	})
	q, args, err := b.ToSQL()
	if err != nil {
		t.Fatalf("ToSQL: %v", err)
	}
	for _, ph := range []string{"$1", "$2", "$3"} {
		if !strings.Contains(q, ph) {
			t.Fatalf("expected placeholder %s in %q", ph, q)
		}
	}
	if len(args) != 3 {
		t.Fatalf("args = %v, want 3", args)
	}
	b.release()
}

func TestWhereGroupNested(t *testing.T) {
	b := newTestBuilder(DriverPostgres, "users")
	b.WhereGroup(func(g *Builder) {
		g.Where("a = ?", 1).WhereGroup(func(g2 *Builder) {
			g2.Where("b = ?", 2).OrWhere("c = ?", 3)
		})
	})
	q, args := b.buildSelect()
	want := `SELECT * FROM "users" WHERE ((a = ?) AND ((b = ?) OR (c = ?)))`
	if q != want {
		t.Fatalf("got %q, want %q", q, want)
	}
	if !reflect.DeepEqual(args, []any{1, 2, 3}) {
		t.Fatalf("args = %v, want [1 2 3]", args)
	}
}

func TestWhereGroupPropagatesError(t *testing.T) {
	b := newTestBuilder(DriverPostgres, "users")
	b.WhereGroup(func(g *Builder) {
		g.OrderBy("id; DROP TABLE users") // sets g.err
	})
	if b.err == nil {
		t.Fatalf("expected group error to propagate to the outer builder")
	}
}

func TestWhereGroupEmptyIsNoop(t *testing.T) {
	b := newTestBuilder(DriverPostgres, "users")
	b.Where("a = ?", 1).WhereGroup(func(g *Builder) {})
	q, _ := b.buildSelect()
	want := `SELECT * FROM "users" WHERE (a = ?)`
	if q != want {
		t.Fatalf("got %q, want %q", q, want)
	}
}

// ────────────────────────── IN sub-queries ─────────────────────────

func TestWhereInSubSQL(t *testing.T) {
	cases := []struct {
		drv  Driver
		want string
	}{
		{DriverPostgres, `SELECT * FROM "users" WHERE (active = ?) AND ("id" IN (SELECT "user_id" FROM "orders" WHERE (total > ?)))`},
		{DriverMySQL, "SELECT * FROM `users` WHERE (active = ?) AND (`id` IN (SELECT `user_id` FROM `orders` WHERE (total > ?)))"},
	}
	for _, tc := range cases {
		t.Run(string(tc.drv), func(t *testing.T) {
			sub := newTestBuilder(tc.drv, "orders")
			sub.Select("user_id").Where("total > ?", 100)
			b := newTestBuilder(tc.drv, "users")
			b.Where("active = ?", true).WhereInSub("id", sub)
			if b.err != nil {
				t.Fatalf("unexpected builder error: %v", b.err)
			}
			if !sub.released {
				t.Fatalf("WhereInSub must consume (release) the sub-builder")
			}
			q, args := b.buildSelect()
			if q != tc.want {
				t.Fatalf("got %q, want %q", q, tc.want)
			}
			if !reflect.DeepEqual(args, []any{true, 100}) {
				t.Fatalf("args = %v, want [true 100]", args)
			}
		})
	}
}

func TestWhereInSubPlaceholderNormalization(t *testing.T) {
	sub := newTestBuilder(DriverPostgres, "orders")
	sub.Select("user_id").Where("total > ?", 100)
	b := newTestBuilder(DriverPostgres, "users")
	b.Where("active = ?", true).WhereInSub("id", sub)
	q, args, err := b.ToSQL()
	if err != nil {
		t.Fatalf("ToSQL: %v", err)
	}
	if !strings.Contains(q, "$1") || !strings.Contains(q, "$2") {
		t.Fatalf("placeholders not normalized across sub-query: %q", q)
	}
	if len(args) != 2 {
		t.Fatalf("args = %v, want 2", args)
	}
	b.release()
}

func TestWhereInSubRejectsReleasedSub(t *testing.T) {
	sub := newTestBuilder(DriverPostgres, "orders")
	sub.release()
	b := newTestBuilder(DriverPostgres, "users")
	b.WhereInSub("id", sub)
	if b.err == nil {
		t.Fatalf("expected error when passing a released sub-builder")
	}
}

func TestWhereInSubRejectsUnsafeColumn(t *testing.T) {
	sub := newTestBuilder(DriverPostgres, "orders")
	b := newTestBuilder(DriverPostgres, "users")
	b.WhereInSub("id; DROP TABLE users", sub)
	if b.err == nil {
		t.Fatalf("expected error for unsafe column")
	}
	if !sub.released {
		t.Fatalf("sub-builder should be released even on error")
	}
}

// ──────────────────────────── Chunking ─────────────────────────────

func TestChunkRequiresOrderBy(t *testing.T) {
	db, _ := newFakeDB(DriverPostgres)
	err := db.Table("users").Where("1=1").Chunk(10, func([]map[string]any) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "ORDER BY") {
		t.Fatalf("expected ORDER BY requirement error, got %v", err)
	}
}

func TestChunkExec(t *testing.T) {
	db, f := newFakeDB(DriverPostgres,
		fakeResult{cols: []string{"id"}, rows: [][]driver.Value{{int64(1)}, {int64(2)}}},
		fakeResult{cols: []string{"id"}, rows: [][]driver.Value{{int64(3)}}},
	)
	var seen []any
	err := db.Table("users").OrderBy("id ASC").Chunk(2, func(batch []map[string]any) error {
		for _, row := range batch {
			seen = append(seen, row["id"])
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	if !reflect.DeepEqual(seen, []any{int64(1), int64(2), int64(3)}) {
		t.Fatalf("seen = %v, want [1 2 3]", seen)
	}
	if len(f.queries) != 2 {
		t.Fatalf("expected 2 queries, got %v", f.queries)
	}
	if !strings.Contains(f.queries[0], "LIMIT 2") || strings.Contains(f.queries[0], "OFFSET") {
		t.Fatalf("first batch should be LIMIT 2 without OFFSET: %q", f.queries[0])
	}
	if !strings.Contains(f.queries[1], "LIMIT 2 OFFSET 2") {
		t.Fatalf("second batch should be LIMIT 2 OFFSET 2: %q", f.queries[1])
	}
}

func TestChunkStopsOnFnError(t *testing.T) {
	db, f := newFakeDB(DriverPostgres,
		fakeResult{cols: []string{"id"}, rows: [][]driver.Value{{int64(1)}, {int64(2)}}},
		fakeResult{cols: []string{"id"}, rows: [][]driver.Value{{int64(3)}}},
	)
	wantErr := fmt.Errorf("stop here")
	err := db.Table("users").OrderBy("id ASC").Chunk(2, func([]map[string]any) error { return wantErr })
	if err != wantErr {
		t.Fatalf("expected fn error to be returned, got %v", err)
	}
	if len(f.queries) != 1 {
		t.Fatalf("iteration should stop after fn error, got queries %v", f.queries)
	}
}

func TestChunkByIDExec(t *testing.T) {
	for _, d := range dialects {
		t.Run(d.name, func(t *testing.T) {
			db, f := newFakeDB(d.drv,
				fakeResult{cols: []string{"id"}, rows: [][]driver.Value{{int64(1)}, {int64(2)}}},
				fakeResult{cols: []string{"id"}, rows: [][]driver.Value{{int64(3)}}},
			)
			var count int
			err := db.Table("users").Where("active = ?", true).ChunkByID(2, func(batch []map[string]any) error {
				count += len(batch)
				return nil
			})
			if err != nil {
				t.Fatalf("ChunkByID: %v", err)
			}
			if count != 3 {
				t.Fatalf("count = %d, want 3", count)
			}
			idQ := `"id"`
			if d.drv == DriverMySQL {
				idQ = "`id`"
			}
			if strings.Contains(f.queries[0], idQ+" > ") {
				t.Fatalf("first batch must not have a keyset predicate: %q", f.queries[0])
			}
			if !strings.Contains(f.queries[0], "ORDER BY "+idQ+" ASC LIMIT 2") {
				t.Fatalf("first batch should order by id with LIMIT: %q", f.queries[0])
			}
			if !strings.Contains(f.queries[1], "("+idQ+" > ") {
				t.Fatalf("second batch should use keyset predicate: %q", f.queries[1])
			}
			// The keyset bind value is the last id of the previous batch.
			args := f.args[1]
			if len(args) != 2 || args[1] != int64(2) {
				t.Fatalf("second batch args = %v, want [true 2]", args)
			}
		})
	}
}

func TestChunkByIDErrorsWithoutIDColumn(t *testing.T) {
	db, _ := newFakeDB(DriverPostgres,
		fakeResult{cols: []string{"name"}, rows: [][]driver.Value{{"a"}, {"b"}}},
	)
	err := db.Table("users").Where("1=1").ChunkByID(2, func([]map[string]any) error { return nil })
	if err == nil || !strings.Contains(err.Error(), `"id"`) {
		t.Fatalf("expected missing-id error, got %v", err)
	}
}

// ─────────────────────── Cursor pagination ─────────────────────────

func TestCursorPaginateFirstPage(t *testing.T) {
	for _, d := range dialects {
		t.Run(d.name, func(t *testing.T) {
			db, f := newFakeDB(d.drv, fakeResult{
				cols: []string{"id", "name"},
				rows: [][]driver.Value{{int64(1), "a"}, {int64(2), "b"}, {int64(3), "c"}},
			})
			var rows []map[string]any
			next, err := db.Table("posts").CursorPaginate("id", nil, 2, &rows)
			if err != nil {
				t.Fatalf("CursorPaginate: %v", err)
			}
			if len(rows) != 2 {
				t.Fatalf("got %d rows, want 2 (perPage)", len(rows))
			}
			if next != int64(2) {
				t.Fatalf("nextCursor = %v, want 2", next)
			}
			idQ := `"id"`
			if d.drv == DriverMySQL {
				idQ = "`id`"
			}
			if !strings.Contains(f.queries[0], "ORDER BY "+idQ+" ASC LIMIT 3") {
				t.Fatalf("expected ORDER BY id ASC LIMIT perPage+1: %q", f.queries[0])
			}
			if strings.Contains(f.queries[0], idQ+" > ") {
				t.Fatalf("first page must not filter on the cursor: %q", f.queries[0])
			}
		})
	}
}

func TestCursorPaginateAfterCursor(t *testing.T) {
	db, f := newFakeDB(DriverPostgres, fakeResult{
		cols: []string{"id", "name"},
		rows: [][]driver.Value{{int64(3), "c"}},
	})
	var rows []map[string]any
	next, err := db.Table("posts").Where("published = ?", true).CursorPaginate("id", int64(2), 2, &rows)
	if err != nil {
		t.Fatalf("CursorPaginate: %v", err)
	}
	if next != nil {
		t.Fatalf("nextCursor = %v, want nil on final page", next)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	want := `SELECT * FROM "posts" WHERE (published = $1) AND ("id" > $2) ORDER BY "id" ASC LIMIT 3`
	if f.queries[0] != want {
		t.Fatalf("query = %q, want %q", f.queries[0], want)
	}
}

func TestCursorPaginateStructDest(t *testing.T) {
	db, _ := newFakeDB(DriverPostgres, fakeResult{
		cols: []string{"id", "name"},
		rows: [][]driver.Value{{int64(1), "a"}, {int64(2), "b"}, {int64(3), "c"}},
	})
	type post struct {
		ID   int64  `db:"id"`
		Name string `db:"name"`
	}
	var posts []post
	next, err := db.Table("posts").CursorPaginate("id", nil, 2, &posts)
	if err != nil {
		t.Fatalf("CursorPaginate: %v", err)
	}
	if len(posts) != 2 || posts[1].Name != "b" {
		t.Fatalf("posts = %+v, want 2 rows ending in b", posts)
	}
	if next != int64(2) {
		t.Fatalf("nextCursor = %v, want 2", next)
	}
}

func TestCursorPaginateRejectsUnsafeColumn(t *testing.T) {
	db, _ := newFakeDB(DriverPostgres)
	var rows []map[string]any
	if _, err := db.Table("posts").CursorPaginate("id; --", nil, 10, &rows); err == nil {
		t.Fatalf("expected error for unsafe column")
	}
}

// ────────────────────────────── ToSQL ──────────────────────────────

func TestToSQL(t *testing.T) {
	cases := []struct {
		drv  Driver
		want string
	}{
		{DriverPostgres, `SELECT "id" FROM "users" WHERE (active = $1) ORDER BY "id" ASC LIMIT 5`},
		{DriverMySQL, "SELECT `id` FROM `users` WHERE (active = ?) ORDER BY `id` ASC LIMIT 5"},
	}
	for _, tc := range cases {
		t.Run(string(tc.drv), func(t *testing.T) {
			b := newTestBuilder(tc.drv, "users")
			b.Select("id").Where("active = ?", true).OrderBy("id ASC").Limit(5)
			q, args, err := b.ToSQL()
			if err != nil {
				t.Fatalf("ToSQL: %v", err)
			}
			if q != tc.want {
				t.Fatalf("got %q, want %q", q, tc.want)
			}
			if !reflect.DeepEqual(args, []any{true}) {
				t.Fatalf("args = %v, want [true]", args)
			}
			if b.released {
				t.Fatalf("ToSQL must not release the builder")
			}
			// Callable repeatedly before a terminal.
			if _, _, err := b.ToSQL(); err != nil {
				t.Fatalf("second ToSQL: %v", err)
			}
			b.release()
		})
	}
}

func TestToSQLThenTerminal(t *testing.T) {
	db, f := newFakeDB(DriverPostgres, fakeResult{cols: []string{"id"}, rows: nil})
	b := db.Table("users").Where("id = ?", 1)
	q, _, err := b.ToSQL()
	if err != nil {
		t.Fatalf("ToSQL: %v", err)
	}
	var rows []map[string]any
	if err := b.All(&rows); err != nil {
		t.Fatalf("All after ToSQL: %v", err)
	}
	if f.queries[0] != q {
		t.Fatalf("executed query %q differs from ToSQL %q", f.queries[0], q)
	}
}

func TestToSQLSurfacesBuilderError(t *testing.T) {
	b := newTestBuilder(DriverPostgres, "users")
	b.Select("id; DROP TABLE users")
	if _, _, err := b.ToSQL(); err == nil {
		t.Fatalf("expected builder error from ToSQL")
	}
}

func TestToSQLOnReleasedBuilder(t *testing.T) {
	b := newTestBuilder(DriverPostgres, "users")
	b.release()
	if _, _, err := b.ToSQL(); err != errBuilderReleased {
		t.Fatalf("expected errBuilderReleased, got %v", err)
	}
}

// ──────────────── firstOrCreate / updateOrCreate ───────────────────

type focUser struct {
	ID    int64  `db:"id"`
	Email string `db:"email"`
}

func TestFirstOrCreateMapFound(t *testing.T) {
	db, f := newFakeDB(DriverPostgres, fakeResult{
		cols: []string{"id", "email"},
		rows: [][]driver.Value{{int64(1), "a@b.c"}},
	})
	var u focUser
	err := db.Table("users").FirstOrCreateMap(Map{"email": "a@b.c"}, Map{"name": "Ana"}, &u)
	if err != nil {
		t.Fatalf("FirstOrCreateMap: %v", err)
	}
	if u.ID != 1 || u.Email != "a@b.c" {
		t.Fatalf("dest = %+v", u)
	}
	if len(f.queries) != 1 {
		t.Fatalf("found path should run exactly one query, got %v", f.queries)
	}
	want := `SELECT * FROM "users" WHERE ("email" = $1) LIMIT 1`
	if f.queries[0] != want {
		t.Fatalf("query = %q, want %q", f.queries[0], want)
	}
}

func TestFirstOrCreateMapCreates(t *testing.T) {
	for _, d := range dialects {
		t.Run(d.name, func(t *testing.T) {
			db, f := newFakeDB(d.drv,
				fakeResult{cols: []string{"id", "email"}},                                              // miss
				fakeResult{cols: []string{"id", "email"}, rows: [][]driver.Value{{int64(9), "a@b.c"}}}, // re-select
			)
			var u focUser
			err := db.Table("users").FirstOrCreateMap(Map{"email": "a@b.c"}, Map{"name": "Ana"}, &u)
			if err != nil {
				t.Fatalf("FirstOrCreateMap: %v", err)
			}
			if u.ID != 9 {
				t.Fatalf("dest not populated from re-select: %+v", u)
			}
			if len(f.queries) != 3 {
				t.Fatalf("expected select, insert, re-select — got %v", f.queries)
			}
			if !strings.HasPrefix(f.queries[1], "INSERT INTO ") {
				t.Fatalf("second statement should be the INSERT: %q", f.queries[1])
			}
			// match + extra merged, timestamps stamped, sorted column order.
			for _, col := range []string{"created_at", "email", "name", "updated_at"} {
				if !strings.Contains(f.queries[1], col) {
					t.Fatalf("INSERT missing column %q: %q", col, f.queries[1])
				}
			}
		})
	}
}

func TestFirstOrCreateMapValidation(t *testing.T) {
	db, _ := newFakeDB(DriverPostgres)
	var u focUser
	if err := db.Table("users").FirstOrCreateMap(Map{}, nil, &u); err == nil {
		t.Fatalf("expected error for empty match map")
	}
	db2, _ := newFakeDB(DriverPostgres)
	if err := db2.Table("users").FirstOrCreateMap(Map{"email; --": "x"}, nil, &u); err == nil {
		t.Fatalf("expected error for unsafe match column")
	}
}

func TestUpdateOrCreateMapUpdates(t *testing.T) {
	for _, d := range dialects {
		t.Run(d.name, func(t *testing.T) {
			db, f := newFakeDB(d.drv, fakeResult{cols: []string{"?column?"}, rows: [][]driver.Value{{int64(1)}}})
			err := db.Table("settings").UpdateOrCreateMap(Map{"key": "theme"}, Map{"value": "dark"})
			if err != nil {
				t.Fatalf("UpdateOrCreateMap: %v", err)
			}
			if len(f.queries) != 2 {
				t.Fatalf("expected existence check + update, got %v", f.queries)
			}
			if !strings.Contains(f.queries[0], "SELECT 1 FROM ") || !strings.Contains(f.queries[0], "LIMIT 1") {
				t.Fatalf("existence check wrong: %q", f.queries[0])
			}
			upd := f.queries[1]
			if !strings.HasPrefix(upd, "UPDATE ") {
				t.Fatalf("second statement should be UPDATE: %q", upd)
			}
			keyQ, valQ := `"key"`, `"value"`
			if d.drv == DriverMySQL {
				keyQ, valQ = "`key`", "`value`"
			}
			if !strings.Contains(upd, valQ+" = ?") && !strings.Contains(upd, valQ+" = $") {
				t.Fatalf("UPDATE should set value: %q", upd)
			}
			if !strings.Contains(upd, "updated_at") {
				t.Fatalf("UPDATE should stamp updated_at: %q", upd)
			}
			if !strings.Contains(upd, "WHERE ("+keyQ+" = ") {
				t.Fatalf("UPDATE should be scoped to the match columns: %q", upd)
			}
		})
	}
}

func TestUpdateOrCreateMapInserts(t *testing.T) {
	db, f := newFakeDB(DriverPostgres, fakeResult{cols: []string{"?column?"}}) // no existing row
	err := db.Table("settings").UpdateOrCreateMap(Map{"key": "theme"}, Map{"value": "dark"})
	if err != nil {
		t.Fatalf("UpdateOrCreateMap: %v", err)
	}
	if len(f.queries) != 2 {
		t.Fatalf("expected existence check + insert, got %v", f.queries)
	}
	ins := f.queries[1]
	want := `INSERT INTO "settings" ("created_at", "key", "updated_at", "value") VALUES ($1, $2, $3, $4)`
	if ins != want {
		t.Fatalf("insert = %q, want %q", ins, want)
	}
}

func TestUpdateOrCreateMapValidation(t *testing.T) {
	db, _ := newFakeDB(DriverPostgres)
	if err := db.Table("settings").UpdateOrCreateMap(Map{}, Map{"v": 1}); err == nil {
		t.Fatalf("expected error for empty match map")
	}
	db2, _ := newFakeDB(DriverPostgres)
	if err := db2.Table("settings").UpdateOrCreateMap(Map{"k; --": 1}, Map{"v": 1}); err == nil {
		t.Fatalf("expected error for unsafe match column")
	}
}
