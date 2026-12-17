package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// Agents open in the workspace the coordinator runs in now, asked from herdr
// at the spawn: nothing about it is kept.
func TestAgentsOpenWhereTheCoordinatorRuns(t *testing.T) {
	x := newHarness(t, nil)
	x.h.mu.Lock()
	x.h.agents["tm-coord"].WorkspaceID = "w7"
	x.h.mu.Unlock()
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	if len(x.h.tabWS) == 0 || x.h.tabWS[0] != "w7" {
		t.Fatalf("tabs created in %v", x.h.tabWS)
	}
}

// Without a coordinator, agents open where the daemon runs, while its pane
// still holds the terminal it held at start; otherwise the work waits (no
// agent, nothing held) and the human is told once.
func TestNoCoordinatorUsesTheDaemonsWorkspaceOrWaits(t *testing.T) {
	for _, tc := range []struct {
		name, terminal string
		want           string // "" = nothing starts
	}{
		{"daemon pane holds its terminal", "term-d", "w5"},
		{"daemon pane id reused by another terminal", "term-x", ""},
		{"daemon outside herdr", "", ""},
	} {
		x := newHarness(t, nil)
		x.h.mu.Lock()
		delete(x.h.agents, "tm-coord")
		x.h.panes["w5:p9"] = herdr.Pane{PaneID: "w5:p9", WorkspaceID: "w5", TerminalID: "term-d"}
		x.h.mu.Unlock()
		if tc.terminal != "" {
			x.e.Home.Pane, x.e.Home.Terminal = "w5:p9", tc.terminal
		}
		x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
		x.reconcile()
		x.reconcile()
		it := x.e.St.Items["issue-1"]
		switch {
		case tc.want != "" && (len(x.h.tabWS) == 0 || x.h.tabWS[0] != tc.want):
			t.Errorf("%s: tabs created in %v", tc.name, x.h.tabWS)
		case tc.want == "" && (len(x.h.tabWS) != 0 || it.Worker != "" || it.Held || len(x.e.St.Agents) != 0):
			t.Errorf("%s: started anyway: tabs %v worker %q held %v", tc.name, x.h.tabWS, it.Worker, it.Held)
		case tc.want == "" && (len(x.h.notes) != 1 || !strings.Contains(x.h.notes[0], "sup start")):
			t.Errorf("%s: human told %v", tc.name, x.h.notes)
		}
	}
}

// A spawn keeps the workspace dispatch found for it: a later dispatch that
// finds none (the coordinator gone meanwhile) does not move it, nor leave it
// to herdr to pick one.
func TestSpawnKeepsItsWorkspace(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.e.spawnMu.Lock() // the spawn waits here, after dispatch
	x.e.Reconcile(context.Background())
	x.h.mu.Lock()
	delete(x.h.agents, "tm-coord")
	x.h.mu.Unlock()
	x.tr.issues["2"] = &tracker.Issue{Key: "2", State: "open"}
	x.e.Reconcile(context.Background()) // finds no workspace for issue-2
	x.e.spawnMu.Unlock()
	x.e.Wait()
	if len(x.h.tabWS) == 0 || x.h.tabWS[0] != "w1" {
		t.Fatalf("tabs created in %q", x.h.tabWS)
	}
}

// A coordinator recorded by a pane id (an old `sup up`) whose pane now holds
// another agent, in another workspace, does not choose where agents open.
func TestPaneIDCoordinatorDoesNotChooseTheWorkspace(t *testing.T) {
	x := newHarness(t, nil)
	x.h.mu.Lock()
	delete(x.h.agents, "tm-coord")
	x.h.agents["x-dev-1"] = &herdr.Agent{Name: "x-dev-1", Status: "working", PaneID: "w9:p1", WorkspaceID: "w9"}
	x.h.mu.Unlock()
	x.e.St.Coord.Name = "w9:p1"
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	if len(x.h.tabWS) != 0 {
		t.Fatalf("agents opened in %v", x.h.tabWS)
	}
}
