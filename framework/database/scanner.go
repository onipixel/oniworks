package database

import (
	"database/sql"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"
)

// structInfo holds pre-computed field metadata for a struct type.
// It is populated once per type and cached in scanCache.
type structInfo struct {
	// fields maps column name → struct field index path
	fields map[string][]int
	// columns lists the mapped column names in field declaration order.
	columns []string

	pkCol   string // column name of the primary key field
	pkIndex []int  // field index path for PK
	autoID  bool   // true if PK is auto-increment

	// relations: maps exported field name → relationDef
	relations map[string]relationDef
}

type relationDef struct {
	kind       string
	table      string
	foreignKey string
	joinTable  string
	joinKey    string
	refKey     string
	fieldIndex []int
	elemType   reflect.Type
}

var scanCache sync.Map // map[reflect.Type]*structInfo

// getStructInfo returns (or builds) the structInfo for the concrete type of v.
func getStructInfo(v any) *structInfo {
	t := reflect.TypeOf(v)
	for t.Kind() == reflect.Ptr || t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	if cached, ok := scanCache.Load(t); ok {
		return cached.(*structInfo)
	}
	info := buildStructInfo(t)
	scanCache.Store(t, info)
	return info
}

func buildStructInfo(t reflect.Type) *structInfo {
	info := &structInfo{
		fields:    make(map[string][]int),
		relations: make(map[string]relationDef),
	}

	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("db")
		if tag == "-" {
			continue
		}
		if isRelationTag(tag) {
			rel := parseRelationTag(tag, f, []int{i})
			info.relations[f.Name] = rel
			continue
		}
		colName, opts := parseTag(tag, f.Name)
		info.fields[colName] = []int{i}
		info.columns = append(info.columns, colName)
		if containsOpt(opts, "primaryKey") {
			info.pkCol = colName
			info.pkIndex = []int{i}
			info.autoID = containsOpt(opts, "autoIncrement")
		}
	}
	return info
}

// Columns returns the column names model's fields map to, in declaration
// order, using the scanner's own db-tag rules (relations and "-" skipped).
func Columns(model any) []string {
	return append([]string(nil), getStructInfo(model).columns...)
}

// ─────────────────────────── struct field access ───────────────────

func (si *structInfo) hasAutoID() bool { return si.autoID }

func (si *structInfo) primaryKeyCol() string { return si.pkCol }

func (si *structInfo) setID(v any, id int64) {
	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Ptr {
		rv = rv.Elem()
	}
	if len(si.pkIndex) == 0 {
		return
	}
	f := rv.FieldByIndex(si.pkIndex)
	switch f.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		f.SetInt(id)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		f.SetUint(uint64(id))
	}
}

// pkValue returns the primary key column name and value from v.
func (si *structInfo) pkValue(v any) (col string, val any) {
	if si.pkCol == "" {
		return "", nil
	}
	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Ptr {
		rv = rv.Elem()
	}
	return si.pkCol, rv.FieldByIndex(si.pkIndex).Interface()
}

func (si *structInfo) insertable(v any) (cols []string, vals []any) {
	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Ptr {
		rv = rv.Elem()
	}
	for col, idx := range si.fields {
		if col == si.pkCol && si.autoID {
			continue
		}
		f := rv.FieldByIndex(idx)
		if (col == "created_at" || col == "updated_at") && f.Type() == reflect.TypeOf(time.Time{}) {
			f.Set(reflect.ValueOf(time.Now()))
		}
		cols = append(cols, col)
		vals = append(vals, f.Interface())
	}
	return
}

func (si *structInfo) updatable(v any) (cols []string, vals []any) {
	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Ptr {
		rv = rv.Elem()
	}
	for col, idx := range si.fields {
		if col == si.pkCol {
			continue
		}
		f := rv.FieldByIndex(idx)
		if col == "updated_at" && f.Type() == reflect.TypeOf(time.Time{}) {
			f.Set(reflect.ValueOf(time.Now()))
		}
		cols = append(cols, col)
		vals = append(vals, f.Interface())
	}
	return
}

// ─────────────────────────── row scanning ─────────────────────────

func scanRow(rows *sql.Rows, dest any) error {
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	switch d := dest.(type) {
	case *map[string]any:
		return scanRowToMap(rows, cols, d)
	default:
		return scanRowToStruct(rows, cols, d)
	}
}

func scanRowToMap(rows *sql.Rows, cols []string, dest *map[string]any) error {
	ptrs := make([]any, len(cols))
	vals := make([]any, len(cols))
	for i := range ptrs {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return err
	}
	m := make(map[string]any, len(cols))
	for i, col := range cols {
		m[col] = vals[i]
	}
	*dest = m
	return nil
}

func scanRowToStruct(rows *sql.Rows, cols []string, dest any) error {
	rv := reflect.ValueOf(dest)
	for rv.Kind() == reflect.Ptr {
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct {
		return rows.Scan(dest)
	}
	info := getStructInfo(dest)
	ptrs := make([]any, len(cols))
	for i, col := range cols {
		idx, ok := info.fields[col]
		if !ok {
			var discard any
			ptrs[i] = &discard
			continue
		}
		f := rv.FieldByIndex(idx)
		if f.Kind() == reflect.Ptr {
			// Use a scanner that handles NULL → nil and non-NULL → allocated value
			ptrs[i] = &nullablePtrScanner{field: f}
		} else {
			// Wrap in a nullable scanner so NULL doesn't panic on value types
			ptrs[i] = &nullableScanner{field: f}
		}
	}
	return rows.Scan(ptrs...)
}

// rowBinder resolves a column list against a struct type once per result set
// and produces per-row scan targets, reusing the ptrs slice and the scanner
// structs across rows instead of reallocating them for every row.
type rowBinder struct {
	idxs  [][]int // column position → field index path (nil = discard)
	ptrs  []any
	vals  []*nullableScanner
	pvals []*nullablePtrScanner
}

func newRowBinder(cols []string, elemType reflect.Type, info *structInfo) *rowBinder {
	rb := &rowBinder{
		idxs:  make([][]int, len(cols)),
		ptrs:  make([]any, len(cols)),
		vals:  make([]*nullableScanner, len(cols)),
		pvals: make([]*nullablePtrScanner, len(cols)),
	}
	probe := reflect.New(elemType).Elem()
	var discard any
	for i, col := range cols {
		idx, ok := info.fields[col]
		if !ok {
			rb.ptrs[i] = &discard
			continue
		}
		rb.idxs[i] = idx
		if probe.FieldByIndex(idx).Kind() == reflect.Ptr {
			rb.pvals[i] = &nullablePtrScanner{}
			rb.ptrs[i] = rb.pvals[i]
		} else {
			rb.vals[i] = &nullableScanner{}
			rb.ptrs[i] = rb.vals[i]
		}
	}
	return rb
}

// bind points the scan targets at the fields of elem for the next row and
// returns the reusable ptrs slice for rows.Scan.
func (rb *rowBinder) bind(elem reflect.Value) []any {
	for i, idx := range rb.idxs {
		if idx == nil {
			continue
		}
		f := elem.FieldByIndex(idx)
		if rb.pvals[i] != nil {
			rb.pvals[i].field = f
		} else {
			rb.vals[i].field = f
		}
	}
	return rb.ptrs
}

// nullableScanner accepts a SQL value (including NULL) and sets a value-type field.
// NULL leaves the field at its zero value.
type nullableScanner struct {
	field reflect.Value
}

func (ns *nullableScanner) Scan(src any) error {
	dest := ns.field.Addr().Interface()
	// A sql.Scanner field (sql.NullString, ...) must see NULL to reset itself.
	if _, ok := dest.(sql.Scanner); !ok && src == nil {
		return nil
	}
	return convertAssign(dest, src)
}

// nullablePtrScanner handles pointer fields (*T). NULL → nil; non-NULL → *T with value.
type nullablePtrScanner struct {
	field reflect.Value
}

func (ns *nullablePtrScanner) Scan(src any) error {
	if src == nil {
		ns.field.Set(reflect.Zero(ns.field.Type()))
		return nil
	}
	if ns.field.IsNil() {
		ns.field.Set(reflect.New(ns.field.Type().Elem()))
	}
	dest := ns.field.Interface()
	return convertAssign(dest, src)
}

// convertAssign is a minimal sql value converter.
func convertAssign(dest, src any) error {
	if s, ok := dest.(sql.Scanner); ok {
		return s.Scan(src)
	}
	switch d := dest.(type) {
	case *string:
		switch s := src.(type) {
		case string:
			*d = s
		case []byte:
			*d = string(s)
		default:
			*d = fmt.Sprintf("%v", src)
		}
		return nil
	case *[]byte:
		switch s := src.(type) {
		case []byte:
			*d = s
		case string:
			*d = []byte(s)
		}
		return nil
	case *int64:
		switch s := src.(type) {
		case int64:
			*d = s
		case int32:
			*d = int64(s)
		case float64:
			*d = int64(s)
		case []byte:
			return parseIntInto(d, string(s))
		case string:
			return parseIntInto(d, s)
		default:
			return convertErr(src, dest)
		}
		return nil
	case *int:
		switch s := src.(type) {
		case int64:
			*d = int(s)
		case int:
			*d = s
		case float64:
			*d = int(s)
		case []byte, string:
			var n int64
			if err := convertAssign(&n, src); err != nil {
				return err
			}
			*d = int(n)
		default:
			return convertErr(src, dest)
		}
		return nil
	case *bool:
		switch s := src.(type) {
		case bool:
			*d = s
		case int64:
			*d = s != 0
		case []byte:
			return parseBoolInto(d, string(s))
		case string:
			return parseBoolInto(d, s)
		default:
			return convertErr(src, dest)
		}
		return nil
	case *float64:
		switch s := src.(type) {
		case float64:
			*d = s
		case int64:
			*d = float64(s)
		case []byte:
			return parseFloatInto(d, string(s))
		case string:
			return parseFloatInto(d, s)
		default:
			return convertErr(src, dest)
		}
		return nil
	case *time.Time:
		switch s := src.(type) {
		case time.Time:
			*d = s
		case []byte:
			return parseTimeInto(d, string(s))
		case string:
			return parseTimeInto(d, s)
		default:
			return convertErr(src, dest)
		}
		return nil
	}
	// Fallback: use reflect for compatible types
	dv := reflect.ValueOf(dest)
	if dv.Kind() != reflect.Ptr {
		return fmt.Errorf("database: scan dest must be a pointer")
	}
	sv := reflect.ValueOf(src)
	dv = dv.Elem()
	if sv.Type().AssignableTo(dv.Type()) {
		dv.Set(sv)
		return nil
	}
	if sv.Type().ConvertibleTo(dv.Type()) {
		dv.Set(sv.Convert(dv.Type()))
		return nil
	}
	return convertErr(src, dest)
}

// convertErr reports an unconvertible scan rather than silently leaving the
// destination at its zero value (which would be silent data loss).
func convertErr(src, dest any) error {
	return fmt.Errorf("database: cannot scan %T into %T", src, dest)
}

func parseIntInto(d *int64, s string) error {
	s = strings.TrimSpace(s)
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		// Accept values that arrive as floats (e.g. "42.0").
		if f, ferr := strconv.ParseFloat(s, 64); ferr == nil {
			*d = int64(f)
			return nil
		}
		return fmt.Errorf("database: cannot scan %q into *int64: %w", s, err)
	}
	*d = n
	return nil
}

func parseFloatInto(d *float64, s string) error {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return fmt.Errorf("database: cannot scan %q into *float64: %w", s, err)
	}
	*d = f
	return nil
}

func parseBoolInto(d *bool, s string) error {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "t", "true", "1", "y", "yes":
		*d = true
	case "f", "false", "0", "n", "no", "":
		*d = false
	default:
		return fmt.Errorf("database: cannot scan %q into *bool", s)
	}
	return nil
}

// timeLayouts covers the common shapes Postgres/MySQL emit for timestamp and
// date columns when they arrive as text/[]byte.
var timeLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02 15:04:05.999999-07",
	"2006-01-02 15:04:05.999999",
	"2006-01-02 15:04:05-07",
	"2006-01-02 15:04:05",
	"2006-01-02",
}

func parseTimeInto(d *time.Time, s string) error {
	s = strings.TrimSpace(s)
	for _, layout := range timeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			*d = t
			return nil
		}
	}
	return fmt.Errorf("database: cannot scan %q into *time.Time", s)
}

func scanRows(rows *sql.Rows, dest any) error {
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	rv := reflect.ValueOf(dest)
	if rv.Kind() != reflect.Ptr {
		return fmt.Errorf("database: scanRows dest must be a pointer, got %T", dest)
	}
	rv = rv.Elem()
	if rv.Kind() != reflect.Slice {
		return fmt.Errorf("database: scanRows dest must be *[]T, got *%s", rv.Type())
	}
	elemType := rv.Type().Elem()
	isPtr := elemType.Kind() == reflect.Ptr
	if isPtr {
		elemType = elemType.Elem()
	}
	isMap := elemType == reflect.TypeOf(map[string]any{})
	isStruct := !isMap && elemType.Kind() == reflect.Struct

	// For struct destinations, resolve column→field paths and allocate the
	// scan targets once for the whole result set rather than once per row.
	var binder *rowBinder
	if isStruct {
		binder = newRowBinder(cols, elemType, getStructInfo(reflect.New(elemType).Interface()))
	}

	for rows.Next() {
		elem := reflect.New(elemType)
		var scanErr error
		switch {
		case isMap:
			m := make(map[string]any)
			scanErr = scanRowToMap(rows, cols, &m)
			if isPtr {
				rv.Set(reflect.Append(rv, reflect.ValueOf(&m)))
			} else {
				rv.Set(reflect.Append(rv, reflect.ValueOf(m)))
			}
			if scanErr != nil {
				return scanErr
			}
			continue
		case isStruct:
			scanErr = rows.Scan(binder.bind(elem.Elem())...)
		default:
			scanErr = rows.Scan(elem.Interface())
		}
		if scanErr != nil {
			return scanErr
		}
		if isPtr {
			rv.Set(reflect.Append(rv, elem))
		} else {
			rv.Set(reflect.Append(rv, elem.Elem()))
		}
	}
	return rows.Err()
}

func scanColumn(rows *sql.Rows, dest any) error {
	rv := reflect.ValueOf(dest)
	if rv.Kind() != reflect.Ptr || rv.Elem().Kind() != reflect.Slice {
		return fmt.Errorf("database: Pluck dest must be *[]T")
	}
	slice := rv.Elem()
	elemType := slice.Type().Elem()
	for rows.Next() {
		elem := reflect.New(elemType)
		if err := rows.Scan(elem.Interface()); err != nil {
			return err
		}
		slice.Set(reflect.Append(slice, elem.Elem()))
	}
	return rows.Err()
}

// ─────────────────────────── tag parsing ──────────────────────────

func parseTag(tag, fieldName string) (colName string, opts []string) {
	if tag == "" {
		return toSnake(fieldName), nil
	}
	parts := strings.Split(tag, ",")
	colName = parts[0]
	if colName == "" {
		colName = toSnake(fieldName)
	}
	return colName, parts[1:]
}

func containsOpt(opts []string, opt string) bool {
	for _, o := range opts {
		if o == opt {
			return true
		}
	}
	return false
}

func isRelationTag(tag string) bool {
	return strings.HasPrefix(tag, "has_many:") ||
		strings.HasPrefix(tag, "belongs_to:") ||
		strings.HasPrefix(tag, "many_to_many:")
}

func parseRelationTag(tag string, f reflect.StructField, idx []int) relationDef {
	parts := strings.Split(tag, ",")
	kindTable := strings.SplitN(parts[0], ":", 2)
	kind := kindTable[0]
	table := ""
	if len(kindTable) > 1 {
		table = kindTable[1]
	}
	rel := relationDef{kind: kind, table: table, fieldIndex: idx}
	for _, part := range parts[1:] {
		kv := strings.SplitN(part, ":", 2)
		if len(kv) != 2 {
			continue
		}
		switch kv[0] {
		case "foreign_key":
			rel.foreignKey = kv[1]
		case "join_table":
			rel.joinTable = kv[1]
		case "join_key":
			rel.joinKey = kv[1]
		case "ref_key":
			rel.refKey = kv[1]
		}
	}
	ft := f.Type
	if ft.Kind() == reflect.Ptr {
		ft = ft.Elem()
	}
	if ft.Kind() == reflect.Slice {
		rel.elemType = ft.Elem()
		if rel.elemType.Kind() == reflect.Ptr {
			rel.elemType = rel.elemType.Elem()
		}
	} else {
		rel.elemType = ft
	}
	return rel
}

// toSnake maps a Go field name to a column name, treating a run of capitals
// as one word: AuthorID → author_id, HTTPCode → http_code, UserIDs → user_ids.
func toSnake(s string) string {
	r := []rune(s)
	upper := func(i int) bool { return i >= 0 && i < len(r) && r[i] >= 'A' && r[i] <= 'Z' }
	lower := func(i int) bool { return i < len(r) && (r[i] < 'A' || r[i] > 'Z') && r[i] != '_' }
	var out strings.Builder
	for i, c := range r {
		if !upper(i) {
			out.WriteRune(c)
			continue
		}
		// A capital starts a word after a lowercase letter/digit, or when it ends an
		// acronym and begins a new word (HTTP|Code) — but not before a plural "s" (IDs).
		plural := i+1 < len(r) && r[i+1] == 's' && (i+2 == len(r) || upper(i+2))
		if i > 0 && (lower(i-1) || (upper(i-1) && lower(i+1) && !plural)) {
			out.WriteByte('_')
		}
		out.WriteRune(c + 32)
	}
	return out.String()
}
