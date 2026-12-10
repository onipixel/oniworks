// Package validation provides struct-tag-driven input validation for OniWorks.
//
// Rules are declared as `validate:"required,min=3,max=255,email"` struct tags.
// The validator is allocation-light: rule lists are cached per type.
//
// Failure messages can be customized at two levels:
//
//   - Per validator: v.SetMessage("min", "{field} needs at least {param} characters")
//   - Per field, via a `validate_msg` struct tag of comma-separated
//     rule=message pairs: `validate_msg:"required=Please enter your name"`.
//     Because pairs are comma-separated, messages themselves must not
//     contain commas.
//
// Field-tag messages take precedence over SetMessage overrides, which take
// precedence over the built-in English messages. Templates may use the
// {field} and {param} placeholders.
package validation

import (
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
)

// Errors holds validation failures keyed by field name.
type Errors map[string][]string

// Error implements the error interface; it prints all field errors.
func (e Errors) Error() string {
	if len(e) == 0 {
		return "validation: no errors"
	}
	var b strings.Builder
	for field, msgs := range e {
		b.WriteString(field + ": " + strings.Join(msgs, ", ") + "; ")
	}
	return strings.TrimSuffix(b.String(), "; ")
}

// Any reports whether there are any validation errors.
func (e Errors) Any() bool { return len(e) > 0 }

// Add appends a message for a field.
func (e Errors) Add(field, msg string) { e[field] = append(e[field], msg) }

// ─────────────────────────── Validator ────────────────────────────

// Validator validates structs against `validate` struct tags.
type Validator struct {
	cache    sync.Map // map[reflect.Type][]fieldRule
	customs  map[string]RuleFunc
	customMu sync.RWMutex

	// messages holds validator-level message overrides keyed by rule name
	// (set via SetMessage). It is copy-on-write behind an atomic pointer so
	// concurrent validations never race with SetMessage, and — when no
	// overrides are set — the failure path pays only a single nil check.
	messages   atomic.Pointer[map[string]string]
	messagesMu sync.Mutex // serializes SetMessage writers
}

// RuleFunc is a custom validation rule. It returns an error message on failure, or "".
type RuleFunc func(value any, param string) string

// New creates a Validator. The zero value is not usable; always use New().
func New() *Validator {
	return &Validator{customs: make(map[string]RuleFunc)}
}

// Register adds a custom validation rule.
//
//	v.Register("phone", func(val any, _ string) string {
//	    s, _ := val.(string)
//	    if !phoneRe.MatchString(s) { return "must be a valid phone number" }
//	    return ""
//	})
func (v *Validator) Register(name string, fn RuleFunc) {
	v.customMu.Lock()
	v.customs[name] = fn
	v.customMu.Unlock()
}

// SetMessage overrides the built-in failure message for a rule on this
// Validator. The template may contain the placeholders {field} (the field
// name, e.g. "email" or "address.city") and {param} (the rule parameter,
// e.g. "3" for min=3):
//
//	v.SetMessage("min", "{field} must be at least {param} characters")
//
// SetMessage applies to built-in and custom (Register-ed) rules alike.
// Per-field `validate_msg` struct tags take precedence over SetMessage.
// It is safe to call concurrently with Validate, but is intended for
// startup-time configuration.
func (v *Validator) SetMessage(rule, template string) {
	v.messagesMu.Lock()
	defer v.messagesMu.Unlock()
	old := v.messages.Load()
	next := make(map[string]string, 1)
	if old != nil {
		next = make(map[string]string, len(*old)+1)
		for k, val := range *old {
			next[k] = val
		}
	}
	next[rule] = template
	v.messages.Store(&next)
}

// resolveMessage applies message overrides to a rule failure: the field's
// `validate_msg` tag wins, then validator-level SetMessage templates, then
// the built-in message applyRule produced. fieldMsgs is nil for fields
// without a validate_msg tag, so unconfigured validations pay only the two
// nil checks — and only on the failure path.
func (v *Validator) resolveMessage(builtin string, r parsedRule, field string, fieldMsgs map[string]string) string {
	if fieldMsgs != nil {
		if t, ok := fieldMsgs[r.name]; ok {
			return renderMessage(t, field, r.param)
		}
	}
	if m := v.messages.Load(); m != nil {
		if t, ok := (*m)[r.name]; ok {
			return renderMessage(t, field, r.param)
		}
	}
	return builtin
}

// renderMessage substitutes the {field} and {param} placeholders in a
// message template.
func renderMessage(template, field, param string) string {
	template = strings.ReplaceAll(template, "{field}", field)
	template = strings.ReplaceAll(template, "{param}", param)
	return template
}

// Validate validates s (a struct pointer) against its `validate` tags.
// Returns nil if all fields pass. Returns Errors (implementing error) on failure.
func (v *Validator) Validate(s any) error {
	errs := make(Errors)
	v.validateStruct(reflect.ValueOf(s), errs, "")
	if len(errs) == 0 {
		return nil
	}
	return errs
}

// ValidateMap validates a map[string]any against a rules map.
//
//	errs := v.ValidateMap(data, validation.Rules{
//	    "email": "required,email",
//	    "age":   "required,min=18",
//	})
func (v *Validator) ValidateMap(data map[string]any, rules Rules) Errors {
	errs := make(Errors)
	for field, ruleStr := range rules {
		val, absent := deref(data[field])
		parsed := parseRuleString(ruleStr)
		for _, r := range parsed {
			if absent && r.name != "required" {
				continue
			}
			if msg := v.applyRule(r, val); msg != "" {
				errs.Add(field, v.resolveMessage(msg, r, field, nil))
			}
		}
	}
	return errs
}

// Rules is a map of field name → rule string for use with ValidateMap.
type Rules map[string]string

// ─────────────────────────── default validator ────────────────────

var defaultValidator = New()

// Default returns the package-level default Validator.
func Default() *Validator { return defaultValidator }

// SetDefault replaces the package-level default Validator.
func SetDefault(v *Validator) { defaultValidator = v }

// Validate is a package-level shortcut using the default Validator.
func Validate(s any) error { return defaultValidator.Validate(s) }

func (v *Validator) validateStruct(rv reflect.Value, errs Errors, prefix string) {
	for rv.Kind() == reflect.Ptr {
		if rv.IsNil() {
			return
		}
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct {
		return
	}

	rt := rv.Type()
	rules := v.structRules(rt)

	// Apply the tagged rules for this struct's own fields.
	for _, fr := range rules {
		val, absent := deref(rv.Field(fr.index).Interface())
		fieldName := prefix + fr.name
		for _, r := range fr.rules {
			if absent && r.name != "required" {
				continue
			}
			if msg := v.applyRule(r, val); msg != "" {
				errs.Add(fieldName, v.resolveMessage(msg, r, fieldName, fr.msgs))
			}
		}
	}

	// Recurse into EVERY struct-kind field, regardless of whether it carries a
	// validate tag, so tagged inner fields of an untagged nested struct are still
	// validated. Embedded/anonymous struct fields are descended with no name
	// prefix so their inner fields keep their own names (promoted-field semantics).
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		if !f.IsExported() {
			continue
		}
		if f.Tag.Get("validate") == "-" {
			continue // opt-out of recursion too
		}
		fv := rv.Field(i)
		// Deref pointers to reach a struct.
		fk := fv.Kind()
		if fk == reflect.Ptr {
			if fv.IsNil() {
				continue
			}
			fk = fv.Elem().Kind()
		}
		if fk != reflect.Struct {
			continue
		}
		// Skip well-known struct types that should be treated as scalar values
		// (e.g. time.Time) — recursing into them is never intended.
		if isScalarStruct(fv) {
			continue
		}
		childPrefix := prefix
		if !f.Anonymous {
			childPrefix = prefix + fieldNameFor(f) + "."
		}
		v.validateStruct(fv, errs, childPrefix)
	}
}

// fieldNameFor returns the validation field name for f, honoring the json tag
// (matching buildFieldRules).
func fieldNameFor(f reflect.StructField) string {
	name := f.Tag.Get("json")
	if name == "" || name == "-" {
		name = strings.ToLower(f.Name)
	}
	return strings.Split(name, ",")[0]
}

// deref returns the value rules should see: a non-nil pointer is dereferenced
// so rules check the pointed-to value. absent is true for nil (nil pointer or
// missing map key), on which only "required" applies.
func deref(val any) (_ any, absent bool) {
	rv := reflect.ValueOf(val)
	if rv.Kind() != reflect.Ptr {
		return val, val == nil
	}
	if rv.IsNil() {
		return nil, true
	}
	return rv.Elem().Interface(), false
}

// isScalarStruct reports whether v is a struct type that should be validated as
// an opaque scalar rather than descended into (currently time.Time).
func isScalarStruct(v reflect.Value) bool {
	for v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return false
		}
		v = v.Elem()
	}
	t := v.Type()
	return t.PkgPath() == "time" && t.Name() == "Time"
}

// ─────────────────────────── rule cache ───────────────────────────

type fieldRule struct {
	index int
	name  string
	rules []parsedRule
	// msgs holds per-field message overrides from the `validate_msg` tag,
	// keyed by rule name. nil when the tag is absent, so the common case
	// costs a single nil check on the failure path.
	msgs map[string]string
}

// parsedRule is one rule with its parameter pre-parsed at cache-build time so
// the per-validation hot path does no strconv/regexp/split work.
type parsedRule struct {
	name  string
	param string

	intN  int // param as int (min/max/len)
	intOK bool
	f     float64 // param as float (gt/gte/lt/lte)
	fOK   bool
	opts  []string       // param split on spaces (oneof)
	re    *regexp.Regexp // compiled param (regex); nil if invalid

	numeric bool // rule set includes "numeric": min/max compare the value, not the length
}

func (v *Validator) structRules(rt reflect.Type) []fieldRule {
	if cached, ok := v.cache.Load(rt); ok {
		return cached.([]fieldRule)
	}
	rules := buildFieldRules(rt)
	v.cache.Store(rt, rules)
	return rules
}

func buildFieldRules(rt reflect.Type) []fieldRule {
	var result []fieldRule
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		tag := f.Tag.Get("validate")
		if tag == "" || tag == "-" {
			continue
		}
		name := f.Tag.Get("json")
		if name == "" || name == "-" {
			name = strings.ToLower(f.Name)
		}
		name = strings.Split(name, ",")[0]

		result = append(result, fieldRule{
			index: i,
			name:  name,
			rules: parseRuleString(tag),
			msgs:  parseMsgTag(f.Tag.Get("validate_msg")),
		})
	}
	return result
}

// parseMsgTag parses a `validate_msg` struct tag: comma-separated
// rule=message pairs, e.g.
//
//	validate_msg:"required=Please enter your name,min=Name is too short"
//
// Because pairs are comma-separated, messages must not contain commas.
// Messages may use the {field} and {param} placeholders. It is parsed once
// per struct type at cache-build time; returns nil when the tag is empty so
// the failure path can skip overrides with a nil check.
func parseMsgTag(tag string) map[string]string {
	if tag == "" {
		return nil
	}
	var m map[string]string
	for _, pair := range strings.Split(tag, ",") {
		pair = strings.TrimSpace(pair)
		eq := strings.Index(pair, "=")
		if eq <= 0 {
			continue // malformed pair (no "=" or empty rule name) — ignore
		}
		if m == nil {
			m = make(map[string]string)
		}
		m[strings.TrimSpace(pair[:eq])] = pair[eq+1:]
	}
	return m
}

func parseRuleString(s string) []parsedRule {
	parts := strings.Split(s, ",")
	rules := make([]parsedRule, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		var r parsedRule
		if idx := strings.Index(p, "="); idx >= 0 {
			r = parsedRule{name: p[:idx], param: p[idx+1:]}
		} else {
			r = parsedRule{name: p}
		}
		if r.param != "" {
			if n, err := strconv.Atoi(r.param); err == nil {
				r.intN, r.intOK = n, true
			}
			if f, err := strconv.ParseFloat(r.param, 64); err == nil {
				r.f, r.fOK = f, true
			}
			switch r.name {
			case "oneof":
				r.opts = strings.Split(r.param, " ")
			case "regex":
				r.re, _ = regexp.Compile(r.param) // nil on error → surfaced by applyRule
			}
		}
		rules = append(rules, r)
	}
	for _, r := range rules {
		if r.name == "numeric" {
			for i := range rules {
				rules[i].numeric = true
			}
			break
		}
	}
	return rules
}

// ─────────────────────────── built-in rules ───────────────────────

var emailRe = regexp.MustCompile(`^[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}$`)
var urlRe = regexp.MustCompile(`^https?://[^\s/$.?#].[^\s]*$`)
var alphanumRe = regexp.MustCompile(`^[a-zA-Z0-9]+$`)
var alphaRe = regexp.MustCompile(`^[a-zA-Z]+$`)
var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// stringify returns the string form of val for string-shaped rules. It is
// called only by rules that actually need it, so numeric-only validations
// never pay the fmt allocation.
func stringify(val any) string {
	if s, ok := val.(string); ok {
		return s
	}
	return fmt.Sprint(val)
}

func (v *Validator) applyRule(r parsedRule, val any) string {
	// Check custom rules first
	v.customMu.RLock()
	fn, ok := v.customs[r.name]
	v.customMu.RUnlock()
	if ok {
		return fn(val, r.param)
	}

	switch r.name {
	case "required":
		if isEmptyForRequired(val) {
			return "is required"
		}
	case "email":
		if str := stringify(val); str != "" && !emailRe.MatchString(str) {
			return "must be a valid email address"
		}
	case "url":
		if str := stringify(val); str != "" && !urlRe.MatchString(str) {
			return "must be a valid URL"
		}
	case "alpha":
		if str := stringify(val); str != "" && !alphaRe.MatchString(str) {
			return "must contain only letters"
		}
	case "alphanum":
		if str := stringify(val); str != "" && !alphanumRe.MatchString(str) {
			return "must contain only letters and numbers"
		}
	case "numeric":
		if str := stringify(val); str != "" {
			if _, err := toFloat(str); err != nil {
				return "must be a number"
			}
		}
	case "min":
		if !r.intOK {
			return fmt.Sprintf("invalid min parameter %q", r.param)
		}
		// A non-numeric string under "numeric" falls through: numeric reports it.
		if s, ok := val.(string); ok && !r.numeric {
			if utf8.RuneCountInString(s) < r.intN {
				return fmt.Sprintf("must be at least %d characters", r.intN)
			}
		} else if i, err := toFloat(val); err == nil {
			if i < float64(r.intN) {
				return fmt.Sprintf("must be at least %d", r.intN)
			}
		} else if !ok {
			return fmt.Sprintf("min rule cannot be applied to %T", val)
		}
	case "max":
		if !r.intOK {
			return fmt.Sprintf("invalid max parameter %q", r.param)
		}
		if s, ok := val.(string); ok && !r.numeric {
			if utf8.RuneCountInString(s) > r.intN {
				return fmt.Sprintf("must be at most %d characters", r.intN)
			}
		} else if i, err := toFloat(val); err == nil {
			if i > float64(r.intN) {
				return fmt.Sprintf("must be at most %d", r.intN)
			}
		} else if !ok {
			return fmt.Sprintf("max rule cannot be applied to %T", val)
		}
	case "len":
		if !r.intOK {
			return fmt.Sprintf("invalid len parameter %q", r.param)
		}
		if s, ok := val.(string); ok {
			if utf8.RuneCountInString(s) != r.intN {
				return fmt.Sprintf("must be exactly %d characters", r.intN)
			}
		} else if rv := reflect.ValueOf(val); rv.Kind() == reflect.Slice || rv.Kind() == reflect.Map || rv.Kind() == reflect.Array {
			if rv.Len() != r.intN {
				return fmt.Sprintf("must contain exactly %d items", r.intN)
			}
		} else {
			return fmt.Sprintf("len rule cannot be applied to %T", val)
		}
	case "oneof":
		str := stringify(val)
		for _, o := range r.opts {
			if str == o {
				return ""
			}
		}
		return fmt.Sprintf("must be one of: %s", strings.Join(r.opts, ", "))
	case "gt", "gte", "lt", "lte":
		if !r.fOK {
			return fmt.Sprintf("invalid %s parameter %q", r.name, r.param)
		}
		i, err := toFloat(val)
		if err != nil {
			if s, ok := val.(string); ok {
				if s == "" {
					return "" // empty optional input, like the string rules; add required to demand it
				}
				return "must be a number"
			}
			return fmt.Sprintf("%s rule cannot be applied to %T", r.name, val)
		}
		switch {
		case r.name == "gt" && i <= r.f:
			return "must be greater than " + r.param
		case r.name == "gte" && i < r.f:
			return "must be greater than or equal to " + r.param
		case r.name == "lt" && i >= r.f:
			return "must be less than " + r.param
		case r.name == "lte" && i > r.f:
			return "must be less than or equal to " + r.param
		}
	case "regex":
		if r.re == nil {
			// A malformed pattern is a programming error, not valid input —
			// surface it instead of silently passing everything.
			return fmt.Sprintf("invalid regex pattern %q", r.param)
		}
		if str := stringify(val); str != "" && !r.re.MatchString(str) {
			return "format is invalid"
		}
	case "uuid":
		if str := stringify(val); str != "" && !uuidRe.MatchString(str) {
			return "must be a valid UUID"
		}
	default:
		// An unknown rule name is almost always a typo (e.g. "requird"). Silently
		// passing it would hide a validation gap, so surface it as an error.
		return fmt.Sprintf("unknown validation rule %q", r.name)
	}
	return ""
}

// isEmptyForRequired reports whether val should be treated as "missing" by the
// required rule. Empty strings, empty slices/maps/arrays, and nil pointers are
// missing. A zero number or false bool is NOT treated as missing — those are
// legitimate values and presence cannot be distinguished from a zero value on a
// non-pointer field (use a pointer field if you need to require presence).
func isEmptyForRequired(val any) bool {
	if val == nil {
		return true
	}
	rv := reflect.ValueOf(val)
	switch rv.Kind() {
	case reflect.String, reflect.Slice, reflect.Map, reflect.Array:
		return rv.Len() == 0
	case reflect.Ptr, reflect.Interface:
		return rv.IsNil()
	default:
		return false
	}
}

func toFloat(v any) (float64, error) {
	switch n := v.(type) {
	case int:
		return float64(n), nil
	case int8:
		return float64(n), nil
	case int16:
		return float64(n), nil
	case int32:
		return float64(n), nil
	case int64:
		return float64(n), nil
	case uint:
		return float64(n), nil
	case uint8:
		return float64(n), nil
	case uint16:
		return float64(n), nil
	case uint32:
		return float64(n), nil
	case uint64:
		return float64(n), nil
	case float32:
		return finite(float64(n))
	case float64:
		return finite(n)
	case string:
		f, err := strconv.ParseFloat(n, 64)
		if err != nil {
			return 0, err
		}
		return finite(f)
	}
	return 0, fmt.Errorf("not a number")
}

// finite rejects NaN and ±Inf: ParseFloat accepts "NaN"/"Inf", and NaN
// compares false against every bound, so it would slip past gt/lt/min/max.
func finite(f float64) (float64, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("not a finite number")
	}
	return f, nil
}
