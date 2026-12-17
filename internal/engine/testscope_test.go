package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

func TestTestScope(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.tr.issues["2"] = &tracker.Issue{Key: "2", State: "open", Labels: []string{"Release"}}
	x.reconcile()
	i1, i2 := x.e.St.Items["issue-1"], x.e.St.Items["issue-2"]
	p1, p2 := x.h.lastPrompt(i1.Worker), x.h.lastPrompt(i2.Worker)
	if !strings.Contains(p1, "Tests: incremental") || strings.Contains(p1, "FULL") {
		t.Fatalf("default scope must be incremental:\n%s", p1)
	}
	if !strings.Contains(p2, "Tests: run the FULL test suite") || !strings.Contains(p2, "label `Release`") {
		t.Fatalf("release label must ask for the full suite:\n%s", p2)
	}
	// role text (sent via the system prompt file for claude) carries the policy
	text, err := x.e.Roles["coder"].Render(x.e.vars("x", "coder", nil))
	if err != nil || !strings.Contains(text, "90% line coverage") || !strings.Contains(text, "Do **not** run the full") {
		t.Fatalf("coverage/test policy missing from the role text (%v)", err)
	}
	rv, _ := x.e.Roles["reviewer"].Render(x.e.vars("x", "reviewer", nil))
	if !strings.Contains(rv, "90% unit line coverage") {
		t.Fatal("reviewer does not check coverage")
	}

	// label added mid-work: the running worker is told
	x.tr.issues["1"].Labels = []string{"full-test"}
	x.reconcile()
	if !strings.Contains(x.h.lastPrompt(i1.Worker), "Test scope") || !strings.Contains(x.h.lastPrompt(i1.Worker), "FULL") {
		t.Fatalf("worker not told about the new scope: %q", x.h.lastPrompt(i1.Worker))
	}
	// label removed: back to incremental
	x.tr.issues["1"].Labels = nil
	x.reconcile()
	if i1.FullTests != "" || !strings.Contains(x.h.lastPrompt(i1.Worker), "incremental") {
		t.Fatalf("scope not reset: %+v", i1)
	}
	// a human asks via the coordinator: survives label syncs
	if _, err := x.e.Tests(context.Background(), "issue-1", "full", "phase 1 wrap-up"); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	if !strings.Contains(i1.FullTests, "phase 1 wrap-up") {
		t.Fatalf("manual full scope cleared by label sync: %+v", i1)
	}
	if _, err := x.e.Tests(context.Background(), "issue-1", "incremental", ""); err != nil || i1.FullTests != "" {
		t.Fatalf("back to incremental: %v %+v", err, i1)
	}
	if _, err := x.e.Tests(context.Background(), "issue-1", "everything", ""); err == nil {
		t.Fatal("bad scope accepted")
	}
}

func TestResearcherPromptHasNoTestScope(t *testing.T) {
	x := newHarness(t, nil)
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "researcher", Task: "look into X"}); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	for n, a := range x.e.St.Agents {
		if a.Role == "researcher" && strings.Contains(x.h.lastPrompt(n), "Tests:") {
			t.Fatal("researchers make no code changes: no test scope")
		}
	}
}
