package state

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func BenchmarkStateSaveUnchanged(b *testing.B) {
	p := filepath.Join(b.TempDir(), "state.json")
	s := New("bench", p)
	now := time.Now()
	for i := 0; i < 40; i++ {
		id := fmt.Sprintf("issue-%d", i+1)
		s.Items[id] = &Item{
			ID: id, Kind: KindIssue, Key: fmt.Sprint(i + 1), Title: "Sample issue title for benchmarking persistence",
			Role: "coder", Phase: PhaseWorking, PR: i + 100, Created: now, Updated: now,
		}
	}
	for i := 0; i < 100; i++ {
		s.AddMessage(&Message{Kind: MsgFYI, From: "supervisor", Text: "Status message payload for benchmark", Created: now})
	}
	if err := s.Save(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.Save(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBookSaveUnchanged(b *testing.B) {
	p := filepath.Join(b.TempDir(), "lessons.json")
	bk := NewBook(p)
	now := time.Now()
	for i := 0; i < 50; i++ {
		bk.Note(Fact{At: now, Item: fmt.Sprintf("issue-%d", i), Role: "coder", Kind: FactFindings, Text: "Review finding detail"})
	}
	if err := bk.Save(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := bk.Save(); err != nil {
			b.Fatal(err)
		}
	}
}
