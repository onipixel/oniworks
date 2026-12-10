package database

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"strings"
)

// loadRelation loads one named relationship on dest (pointer to struct or slice of structs).
// It fires exactly one batch SQL query using WHERE foreign_key IN (...).
func loadRelation(ctx context.Context, db *DB, dest any, relationName string) error {
	rv := reflect.ValueOf(dest)
	for rv.Kind() == reflect.Ptr {
		rv = rv.Elem()
	}

	// Determine the parent elem type
	var elemType reflect.Type
	isSlice := rv.Kind() == reflect.Slice
	if isSlice {
		elemType = rv.Type().Elem()
		if elemType.Kind() == reflect.Ptr {
			elemType = elemType.Elem()
		}
	} else {
		elemType = rv.Type()
	}

	info := getStructInfo(reflect.New(elemType).Interface())
	rel, ok := info.relations[relationName]
	if !ok {
		return fmt.Errorf("database: relation %q not found on %s", relationName, elemType.Name())
	}

	switch rel.kind {
	case "has_many":
		return loadHasMany(ctx, db, rv, isSlice, rel, info)
	case "belongs_to":
		return loadBelongsTo(ctx, db, rv, isSlice, rel, info)
	case "many_to_many":
		return loadManyToMany(ctx, db, rv, isSlice, rel, info)
	default:
		return fmt.Errorf("database: unknown relation kind %q", rel.kind)
	}
}

// loadHasMany: parent has many related rows (e.g. User has many Posts).
// Query: SELECT * FROM posts WHERE user_id IN (1,2,3,...)
func loadHasMany(ctx context.Context, db *DB, rv reflect.Value, isSlice bool, rel relationDef, info *structInfo) error {
	// Collect parent PKs
	parentPKs := collectPKs(rv, isSlice, info)
	if len(parentPKs) == 0 {
		return nil
	}

	query := fmt.Sprintf("SELECT * FROM %s WHERE %s IN (",
		db.grammar.QuoteIdent(rel.table),
		db.grammar.QuoteIdent(rel.foreignKey),
	)

	// Build a map from FK value → []relatedRow
	related := make(map[any][]reflect.Value)
	if err := queryInChunks(ctx, db, query, parentPKs, func(rows *sql.Rows) error {
		return buildFKMap(rows, rel.foreignKey, nil, rel.elemType, related)
	}); err != nil {
		return err
	}

	// Assign related rows back to parent structs
	assignHasMany(rv, isSlice, info, rel, related)
	return nil
}

// loadBelongsTo: parent owns a FK pointing to related (e.g. Post belongs to User).
// Query: SELECT * FROM roles WHERE id IN (1,2,3,...) [one query, not N]
func loadBelongsTo(ctx context.Context, db *DB, rv reflect.Value, isSlice bool, rel relationDef, info *structInfo) error {
	fkIdx, ok := info.fields[rel.foreignKey]
	if !ok {
		return fmt.Errorf("database: BelongsTo: foreign key %q not found on parent", rel.foreignKey)
	}

	// Collect FK values (normalized so an int FK matches an int64 PK)
	var fkVals []any
	fkSet := make(map[any]bool)
	iter := sliceOrOne(rv, isSlice)
	for _, elem := range iter {
		fkVal := normalizeRelKey(elem.FieldByIndex(fkIdx).Interface())
		if !fkSet[fkVal] {
			fkSet[fkVal] = true
			fkVals = append(fkVals, fkVal)
		}
	}
	if len(fkVals) == 0 {
		return nil
	}

	relInfo := getStructInfo(reflect.New(rel.elemType).Interface())
	pkCol := relInfo.pkCol

	query := fmt.Sprintf("SELECT * FROM %s WHERE %s IN (",
		db.grammar.QuoteIdent(rel.table),
		db.grammar.QuoteIdent(pkCol),
	)

	related := make(map[any]reflect.Value)
	if err := queryInChunks(ctx, db, query, fkVals, func(rows *sql.Rows) error {
		return buildPKMap(rows, pkCol, rel.elemType, related)
	}); err != nil {
		return err
	}

	// Assign back
	assignBelongsTo(rv, isSlice, info, rel, fkIdx, related)
	return nil
}

// loadManyToMany: via join table (e.g. Post many-to-many Tags).
// The pivot's parent key is selected as an extra first column and read on its
// own — the related struct (Tag) has no post_id field to group by.
func loadManyToMany(ctx context.Context, db *DB, rv reflect.Value, isSlice bool, rel relationDef, info *structInfo) error {
	parentPKs := collectPKs(rv, isSlice, info)
	if len(parentPKs) == 0 {
		return nil
	}

	relPK := getStructInfo(reflect.New(rel.elemType).Interface()).pkCol
	if relPK == "" {
		relPK = "id"
	}
	query := fmt.Sprintf(
		"SELECT jt.%s, r.* FROM %s jt JOIN %s r ON jt.%s = r.%s WHERE jt.%s IN (",
		db.grammar.QuoteIdent(rel.joinKey),
		db.grammar.QuoteIdent(rel.joinTable),
		db.grammar.QuoteIdent(rel.table),
		db.grammar.QuoteIdent(rel.refKey),
		db.grammar.QuoteIdent(relPK),
		db.grammar.QuoteIdent(rel.joinKey),
	)

	pivotType := reflect.ValueOf(parentPKs[0]).Type()
	related := make(map[any][]reflect.Value)
	if err := queryInChunks(ctx, db, query, parentPKs, func(rows *sql.Rows) error {
		return buildFKMap(rows, "", pivotType, rel.elemType, related)
	}); err != nil {
		return err
	}

	assignHasMany(rv, isSlice, info, rel, related)
	return nil
}

// maxBindParams is the most bind parameters one statement may carry on both
// Postgres and MySQL (a 16-bit count in each wire protocol).
const maxBindParams = 65535

// queryInChunks runs query — which must end in "IN (" — once per chunk of keys
// so no statement exceeds maxBindParams, passing each result set to scan.
func queryInChunks(ctx context.Context, db *DB, query string, keys []any, scan func(*sql.Rows) error) error {
	for len(keys) > 0 {
		n := min(len(keys), maxBindParams)
		placeholders, args := inPlaceholders(keys[:n])
		keys = keys[n:]
		rows, err := db.queryContext(ctx, translatePlaceholders(db.driver, query+placeholders+")"), args...)
		if err != nil {
			return err
		}
		err = scan(rows)
		_ = rows.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// ─────────────────────────── helpers ──────────────────────────────

func collectPKs(rv reflect.Value, isSlice bool, info *structInfo) []any {
	var pks []any
	pkSet := make(map[any]bool)
	for _, elem := range sliceOrOne(rv, isSlice) {
		pk := elem.FieldByIndex(info.pkIndex).Interface()
		if !pkSet[pk] {
			pkSet[pk] = true
			pks = append(pks, pk)
		}
	}
	return pks
}

func sliceOrOne(rv reflect.Value, isSlice bool) []reflect.Value {
	if !isSlice {
		return []reflect.Value{rv}
	}
	elems := make([]reflect.Value, rv.Len())
	for i := 0; i < rv.Len(); i++ {
		e := rv.Index(i)
		if e.Kind() == reflect.Ptr {
			e = e.Elem()
		}
		elems[i] = e
	}
	return elems
}

func inPlaceholders(vals []any) (string, []any) {
	ph := make([]string, len(vals))
	for i := range vals {
		ph[i] = "?"
	}
	return strings.Join(ph, ", "), vals
}

// normalizeRelKey coerces integer relation-key values to int64 so a parent FK
// declared as int matches a related PK declared as int64 (and vice versa).
// Strings and all other types are returned unchanged.
func normalizeRelKey(v any) any {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case int32:
		return int64(n)
	case int16:
		return int64(n)
	case int8:
		return int64(n)
	case uint:
		return int64(n)
	case uint64:
		return int64(n)
	case uint32:
		return int64(n)
	case uint16:
		return int64(n)
	case uint8:
		return int64(n)
	}
	return v
}

// buildFKMap scans related rows into result, grouped by fkCol. When pivotType
// is non-nil the group key is instead read from the first column (a pivot
// key, scanned as the parent PK's type) and the remaining columns fill the struct.
func buildFKMap(rows *sql.Rows, fkCol string, pivotType reflect.Type, elemType reflect.Type, result map[any][]reflect.Value) error {
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	var pivot reflect.Value
	var lead []any
	if pivotType != nil {
		pivot = reflect.New(pivotType)
		lead = []any{pivot.Interface()}
		cols = cols[1:]
	}
	// Resolve struct metadata and scan targets once per result set, not per row.
	info := getStructInfo(reflect.New(elemType).Interface())
	binder := newRowBinder(cols, elemType, info)
	fkIdx, hasFK := info.fields[fkCol]
	dest := append(lead, make([]any, len(cols))...)
	for rows.Next() {
		elem := reflect.New(elemType).Elem()
		// The nullable scanners tolerate NULL columns in related rows (a raw
		// field address would fail the whole load on the first NULL).
		copy(dest[len(lead):], binder.bind(elem))
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		var fkVal any
		if pivotType != nil {
			fkVal = normalizeRelKey(pivot.Elem().Interface())
		} else if hasFK {
			fkVal = normalizeRelKey(elem.FieldByIndex(fkIdx).Interface())
		}
		result[fkVal] = append(result[fkVal], elem)
	}
	return rows.Err()
}

func buildPKMap(rows *sql.Rows, pkCol string, elemType reflect.Type, result map[any]reflect.Value) error {
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	info := getStructInfo(reflect.New(elemType).Interface())
	binder := newRowBinder(cols, elemType, info)
	pkIdx := info.fields[pkCol]
	for rows.Next() {
		elem := reflect.New(elemType).Elem()
		if err := rows.Scan(binder.bind(elem)...); err != nil {
			return err
		}
		pkVal := normalizeRelKey(elem.FieldByIndex(pkIdx).Interface())
		result[pkVal] = elem
	}
	return rows.Err()
}

func assignHasMany(rv reflect.Value, isSlice bool, info *structInfo, rel relationDef, related map[any][]reflect.Value) {
	for _, elem := range sliceOrOne(rv, isSlice) {
		pk := normalizeRelKey(elem.FieldByIndex(info.pkIndex).Interface())
		rows, ok := related[pk]
		if !ok {
			continue
		}
		// Use the relation's own field index — not a (table,kind) lookup, which
		// collides when a model has two relations to the same table.
		relField := elem.FieldByIndex(rel.fieldIndex)
		if !relField.IsValid() || !relField.CanSet() {
			continue
		}
		sliceVal := reflect.MakeSlice(relField.Type(), 0, len(rows))
		for _, r := range rows {
			sliceVal = reflect.Append(sliceVal, r)
		}
		relField.Set(sliceVal)
	}
}

func assignBelongsTo(rv reflect.Value, isSlice bool, info *structInfo, rel relationDef, fkIdx []int, related map[any]reflect.Value) {
	for _, elem := range sliceOrOne(rv, isSlice) {
		fkVal := normalizeRelKey(elem.FieldByIndex(fkIdx).Interface())
		relRow, ok := related[fkVal]
		if !ok {
			continue
		}
		relField := elem.FieldByIndex(rel.fieldIndex)
		if !relField.IsValid() || !relField.CanSet() {
			continue
		}
		if relField.Kind() == reflect.Ptr {
			ptr := reflect.New(relRow.Type())
			ptr.Elem().Set(relRow)
			relField.Set(ptr)
		} else {
			relField.Set(relRow)
		}
	}
}
