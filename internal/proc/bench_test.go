package proc

import (
	"os"
	"testing"
)

func BenchmarkTreeCPU(b *testing.B) {
	pid := os.Getpid()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := TreeCPU(pid); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHasChildren(b *testing.B) {
	pid := os.Getpid()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := HasChildren(pid); err != nil {
			b.Fatal(err)
		}
	}
}
