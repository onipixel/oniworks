package database

import (
	"fmt"
	"strings"
)

// Grammar generates database-dialect-specific SQL fragments.
//
// DDL generation (CREATE TABLE, ALTER TABLE, indexes) lives in the
// framework/migrations package; this interface only covers the fragments the
// query builder needs at runtime.
type Grammar interface {
	// Placeholder returns the n-th positional bind placeholder ($1, $2 for
	// Postgres; ? for MySQL).
	Placeholder(n int) string
	// QuoteIdent quotes an identifier, doubling embedded quote characters.
	QuoteIdent(s string) string
}

// ─────────────────────────── PostgreSQL ───────────────────────────

type postgresGrammar struct{}

func (postgresGrammar) Placeholder(n int) string {
	if n <= 0 {
		return "?"
	}
	return fmt.Sprintf("$%d", n)
}

func (postgresGrammar) QuoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// ─────────────────────────── MySQL/MariaDB ────────────────────────

type mysqlGrammar struct{}

func (mysqlGrammar) Placeholder(_ int) string { return "?" }

func (mysqlGrammar) QuoteIdent(s string) string {
	return "`" + strings.ReplaceAll(s, "`", "``") + "`"
}
