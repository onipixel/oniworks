package validation

import "testing"

func TestAuditRuleFixes(t *testing.T) {
	ptr := func(s string) *string { return &s }
	iptr := func(n int) *int { return &n }
	type P struct {
		Email *string `validate:"email"`
		Qty   *int    `validate:"gte=1"`
		Req   *int    `validate:"required,gte=1"`
	}
	type L struct {
		Tags []string `validate:"len=2"`
	}

	structCases := []struct {
		name string
		in   any
		ok   bool
	}{
		// a) pointer fields are dereferenced; nil only fails required
		{"ptr valid email", &P{Email: ptr("a@b.co"), Req: iptr(1)}, true},
		{"ptr bad email", &P{Email: ptr("nope"), Req: iptr(1)}, false},
		{"ptr qty -5", &P{Qty: iptr(-5), Req: iptr(1)}, false},
		{"ptr qty 3", &P{Qty: iptr(3), Req: iptr(1)}, true},
		{"nil optional ptrs", &P{Req: iptr(1)}, true},
		{"nil required ptr", &P{}, false},
		// d) len on slices
		{"len slice match", &L{Tags: []string{"a", "b"}}, true},
		{"len slice mismatch", &L{Tags: []string{"a", "b", "c", "d", "e"}}, false},
	}
	for _, c := range structCases {
		if err := Validate(c.in); (err == nil) != c.ok {
			t.Errorf("%s: ok=%v, got err=%v", c.name, c.ok, err)
		}
	}

	mapCases := []struct {
		name  string
		val   any
		rules string
		ok    bool
	}{
		// a) same rule through ValidateMap
		{"map ptr email", ptr("a@b.co"), "email", true},
		{"map ptr gte", iptr(-5), "gte=1", false},
		{"map missing optional", nil, "email", true},
		{"map missing required", nil, "required,email", false},
		// b) NaN / Inf
		{"numeric NaN", "NaN", "numeric", false},
		{"numeric Inf", "Inf", "numeric", false},
		{"numeric ok", "12.5", "numeric", true},
		{"gt NaN", "NaN", "gt=0", false},
		{"lte Inf", "Inf", "lte=10", false},
		{"gte float NaN", nan(), "gte=0", false},
		// c) unsupported types error on gt/gte/lt/lte
		{"gt struct", struct{}{}, "gt=0", false},
		{"lt bool", true, "lt=1", false},
		{"gte non-number string", "abc", "gte=1", false},
		{"gte empty string", "", "gte=1", true},
		// d) len on maps / arrays / unsupported
		{"len map", map[string]int{"a": 1}, "len=2", false},
		{"len array", [2]int{}, "len=2", true},
		{"len int", 5, "len=1", false},
		// e) numeric makes min/max compare the value
		{"numeric max over", "200", "numeric,max=120", false},
		{"numeric max ok", "99", "numeric,max=120", true},
		{"numeric min under", "5", "numeric,min=18", false},
		{"numeric min non-number", "abc", "numeric,min=1", false},
		{"string max still length", "200", "max=3", true},
	}
	v := New()
	for _, c := range mapCases {
		errs := v.ValidateMap(map[string]any{"f": c.val}, Rules{"f": c.rules})
		if errs.Any() == c.ok {
			t.Errorf("%s: ok=%v, got %v", c.name, c.ok, errs)
		}
	}
}

func nan() float64 { z := 0.0; return z / z }
