package routing

import (
	"net/http"
	"os"
	"testing"
)

// TestPerfGate is the CI performance-regression gate. It re-runs the hot-path
// benchmarks via testing.Benchmark and fails if the router regresses on
// allocations (deterministic — the real signal) or blows a deliberately
// generous latency ceiling (CI machines are slow and noisy; locally these run
// at ~47-60ns, the ceiling only catches order-of-magnitude regressions like a
// return to linear scanning).
//
// It runs only when ONIWORKS_PERF_GATE=1 so normal local `go test ./...` stays
// fast.
func TestPerfGate(t *testing.T) {
	if os.Getenv("ONIWORKS_PERF_GATE") != "1" {
		t.Skip("set ONIWORKS_PERF_GATE=1 to run the perf regression gate")
	}

	const nsCeiling = 2000 // ns/op; ~40x local headroom for slow CI runners

	cases := []struct {
		name      string
		path      string
		maxAllocs int64
	}{
		{"StaticLast", "/health", 0},
		{"Param", "/notifications/12345", 0},
		{"Wildcard", "/static/js/app/main.js", 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := benchRouter()
			req := benchRequest("GET", tc.path)
			w := &mockWriter{h: http.Header{}}
			res := testing.Benchmark(func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					r.ServeHTTP(w, req)
				}
			})
			if allocs := res.AllocsPerOp(); allocs > tc.maxAllocs {
				t.Errorf("%s: %d allocs/op, gate allows %d — the zero-alloc hot path regressed",
					tc.name, allocs, tc.maxAllocs)
			}
			if ns := res.NsPerOp(); ns > nsCeiling {
				t.Errorf("%s: %d ns/op exceeds the %d ns ceiling — order-of-magnitude dispatch regression",
					tc.name, ns, nsCeiling)
			}
		})
	}

	// Middleware chains must stay precomposed (zero allocation per request).
	t.Run("Middleware", func(t *testing.T) {
		r := benchRouter(passthrough, passthrough, passthrough)
		req := benchRequest("GET", "/notifications/12345")
		w := &mockWriter{h: http.Header{}}
		res := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				r.ServeHTTP(w, req)
			}
		})
		if allocs := res.AllocsPerOp(); allocs > 0 {
			t.Errorf("middleware chain: %d allocs/op — chains are no longer precomposed", allocs)
		}
	})
}
