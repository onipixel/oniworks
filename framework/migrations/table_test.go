package migrations

import (
	"strings"
	"testing"
)

func buildTable(driver string, fn func(*Table)) *Table {
	t := newTable("posts", driver)
	fn(t)
	return t
}

// TestMySQLForeignKeyRendered is the regression for MySQL FK parity: MySQL
// ignores inline REFERENCES on a column definition, so createSQL must emit a
// table-level FOREIGN KEY constraint. Postgres keeps its inline REFERENCES.
func TestMySQLForeignKeyRendered(t *testing.T) {
	def := func(tb *Table) {
		tb.ID()
		tb.ForeignKey("user_id", "users", "id").OnDelete("CASCADE")
	}

	mysql := buildTable("mysql", def).createSQL()
	want := "FOREIGN KEY (`user_id`) REFERENCES `users`(`id`) ON DELETE CASCADE"
	if !strings.Contains(mysql, want) {
		t.Errorf("mysql createSQL missing table-level FK constraint.\nwant substring: %s\ngot:\n%s", want, mysql)
	}

	pg := buildTable("postgres", def).createSQL()
	wantPg := `REFERENCES "users"("id") ON DELETE CASCADE`
	if !strings.Contains(pg, wantPg) {
		t.Errorf("postgres createSQL missing inline FK.\nwant substring: %s\ngot:\n%s", wantPg, pg)
	}
	if strings.Contains(pg, "FOREIGN KEY") {
		t.Errorf("postgres createSQL unexpectedly emits a table-level FOREIGN KEY (would duplicate the inline REFERENCES):\n%s", pg)
	}
}

// TestMySQLForeignKeyWithoutOnDelete: the constraint renders without a
// trailing ON DELETE clause when no action was set.
func TestMySQLForeignKeyWithoutOnDelete(t *testing.T) {
	sql := buildTable("mysql", func(tb *Table) {
		tb.ID()
		tb.ForeignKey("user_id", "users", "id")
	}).createSQL()
	if !strings.Contains(sql, "FOREIGN KEY (`user_id`) REFERENCES `users`(`id`)") {
		t.Errorf("missing FK constraint:\n%s", sql)
	}
	if strings.Contains(sql, "ON DELETE") {
		t.Errorf("unexpected ON DELETE clause:\n%s", sql)
	}
}

func TestQuoteIdentEscaping(t *testing.T) {
	cases := []struct {
		driver, in, want string
	}{
		{"postgres", `us"ers`, `"us""ers"`},
		{"postgres", "users", `"users"`},
		{"mysql", "us`ers", "`us``ers`"},
		{"mysql", "users", "`users`"},
	}
	for _, c := range cases {
		if got := quoteIdent(c.driver, c.in); got != c.want {
			t.Errorf("quoteIdent(%s, %q) = %s, want %s", c.driver, c.in, got, c.want)
		}
	}
}

// TestCreateSQLEscapesIdentifiers: crafted table/column names cannot break out
// of the identifier quoting in generated DDL.
func TestCreateSQLEscapesIdentifiers(t *testing.T) {
	tbl := newTable("evil`tbl", "mysql")
	tbl.String("bad`col").Nullable()
	sql := tbl.createSQL()
	if !strings.Contains(sql, "`evil``tbl`") {
		t.Errorf("table name backtick not doubled:\n%s", sql)
	}
	if !strings.Contains(sql, "`bad``col`") {
		t.Errorf("column name backtick not doubled:\n%s", sql)
	}

	ptbl := newTable(`evil"tbl`, "postgres")
	ptbl.String(`bad"col`).Nullable()
	psql := ptbl.createSQL()
	if !strings.Contains(psql, `"evil""tbl"`) {
		t.Errorf("pg table name quote not doubled:\n%s", psql)
	}
	if !strings.Contains(psql, `"bad""col"`) {
		t.Errorf("pg column name quote not doubled:\n%s", psql)
	}
}

// TestDefaultStringEscaped: string Default values double embedded single
// quotes so the literal cannot terminate early.
func TestDefaultStringEscaped(t *testing.T) {
	c := &Column{name: "note", kind: "string"}
	c.Default("it's a 'test'")
	want := "'it''s a ''test'''"
	if c.def != want {
		t.Errorf("Default escaping: got %s, want %s", c.def, want)
	}

	c2 := &Column{name: "ok", kind: "bool"}
	c2.Default(true)
	if c2.def != "TRUE" {
		t.Errorf("bool default: got %s", c2.def)
	}
	c3 := &Column{name: "n", kind: "int"}
	c3.Default(42)
	if c3.def != "42" {
		t.Errorf("int default: got %s", c3.def)
	}
}

// TestIndexSQLQuoting covers Table.indexSQL and TableModifier.indexSQL
// (composite join + identifier quoting on both dialects).
func TestIndexSQLQuoting(t *testing.T) {
	tbl := newTable("users", "mysql")
	tbl.Index("a", "b")
	got := tbl.indexSQL()
	if len(got) != 1 || got[0] != "CREATE INDEX `idx_users_a_b` ON `users` (`a`, `b`)" {
		t.Errorf("mysql index sql: %v", got)
	}

	ptbl := newTable("users", "postgres")
	ptbl.UniqueIndex("a", "b")
	pgot := ptbl.indexSQL()
	if len(pgot) != 1 || pgot[0] != `CREATE UNIQUE INDEX IF NOT EXISTS "idx_users_a_b" ON "users" ("a", "b")` {
		t.Errorf("postgres index sql: %v", pgot)
	}

	tm := &TableModifier{table: "users", driver: "mysql"}
	tm.AddIndex("x", "y")
	if len(tm.stmts) != 1 || tm.stmts[0] != "CREATE INDEX `idx_users_x_y` ON `users` (`x`, `y`)" {
		t.Errorf("modifier index sql: %v", tm.stmts)
	}
}

// TestAddColumnSQL: TableModifier.AddColumn emits ALTER TABLE ... ADD COLUMN
// with quoted identifiers on both dialects.
func TestAddColumnSQL(t *testing.T) {
	col := &Column{name: "age", kind: "int"}
	col.Nullable()

	tm := &TableModifier{table: "users", driver: "mysql"}
	tm.AddColumn(col)
	if len(tm.stmts) != 1 || tm.stmts[0] != "ALTER TABLE `users` ADD COLUMN `age` INT" {
		t.Errorf("mysql add column: %v", tm.stmts)
	}

	ptm := &TableModifier{table: "users", driver: "postgres"}
	ptm.AddColumn(col)
	if len(ptm.stmts) != 1 || ptm.stmts[0] != `ALTER TABLE "users" ADD COLUMN "age" INTEGER` {
		t.Errorf("postgres add column: %v", ptm.stmts)
	}
}

// TestDropAndRenameQuoting covers Schema.dropSQL and RenameTable escaping.
func TestDropAndRenameQuoting(t *testing.T) {
	s := newSchema(nil, "mysql")
	s.DropIfExists("evil`tbl")
	s.RenameTable("a`b", "c")
	if s.stmts[0] != "DROP TABLE IF EXISTS `evil``tbl`" {
		t.Errorf("dropSQL: %s", s.stmts[0])
	}
	if s.stmts[1] != "RENAME TABLE `a``b` TO `c`" {
		t.Errorf("rename: %s", s.stmts[1])
	}

	p := newSchema(nil, "postgres")
	p.Drop(`x"y`)
	if p.stmts[0] != `DROP TABLE "x""y" CASCADE` {
		t.Errorf("pg dropSQL: %s", p.stmts[0])
	}
}
