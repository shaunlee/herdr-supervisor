package capacity

import "testing"

func BenchmarkNow(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := Now(); err != nil {
			b.Fatal(err)
		}
	}
}
