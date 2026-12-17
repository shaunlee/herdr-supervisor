package engine

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/roles"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

func BenchmarkAutoKeys(b *testing.B) {
	cfg := config.Default("/tmp/bench")
	e := New(cfg, state.New("bench", ""), nil, tracker.None{}, newFakeHerdr(), &fakeWT{base: "main"})
	e.Log = log.New(io.Discard, "", 0)
	screen := "Claude Code v1.0\nWorking on task...\nAll tests passed\n"
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if e.autoKeys(ctx, "bench-dev-1", "claude", screen) {
			b.Fatal("unexpected match")
		}
	}
}

func BenchmarkCoordQuiet(b *testing.B) {
	cfg := config.Default("/tmp/bench")
	hd := newFakeHerdr()
	hd.screens["p-coord"] = "Coordinator ready\n❯ \n"
	e := New(cfg, state.New("bench", ""), nil, tracker.None{}, hd, &fakeWT{base: "main"})
	e.Log = log.New(io.Discard, "", 0)
	e.coordPane, e.coordKind = "p-coord", "claude"
	now := time.Now()
	_ = e.coordQuiet(context.Background(), now)
	now = now.Add(10 * time.Second)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if why := e.coordQuiet(context.Background(), now); why != "" {
			b.Fatalf("unexpected hold: %s", why)
		}
	}
}

func BenchmarkConflictCandidates(b *testing.B) {
	cfg := config.Default("/tmp/bench")
	st := state.New("bench", "")
	now := time.Now()
	var prs []tracker.PR
	for i := 1; i <= 200; i++ {
		id := fmt.Sprintf("issue-%d", i)
		st.Items[id] = &state.Item{
			ID: id, Kind: state.KindIssue, Key: fmt.Sprint(i), PR: i, Phase: state.PhasePROpen,
			Created: now, Updated: now,
		}
		prs = append(prs, tracker.PR{Number: i, HeadRef: "sup/" + id, HeadSHA: "abcdef1234567890", BaseRef: "main"})
	}
	e := New(cfg, st, nil, tracker.None{}, newFakeHerdr(), &fakeWT{base: "main"})
	e.lastPRs = prs
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := e.conflictCandidates(); len(got) != 200 {
			b.Fatalf("got %d", len(got))
		}
	}
}

func BenchmarkSessionModel(b *testing.B) {
	dir := b.TempDir()
	b.Setenv("CLAUDE_CONFIG_DIR", dir)
	proj := filepath.Join(dir, "projects", "demo")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		b.Fatal(err)
	}
	var sb strings.Builder
	for i := 0; i < 2000; i++ {
		sb.WriteString(`{"type":"user","message":{"content":"` + strings.Repeat("x", 200) + `"}}` + "\n")
	}
	for i := 0; i < 50; i++ {
		sb.WriteString(`{"type":"assistant","message":{"model":"claude-sonnet-4-6","content":"ok"}}` + "\n")
	}
	if err := os.WriteFile(filepath.Join(proj, "sess-bench.jsonl"), []byte(sb.String()), 0o600); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if m := sessionModel("sess-bench"); m != "claude-sonnet-4-6" {
			b.Fatalf("got %q", m)
		}
	}
}

func BenchmarkPollSteadyState(b *testing.B) {
	dir := b.TempDir()
	cfg := config.Default(dir)
	rs, _ := roles.Load("")
	st := state.New("bench", filepath.Join(dir, "state.json"))
	bk := state.NewBook(filepath.Join(dir, "lessons.json"))
	hd := newFakeHerdr()
	now := time.Now()
	st.Coord.Name = "bench-coord"
	hd.agents["bench-coord"] = &herdr.Agent{Name: "bench-coord", Agent: "claude", Status: "idle", PaneID: "p0", TerminalID: "t0"}
	for i := 1; i <= 10; i++ {
		name := fmt.Sprintf("bench-dev-%d", i)
		id := fmt.Sprintf("issue-%d", i)
		st.Items[id] = &state.Item{ID: id, Kind: state.KindIssue, Key: fmt.Sprint(i), Title: "Issue", Role: "coder", Phase: state.PhaseWorking, Worker: name, Created: now, Updated: now}
		st.Agents[name] = &state.Agent{Name: name, Role: "coder", Kind: "claude", PaneID: fmt.Sprintf("p%d", i), Terminal: fmt.Sprintf("t%d", i), ItemID: id, Ready: true, Status: "working", StatusSince: now, StatusSeq: 1}
		hd.agents[name] = &herdr.Agent{Name: name, Agent: "claude", Status: "working", PaneID: fmt.Sprintf("p%d", i), TerminalID: fmt.Sprintf("t%d", i), StateChangeSeq: 1}
	}
	e := New(cfg, st, rs, tracker.None{}, hd, &fakeWT{base: "main"})
	e.Book = bk
	e.Log = log.New(io.Discard, "", 0)
	e.Now = func() time.Time { return now }
	e.Poll(context.Background())

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.Poll(context.Background())
	}
}
