package memory

import "testing"

func BenchmarkIncr(b *testing.B) {
	s := New(Options{NodeID: "bench"})
	defer s.Shutdown()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		s.Incr("c")
	}
}
