package database

// builder_ext.go adds the Laravel-parity query-builder surface: aggregates,
// atomic counters, bulk insert, upsert, soft-delete completions, nested where
// groups, IN-subqueries, chunked iteration, cursor pagination, ToSQL, and the
// map-based firstOrCreate/updateOrCreate helpers. Everything here follows the
// same rules as builder.go: identifiers are validated and quoted, terminal
// methods release the builder exactly once, and SQL is assembled with "?"
// placeholders that normalizePlaceholders rewrites per dialect.

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"
)

// quoteStrictColumn validates and quotes a "[table.]column" reference,
// rejecting "*" wildcards (valid in SELECT lists but never as a target column
// for aggregates, counters, cursors, or match keys).
func (b *Builder) quoteStrictColumn(col string) (string, bool) {
	if strings.Contains(col, "*") {
		return "", false
	}
	return b.quoteColumnRef(col)
}

// ─────────────────────────── Aggregates ────────────────────────────

// Sum executes SUM(col) over the current query and returns the result.
// Returns 0 when no rows match (SQL NULL). col is validated and quoted.
func (b *Builder) Sum(col string) (float64, error) { return b.aggregate("SUM", col) }

// Avg executes AVG(col) over the current query and returns the result.
// Returns 0 when no rows match (SQL NULL). col is validated and quoted.
func (b *Builder) Avg(col string) (float64, error) { return b.aggregate("AVG", col) }

// Min executes MIN(col) over the current query and returns the result.
// The column must be numeric — MIN over text or date columns cannot be
// represented as float64 and returns a conversion error. Returns 0 when no
// rows match (SQL NULL).
func (b *Builder) Min(col string) (float64, error) { return b.aggregate("MIN", col) }

// Max executes MAX(col) over the current query and returns the result.
// The column must be numeric — MAX over text or date columns cannot be
// represented as float64 and returns a conversion error. Returns 0 when no
// rows match (SQL NULL).
func (b *Builder) Max(col string) (float64, error) { return b.aggregate("MAX", col) }

// aggregate is the shared terminal for Sum/Avg/Min/Max, mirroring Count().
func (b *Builder) aggregate(fn, col string) (float64, error) {
	if b.released {
		return 0, errBuilderReleased
	}
	defer b.release()
	if b.err != nil {
		return 0, b.err
	}
	rawQ, rawA, err := b.buildAggregate(fn, col)
	if err != nil {
		return 0, err
	}
	query, args := b.normalizePlaceholders(rawQ, rawA...)
	rows, err := b.db.queryContext(b.ctx, query, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	if !rows.Next() {
		return 0, rows.Err()
	}
	// Scan into any first: Postgres NUMERIC arrives as []byte/string, MySQL
	// SUM as []byte or float64, and an empty result set as nil.
	var v any
	if err := rows.Scan(&v); err != nil {
		return 0, err
	}
	if v == nil {
		return 0, nil
	}
	var out float64
	if err := convertAssign(&out, v); err != nil {
		return 0, fmt.Errorf("database: %s(%s): %w", fn, col, err)
	}
	return out, nil
}

// buildAggregate builds the SELECT fn(col) statement for the current builder
// state. Ordering and paging are stripped — they don't affect a single-row
// aggregate and ORDER BY on a non-grouped aggregate is invalid SQL.
func (b *Builder) buildAggregate(fn, col string) (string, []any, error) {
	q, ok := b.quoteStrictColumn(col)
	if !ok {
		return "", nil, fmt.Errorf("database: %s: invalid or unsafe column %q", fn, col)
	}
	b.selects = append(b.selects[:0], fn+"("+q+")")
	b.orderBys = b.orderBys[:0]
	b.limit, b.offset = 0, 0
	query, args := b.buildSelect()
	return query, args, nil
}

// ─────────────────────── Increment / Decrement ─────────────────────

// Increment atomically adds by to col for all rows matching the WHERE clause:
//
//	UPDATE t SET col = col + ? WHERE ...
//
// The soft-delete scope is honored like Update. Like Delete/Update, it refuses
// to run without a WHERE clause — use WhereRaw("1=1") to hit all rows.
//
//	db.Table("posts").Where("id = ?", id).Increment("views", 1)
func (b *Builder) Increment(col string, by int) error { return b.addToColumn("Increment", col, by) }

// Decrement atomically subtracts by from col for all rows matching the WHERE
// clause. It is Increment with a negated amount, so the generated SQL is
// "SET col = col + ?" with a negative bind value.
func (b *Builder) Decrement(col string, by int) error { return b.addToColumn("Decrement", col, -by) }

func (b *Builder) addToColumn(op, col string, by int) error {
	if b.released {
		return errBuilderReleased
	}
	defer b.release()
	if b.err != nil {
		return b.err
	}
	rawQ, rawA, err := b.buildIncrement(op, col, by)
	if err != nil {
		return err
	}
	query, args := b.normalizePlaceholders(rawQ, rawA...)
	_, err = b.db.execContext(b.ctx, query, args...)
	return err
}

// buildIncrement builds the atomic counter UPDATE, mirroring buildUpdate's
// soft-delete scoping and Delete's no-WHERE guard.
func (b *Builder) buildIncrement(op, col string, by int) (string, []any, error) {
	if len(b.wheres) == 0 && b.rawSQL == "" {
		return "", nil, fmt.Errorf("database: %s called without WHERE clause — use WhereRaw(\"1=1\") to update all rows", op)
	}
	q, ok := b.quoteStrictColumn(col)
	if !ok {
		return "", nil, fmt.Errorf("database: %s: invalid or unsafe column %q", op, col)
	}
	where, wArgs := b.buildWhere()
	query := "UPDATE " + b.db.grammar.QuoteIdent(b.table) + " SET " + q + " = " + q + " + ?"
	args := append([]any{by}, wArgs...)
	if clause := b.combineWhere(where); clause != "" {
		query += " WHERE " + clause
	}
	return query, args, nil
}

// ─────────────────────────── Bulk insert ───────────────────────────

// InsertMaps inserts multiple rows in a multi-row VALUES statement (split into
// several, run in one transaction, past the 65535 bind-parameter limit).
// All rows must have exactly the same keys — a mismatched row is an error
// rather than a guess (a union of keys would silently insert NULL/zero values
// for the missing columns). Column order is sorted for determinism.
// "created_at"/"updated_at" are stamped on every row like InsertMap when not
// already present. Hooks are not called. Inserting an empty slice is a no-op.
func (b *Builder) InsertMaps(rows []map[string]any) error {
	if b.released {
		return errBuilderReleased
	}
	defer b.release()
	if b.err != nil {
		return b.err
	}
	if len(rows) == 0 {
		return nil
	}
	cols, vals, err := b.insertMapsRows(rows)
	if err != nil {
		return err
	}
	return b.execInsertMulti(cols, vals)
}

// insertMapsRows stamps timestamps and lays rows out in sorted column order,
// rejecting any row whose keys differ from the first.
func (b *Builder) insertMapsRows(rows []map[string]any) ([]string, [][]any, error) {
	now := time.Now().UTC()
	for _, r := range rows {
		if _, ok := r["created_at"]; !ok {
			r["created_at"] = now
		}
		if _, ok := r["updated_at"]; !ok {
			r["updated_at"] = now
		}
	}
	cols := make([]string, 0, len(rows[0]))
	for k := range rows[0] {
		cols = append(cols, k)
	}
	sort.Strings(cols)
	vals := make([][]any, len(rows))
	for i, r := range rows {
		if len(r) != len(cols) {
			return nil, nil, fmt.Errorf("database: InsertMaps: row %d has %d columns, want %d — all rows must share the same keys", i, len(r), len(cols))
		}
		row := make([]any, len(cols))
		for j, c := range cols {
			v, ok := r[c]
			if !ok {
				return nil, nil, fmt.Errorf("database: InsertMaps: row %d is missing column %q — all rows must share the same keys", i, c)
			}
			row[j] = v
		}
		vals[i] = row
	}
	return cols, vals, nil
}

// InsertMany inserts a slice of structs (or struct pointers) in a multi-row
// VALUES statement (split like InsertMaps when large), reusing the same field
// metadata as Insert.
// Auto-increment primary keys are skipped like Insert, and created_at /
// updated_at time.Time fields are stamped on each element.
//
// Unlike Insert, lifecycle hooks are NOT invoked and auto-increment IDs are
// NOT backfilled onto the structs (drivers only report the first inserted id)
// — use Insert per model when you need either.
func (b *Builder) InsertMany(src any) error {
	if b.released {
		return errBuilderReleased
	}
	defer b.release()
	if b.err != nil {
		return b.err
	}
	rv := reflect.ValueOf(src)
	for rv.Kind() == reflect.Ptr {
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Slice {
		return fmt.Errorf("database: InsertMany: src must be a slice of structs, got %T", src)
	}
	if rv.Len() == 0 {
		return nil
	}
	elemPtr := func(i int) (any, error) {
		e := rv.Index(i)
		if e.Kind() == reflect.Ptr {
			if e.IsNil() {
				return nil, fmt.Errorf("database: InsertMany: element %d is nil", i)
			}
			return e.Interface(), nil
		}
		if e.Kind() != reflect.Struct {
			return nil, fmt.Errorf("database: InsertMany: src must be a slice of structs, got element type %s", e.Type())
		}
		return e.Addr().Interface(), nil
	}

	first, err := elemPtr(0)
	if err != nil {
		return err
	}
	info := getStructInfo(first)
	firstCols, firstVals := info.insertable(first)
	if len(firstCols) == 0 {
		return fmt.Errorf("database: InsertMany: no columns to insert")
	}
	// insertable iterates a map, so its column order differs per call — fix a
	// sorted order once and rebuild every row (including the first) against it.
	cols := append([]string(nil), firstCols...)
	sort.Strings(cols)
	order := func(rowCols []string, rowVals []any) ([]any, error) {
		m := make(map[string]any, len(rowCols))
		for i, c := range rowCols {
			m[c] = rowVals[i]
		}
		out := make([]any, len(cols))
		for i, c := range cols {
			v, ok := m[c]
			if !ok {
				return nil, fmt.Errorf("database: InsertMany: element missing column %q", c)
			}
			out[i] = v
		}
		return out, nil
	}

	vals := make([][]any, rv.Len())
	if vals[0], err = order(firstCols, firstVals); err != nil {
		return err
	}
	for i := 1; i < rv.Len(); i++ {
		p, err := elemPtr(i)
		if err != nil {
			return err
		}
		c, v := info.insertable(p)
		if vals[i], err = order(c, v); err != nil {
			return err
		}
	}
	return b.execInsertMulti(cols, vals)
}

// execInsertMulti runs a multi-row INSERT, split into statements that stay
// within maxBindParams. When it takes more than one statement they run in one
// transaction (a savepoint inside an existing one) so the insert stays
// all-or-nothing like a single statement.
func (b *Builder) execInsertMulti(cols []string, vals [][]any) error {
	per := max(1, maxBindParams/len(cols))
	exec := func(db *DB, rows [][]any) error {
		query, args := b.buildInsertMulti(cols, rows)
		query, args = b.normalizePlaceholders(query, args...)
		_, err := db.execContext(b.ctx, query, args...)
		return err
	}
	if len(vals) <= per {
		return exec(b.db, vals)
	}
	return b.db.TransactionContext(b.ctx, func(tx *DB) error {
		for len(vals) > 0 {
			n := min(len(vals), per)
			if err := exec(tx, vals[:n]); err != nil {
				return err
			}
			vals = vals[n:]
		}
		return nil
	})
}

// buildInsertMulti assembles a multi-row INSERT ... VALUES (...), (...), ...
// statement, quoting every column identifier.
func (b *Builder) buildInsertMulti(cols []string, rows [][]any) (string, []any) {
	quotedCols := make([]string, len(cols))
	placeholders := make([]string, len(cols))
	for i, c := range cols {
		quotedCols[i] = b.db.grammar.QuoteIdent(c)
		placeholders[i] = "?"
	}
	rowPH := "(" + strings.Join(placeholders, ", ") + ")"

	var sb strings.Builder
	sb.WriteString("INSERT INTO ")
	sb.WriteString(b.db.grammar.QuoteIdent(b.table))
	sb.WriteString(" (")
	sb.WriteString(strings.Join(quotedCols, ", "))
	sb.WriteString(") VALUES ")
	args := make([]any, 0, len(rows)*len(cols))
	for i, row := range rows {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString(rowPH)
		args = append(args, row...)
	}
	return sb.String(), args
}

// ─────────────────────────────── Upsert ────────────────────────────

// UpsertMap inserts data, updating updateCols instead when a row already
// exists. Dialect handling:
//
//   - Postgres: INSERT ... ON CONFLICT (conflictCols) DO UPDATE SET
//     col = EXCLUDED.col. conflictCols must name a unique index/constraint.
//   - MySQL: INSERT ... ON DUPLICATE KEY UPDATE col = VALUES(col).
//     conflictCols are IGNORED — MySQL always resolves against whatever
//     unique key the row collides with.
//
// Every identifier (data keys, conflictCols, updateCols) is validated and
// quoted; updateCols must be a subset of data's keys since the update
// references the inserted values. created_at/updated_at are stamped like
// InsertMap when absent.
//
//	db.Table("settings").UpsertMap(
//		database.Map{"key": "theme", "value": "dark"},
//		[]string{"key"}, []string{"value", "updated_at"})
func (b *Builder) UpsertMap(data map[string]any, conflictCols []string, updateCols []string) error {
	if b.released {
		return errBuilderReleased
	}
	defer b.release()
	if b.err != nil {
		return b.err
	}
	rawQ, rawA, err := b.buildUpsertMap(data, conflictCols, updateCols)
	if err != nil {
		return err
	}
	query, args := b.normalizePlaceholders(rawQ, rawA...)
	_, err = b.db.execContext(b.ctx, query, args...)
	return err
}

func (b *Builder) buildUpsertMap(data map[string]any, conflictCols, updateCols []string) (string, []any, error) {
	if len(data) == 0 {
		return "", nil, fmt.Errorf("database: UpsertMap: no columns to insert")
	}
	if len(updateCols) == 0 {
		return "", nil, fmt.Errorf("database: UpsertMap: at least one update column is required")
	}
	now := time.Now().UTC()
	if _, ok := data["created_at"]; !ok {
		data["created_at"] = now
	}
	if _, ok := data["updated_at"]; !ok {
		data["updated_at"] = now
	}
	for _, c := range conflictCols {
		if !isSafeIdentSegment(c) {
			return "", nil, fmt.Errorf("database: UpsertMap: invalid or unsafe conflict column %q", c)
		}
	}
	for _, c := range updateCols {
		if !isSafeIdentSegment(c) {
			return "", nil, fmt.Errorf("database: UpsertMap: invalid or unsafe update column %q", c)
		}
		if _, ok := data[c]; !ok {
			return "", nil, fmt.Errorf("database: UpsertMap: update column %q is not among the inserted columns", c)
		}
	}
	cols := make([]string, 0, len(data))
	for k := range data {
		if !isSafeIdentSegment(k) {
			return "", nil, fmt.Errorf("database: UpsertMap: invalid or unsafe column %q", k)
		}
		cols = append(cols, k)
	}
	sort.Strings(cols)
	vals := make([]any, len(cols))
	for i, k := range cols {
		vals[i] = data[k]
	}
	query, args := b.buildInsert(cols, vals)

	sets := make([]string, len(updateCols))
	switch b.db.driver {
	case DriverPostgres:
		if len(conflictCols) == 0 {
			return "", nil, fmt.Errorf("database: UpsertMap: Postgres requires at least one conflict column")
		}
		quoted := make([]string, len(conflictCols))
		for i, c := range conflictCols {
			quoted[i] = b.db.grammar.QuoteIdent(c)
		}
		for i, c := range updateCols {
			q := b.db.grammar.QuoteIdent(c)
			sets[i] = q + " = EXCLUDED." + q
		}
		query += " ON CONFLICT (" + strings.Join(quoted, ", ") + ") DO UPDATE SET " + strings.Join(sets, ", ")
	default: // MySQL
		for i, c := range updateCols {
			q := b.db.grammar.QuoteIdent(c)
			sets[i] = q + " = VALUES(" + q + ")"
		}
		query += " ON DUPLICATE KEY UPDATE " + strings.Join(sets, ", ")
	}
	return query, args, nil
}

// ─────────────────── Soft-delete completions ───────────────────────

// OnlyTrashed scopes the query to soft-deleted rows only (deleted_at IS NOT
// NULL). It implies SoftDelete() and takes precedence over WithTrashed().
//
//	db.Table("posts").OnlyTrashed().All(&trashed)
func (b *Builder) OnlyTrashed() *Builder {
	b.softDelete = true
	b.onlyTrashed = true
	return b
}

// Restore un-deletes soft-deleted rows matching the WHERE clause by setting
// deleted_at back to NULL. The statement is automatically scoped to trashed
// rows (deleted_at IS NOT NULL), so live rows are never touched. Like
// Delete/Update it refuses to run without a WHERE clause — use
// WhereRaw("1=1") to restore all trashed rows.
//
//	db.Table("posts").Where("id = ?", id).Restore()
func (b *Builder) Restore() error {
	if b.released {
		return errBuilderReleased
	}
	defer b.release()
	if b.err != nil {
		return b.err
	}
	rawQ, rawA, err := b.buildRestore()
	if err != nil {
		return err
	}
	query, args := b.normalizePlaceholders(rawQ, rawA...)
	_, err = b.db.execContext(b.ctx, query, args...)
	return err
}

func (b *Builder) buildRestore() (string, []any, error) {
	if len(b.wheres) == 0 && b.rawSQL == "" {
		return "", nil, fmt.Errorf("database: Restore called without WHERE clause — use WhereRaw(\"1=1\") to restore all rows")
	}
	// Restore only makes sense on trashed rows: force the IS NOT NULL scope so
	// the default "deleted_at IS NULL" guard can't turn this into a no-op.
	b.softDelete = true
	b.withTrashed = false
	b.onlyTrashed = true
	query, args := b.buildUpdate([]string{"deleted_at"}, []any{nil})
	return query, args, nil
}

// ─────────────────────── Nested where groups ───────────────────────

// WhereGroup adds a parenthesized group of conditions joined to the previous
// clauses with AND. fn receives a fresh builder whose Where/OrWhere/WhereIn/
// etc. calls are collected and rendered inside the parentheses.
//
//	db.Table("users").
//		Where("active = ?", true).
//		WhereGroup(func(g *database.Builder) {
//			g.Where("role = ?", "admin").OrWhere("role = ?", "owner")
//		})
//	// WHERE (active = ?) AND ((role = ?) OR (role = ?))
func (b *Builder) WhereGroup(fn func(*Builder)) *Builder { return b.whereGroup(fn, false) }

// OrWhereGroup adds a parenthesized group of conditions joined to the previous
// clauses with OR. See WhereGroup.
func (b *Builder) OrWhereGroup(fn func(*Builder)) *Builder { return b.whereGroup(fn, true) }

func (b *Builder) whereGroup(fn func(*Builder), or bool) *Builder {
	if fn == nil {
		return b
	}
	g := builderPool.Get().(*Builder)
	g.reset()
	g.db = b.db
	g.ctx = b.ctx
	g.table = b.table
	fn(g)
	if g.released {
		// fn called a terminal method on the group builder, which already
		// returned it to the pool — releasing it again would put the same
		// builder in the pool twice. Fail closed and leave it alone.
		b.setErr("database: WhereGroup: the group builder must only collect Where clauses — do not call terminal methods on it")
		return b
	}
	if g.err != nil {
		b.setErr("database: WhereGroup: %w", g.err)
	}
	// buildWhere allocates fresh clause/args slices, so they remain valid
	// after g goes back to the pool.
	clause, args := g.buildWhere()
	g.release()
	if clause == "" {
		return b
	}
	b.wheres = append(b.wheres, whereClause{clause: clause, args: args, or: or})
	return b
}

// ────────────────────────── IN sub-queries ─────────────────────────

// WhereInSub adds "col IN (SELECT ...)" using sub as the sub-query.
//
// WhereInSub CONSUMES sub: the sub-builder is rendered immediately and
// released back to the pool, so it must not be used (or released) again after
// this call. Placeholders from the sub-query are merged into the outer query
// and normalized together at execution time.
//
//	sub := db.Table("orders").Select("user_id").Where("total > ?", 100)
//	db.Table("users").WhereInSub("id", sub).All(&users)
func (b *Builder) WhereInSub(col string, sub *Builder) *Builder {
	if sub == nil {
		b.setErr("database: WhereInSub: nil sub-query builder")
		return b
	}
	if sub.released {
		b.setErr("database: WhereInSub: sub-query builder already executed and released")
		return b
	}
	if sub.err != nil {
		b.setErr("database: WhereInSub: %w", sub.err)
		sub.release()
		return b
	}
	q, ok := b.quoteStrictColumn(col)
	if !ok {
		b.setErr("database: WhereInSub: invalid or unsafe column %q", col)
		sub.release()
		return b
	}
	subQ, subA := sub.buildSelect()
	// Copy the args before the sub-builder returns to the pool: on the raw
	// path buildSelect hands back the builder's own slice.
	args := append([]any(nil), subA...)
	sub.release()
	b.wheres = append(b.wheres, whereClause{clause: q + " IN (" + subQ + ")", args: args})
	return b
}

// ──────────────────────────── Chunking ─────────────────────────────

// Chunk iterates the query in LIMIT/OFFSET batches of size rows, invoking fn
// for each batch until the result set is exhausted or fn returns an error
// (which stops iteration and is returned). An ORDER BY is required — without
// a deterministic order, OFFSET pagination can skip or repeat rows.
//
// Rows written while chunking runs can still shift offsets between batches;
// prefer ChunkByID when the table has a numeric id column.
func (b *Builder) Chunk(size int, fn func(batch []map[string]any) error) error {
	if b.released {
		return errBuilderReleased
	}
	defer b.release()
	if b.err != nil {
		return b.err
	}
	if size < 1 {
		return fmt.Errorf("database: Chunk: size must be at least 1, got %d", size)
	}
	if b.rawSQL != "" {
		return fmt.Errorf("database: Chunk does not support Raw builders — use Table() with Where/Join instead")
	}
	if len(b.orderBys) == 0 {
		return fmt.Errorf("database: Chunk requires an ORDER BY for deterministic batches — add OrderBy(...) first")
	}
	offset := b.offset
	for {
		b.limit = size
		b.offset = offset
		batch, err := b.fetchChunk()
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		if err := fn(batch); err != nil {
			return err
		}
		if len(batch) < size {
			return nil
		}
		offset += size
	}
}

// ChunkByID iterates the query in keyset batches — WHERE id > last ORDER BY
// id LIMIT size — which stays correct and fast even when rows are inserted or
// deleted mid-iteration. The table must have a column named "id" with a
// sortable, unique value; any ORDER BY set on the builder is replaced by
// "id ASC".
func (b *Builder) ChunkByID(size int, fn func(batch []map[string]any) error) error {
	if b.released {
		return errBuilderReleased
	}
	defer b.release()
	if b.err != nil {
		return b.err
	}
	if size < 1 {
		return fmt.Errorf("database: ChunkByID: size must be at least 1, got %d", size)
	}
	if b.rawSQL != "" {
		return fmt.Errorf("database: ChunkByID does not support Raw builders — use Table() with Where/Join instead")
	}
	idQ := b.db.grammar.QuoteIdent("id")
	b.orderBys = append(b.orderBys[:0], idQ+" ASC")
	b.limit = size
	b.offset = 0
	b.groupOrWheres()
	baseWheres := len(b.wheres)
	var lastID any
	for {
		b.wheres = b.wheres[:baseWheres]
		if lastID != nil {
			b.wheres = append(b.wheres, whereClause{clause: idQ + " > ?", args: []any{lastID}})
		}
		batch, err := b.fetchChunk()
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		last, ok := batch[len(batch)-1]["id"]
		if !ok || last == nil {
			return fmt.Errorf("database: ChunkByID: result rows have no %q column — select it or use Chunk", "id")
		}
		lastID = last
		if err := fn(batch); err != nil {
			return err
		}
		if len(batch) < size {
			return nil
		}
	}
}

// fetchChunk runs the current SELECT and scans the batch into maps.
func (b *Builder) fetchChunk() ([]map[string]any, error) {
	rawQ, rawA := b.buildSelect()
	query, args := b.normalizePlaceholders(rawQ, rawA...)
	rows, err := b.db.queryContext(b.ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var batch []map[string]any
	if err := scanRows(rows, &batch); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return batch, nil
}

// ─────────────────────── Cursor pagination ─────────────────────────

// CursorPaginate performs single-column keyset pagination: WHERE col > after
// ORDER BY col ASC LIMIT perPage+1. dest must be a pointer to a slice (of
// structs or map[string]any) and receives at most perPage rows. When more
// rows exist, the col value of the last returned row is returned as
// nextCursor — pass it as after on the next call. nextCursor is nil on the
// final page. Pass after == nil for the first page.
//
// col must be unique (or effectively unique) for stable pagination, and is
// validated and quoted like every other identifier.
//
//	next, err := db.Table("posts").CursorPaginate("id", nil, 20, &posts)
func (b *Builder) CursorPaginate(col string, after any, perPage int, dest any) (any, error) {
	if b.released {
		return nil, errBuilderReleased
	}
	defer b.release()
	if b.err != nil {
		return nil, b.err
	}
	if b.rawSQL != "" {
		return nil, fmt.Errorf("database: CursorPaginate does not support Raw builders — use Table() with Where/Join instead")
	}
	q, ok := b.quoteStrictColumn(col)
	if !ok {
		return nil, fmt.Errorf("database: CursorPaginate: invalid or unsafe column %q", col)
	}
	if perPage < 1 {
		perPage = 15
	}
	if after != nil {
		b.groupOrWheres()
		b.wheres = append(b.wheres, whereClause{clause: q + " > ?", args: []any{after}})
	}
	b.orderBys = append(b.orderBys[:0], q+" ASC")
	b.limit = perPage + 1
	b.offset = 0

	rawQ, rawA := b.buildSelect()
	query, args := b.normalizePlaceholders(rawQ, rawA...)
	rows, err := b.db.queryContext(b.ctx, query, args...)
	if err != nil {
		return nil, err
	}
	if err := scanRows(rows, dest); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	rv := reflect.ValueOf(dest)
	for rv.Kind() == reflect.Ptr {
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Slice {
		return nil, fmt.Errorf("database: CursorPaginate: dest must be a pointer to a slice, got %T", dest)
	}
	var next any
	if rv.Len() > perPage {
		rv.Set(rv.Slice(0, perPage))
		next, err = cursorValue(rv.Index(perPage-1), col)
		if err != nil {
			return nil, err
		}
	}
	if len(b.withs) > 0 {
		if err := b.db.LoadContext(b.ctx, dest, b.withs...); err != nil {
			return nil, err
		}
	}
	return next, nil
}

// cursorValue extracts the cursor column's value from the last row of a page,
// supporting both map and struct destination elements.
func cursorValue(elem reflect.Value, col string) (any, error) {
	if i := strings.LastIndexByte(col, '.'); i >= 0 {
		col = col[i+1:]
	}
	for elem.Kind() == reflect.Ptr {
		if elem.IsNil() {
			return nil, fmt.Errorf("database: CursorPaginate: nil row element")
		}
		elem = elem.Elem()
	}
	if m, ok := elem.Interface().(map[string]any); ok {
		v, ok := m[col]
		if !ok {
			return nil, fmt.Errorf("database: CursorPaginate: column %q not present in result rows", col)
		}
		return v, nil
	}
	if elem.Kind() == reflect.Struct {
		info := getStructInfo(elem.Interface())
		idx, ok := info.fields[col]
		if !ok {
			return nil, fmt.Errorf("database: CursorPaginate: no struct field mapped to column %q", col)
		}
		return elem.FieldByIndex(idx).Interface(), nil
	}
	return nil, fmt.Errorf("database: CursorPaginate: unsupported destination element type %s", elem.Type())
}

// ────────────────────────────── ToSQL ──────────────────────────────

// ToSQL returns the SELECT statement and bind arguments the builder would
// execute, with dialect-native placeholders, WITHOUT executing it and WITHOUT
// releasing the builder — it can be called mid-chain for debugging/logging
// and then followed by a terminal method.
//
//	q, args, _ := db.Table("users").Where("active = ?", true).ToSQL()
func (b *Builder) ToSQL() (string, []any, error) {
	if b.released {
		return "", nil, errBuilderReleased
	}
	if b.err != nil {
		return "", nil, b.err
	}
	rawQ, rawA := b.buildSelect()
	query, args := b.normalizePlaceholders(rawQ, rawA...)
	return query, args, nil
}

// ──────────────── firstOrCreate / updateOrCreate ───────────────────

// FirstOrCreateMap finds the first row matching all match columns and scans
// it into dest. If no row matches, it inserts match merged with extra (extra
// wins on key collisions, timestamps stamped like InsertMap) and re-selects
// the row into dest so database defaults and generated ids are populated.
//
// NOT atomic: a concurrent insert between the SELECT and the INSERT can
// create a duplicate (or make the INSERT fail on a unique index). For an
// atomic guarantee, add a unique index over the match columns and use
// UpsertMap instead.
func (b *Builder) FirstOrCreateMap(match Map, extra Map, dest any) error {
	if b.released {
		return errBuilderReleased
	}
	defer b.release()
	if b.err != nil {
		return b.err
	}
	if b.rawSQL != "" {
		return fmt.Errorf("database: FirstOrCreateMap does not support Raw builders")
	}
	if err := b.applyMatchWheres("FirstOrCreateMap", match); err != nil {
		return err
	}
	found, err := b.selectOneInto(dest)
	if err != nil {
		return err
	}
	if found {
		return nil
	}
	data := make(map[string]any, len(match)+len(extra)+2)
	for k, v := range match {
		data[k] = v
	}
	for k, v := range extra {
		data[k] = v
	}
	if err := b.execInsertMap(data); err != nil {
		return err
	}
	found, err = b.selectOneInto(dest)
	if err != nil {
		return err
	}
	if !found {
		// Race window: the row vanished between our INSERT and re-SELECT.
		return ErrNotFound
	}
	return nil
}

// UpdateOrCreateMap updates values on the first row matching all match
// columns, or inserts match merged with values when no row matches. The
// UPDATE stamps updated_at (when not supplied) and the INSERT stamps both
// timestamps, mirroring InsertMap.
//
// NOT atomic: a concurrent writer between the existence check and the write
// can race. For an atomic guarantee, add a unique index over the match
// columns and use UpsertMap instead.
func (b *Builder) UpdateOrCreateMap(match Map, values Map) error {
	if b.released {
		return errBuilderReleased
	}
	defer b.release()
	if b.err != nil {
		return b.err
	}
	if b.rawSQL != "" {
		return fmt.Errorf("database: UpdateOrCreateMap does not support Raw builders")
	}
	if err := b.applyMatchWheres("UpdateOrCreateMap", match); err != nil {
		return err
	}

	// Existence check (SELECT 1 ... LIMIT 1) with the match scope.
	b.selects = append(b.selects[:0], "1")
	b.limit = 1
	rawQ, rawA := b.buildSelect()
	query, args := b.normalizePlaceholders(rawQ, rawA...)
	rows, err := b.db.queryContext(b.ctx, query, args...)
	if err != nil {
		return err
	}
	exists := rows.Next()
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	if exists {
		data := make(map[string]any, len(values)+1)
		for k, v := range values {
			data[k] = v
		}
		if _, ok := data["updated_at"]; !ok {
			data["updated_at"] = time.Now().UTC()
		}
		cols := sortedKeys(data)
		vals := make([]any, len(cols))
		for i, k := range cols {
			vals[i] = data[k]
		}
		uq, ua := b.buildUpdate(cols, vals)
		uq, ua = b.normalizePlaceholders(uq, ua...)
		_, err := b.db.execContext(b.ctx, uq, ua...)
		return err
	}

	data := make(map[string]any, len(match)+len(values)+2)
	for k, v := range match {
		data[k] = v
	}
	for k, v := range values {
		data[k] = v
	}
	return b.execInsertMap(data)
}

// applyMatchWheres validates each match column and appends "col = ?" clauses.
func (b *Builder) applyMatchWheres(op string, match Map) error {
	if len(match) == 0 {
		return fmt.Errorf("database: %s: match map must not be empty", op)
	}
	b.groupOrWheres()
	for _, k := range sortedKeys(match) {
		q, ok := b.quoteStrictColumn(k)
		if !ok {
			return fmt.Errorf("database: %s: invalid or unsafe match column %q", op, k)
		}
		b.wheres = append(b.wheres, whereClause{clause: q + " = ?", args: []any{match[k]}})
	}
	return nil
}

// selectOneInto runs the current query with LIMIT 1 and scans the row into
// dest, reporting whether a row was found. Mirrors First without releasing.
func (b *Builder) selectOneInto(dest any) (bool, error) {
	b.limit = 1
	rawQ, rawA := b.buildSelect()
	query, args := b.normalizePlaceholders(rawQ, rawA...)
	rows, err := b.db.queryContext(b.ctx, query, args...)
	if err != nil {
		return false, err
	}
	if !rows.Next() {
		err := rows.Err()
		_ = rows.Close()
		return false, err
	}
	if err := scanRow(rows, dest); err != nil {
		_ = rows.Close()
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	return true, callHook(dest, hookAfterFind, b.db)
}

// execInsertMap stamps timestamps and executes a single-row INSERT from a
// map, mirroring InsertMap without releasing the builder.
func (b *Builder) execInsertMap(data map[string]any) error {
	now := time.Now().UTC()
	if _, ok := data["created_at"]; !ok {
		data["created_at"] = now
	}
	if _, ok := data["updated_at"]; !ok {
		data["updated_at"] = now
	}
	cols := sortedKeys(data)
	vals := make([]any, len(cols))
	for i, k := range cols {
		vals[i] = data[k]
	}
	query, args := b.buildInsert(cols, vals)
	query, args = b.normalizePlaceholders(query, args...)
	_, err := b.db.execContext(b.ctx, query, args...)
	return err
}

// sortedKeys returns the map's keys in sorted order for deterministic SQL.
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
