package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

func session(id string) *struct {
	Value string `json:"value"`
} {
	return &struct {
		Value string `json:"value"`
	}{id}
}

// newTerminal is what every herdr restart and handoff does to a pane: the same
// pane ID, label, agent name and session in a new terminal. A handoff keeps the
// shell, a restart does not.
func newTerminal(x *harness, agent string, keepShell bool) string {
	a := x.e.St.Agents[agent]
	x.h.mu.Lock()
	defer x.h.mu.Unlock()
	p := x.h.panes[a.PaneID]
	shell := x.h.shellOf(p.TerminalID)
	p.TerminalID += "-new"
	if keepShell {
		x.h.shells[p.TerminalID] = shell
	}
	x.h.panes[a.PaneID] = p
	if ha := x.h.agents[agent]; ha != nil {
		ha.TerminalID, ha.AgentSession = p.TerminalID, session(a.Session)
	}
	return a.PaneID
}

func startIssue(t *testing.T) *harness {
	t.Helper()
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	if a := x.e.St.Agents["tm-dev-1"]; a == nil || a.ShellPID == 0 {
		t.Fatalf("no worker, or its shell is not recorded at spawn: %+v", a)
	}
	a := x.e.St.Agents["tm-dev-1"]
	x.wt.reuse = map[string]string{a.Branch: a.Worktree} // as git does: a branch has one checkout
	return x
}

func isClosed(x *harness, pane string) bool {
	x.h.mu.Lock()
	defer x.h.mu.Unlock()
	return slices.Contains(x.h.closed, pane)
}

func TestRestartedWorkerIsReplacedOnce(t *testing.T) {
	x := startIssue(t)
	old := *x.e.St.Agents["tm-dev-1"]
	pane := newTerminal(x, "tm-dev-1", false)
	prompts := x.h.promptCount("tm-dev-1")
	x.poll()
	if !isClosed(x, pane) || x.e.St.Agents["tm-dev-1"] != nil {
		t.Fatalf("closed %v, still on the roster %v", x.h.closed, x.e.St.Agents["tm-dev-1"] != nil)
	}
	if x.h.promptCount("tm-dev-1") != prompts {
		t.Fatal("an agent without its role was prompted")
	}
	x.reconcile()
	x.poll()
	it := x.e.St.Items["issue-1"]
	a := x.e.St.Agents[it.Worker]
	if a == nil || a.Name == "tm-dev-1" || a.Worktree != old.Worktree || a.Branch != old.Branch {
		t.Fatalf("replacement %+v, want one in %s", a, old.Worktree)
	}
	if it.Respawns != 0 || it.Held || len(x.e.St.Agents) != 1 {
		t.Fatalf("respawns %d, held %v, agents %d", it.Respawns, it.Held, len(x.e.St.Agents))
	}
	mustContain(t, x.h.lastPrompt(a.Name), "git status")
	if len(x.wt.removed)+len(x.wt.careful) != 0 {
		t.Fatal("the worktree was removed")
	}
	if !hasMsg(x, state.MsgFYI, "herdr restarted tm-dev-1") {
		t.Fatal("the coordinator was not told")
	}
}

func TestRestartedReviewerIsReplaced(t *testing.T) {
	x := startIssue(t)
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", HeadSHA: "aaaa"}
	x.report(t, "tm-dev-1", EvPR, 10, "done")
	x.reconcile()
	x.poll()
	it := x.e.St.Items["issue-1"]
	old := it.Reviewer
	if x.e.St.Agents[old] == nil {
		t.Fatalf("no reviewer: %+v", it)
	}
	pane := newTerminal(x, old, false)
	x.poll()
	x.reconcile()
	if !isClosed(x, pane) || it.Reviewer == old || x.e.St.Agents[it.Reviewer] == nil {
		t.Fatalf("closed %v, reviewer %q (was %q)", x.h.closed, it.Reviewer, old)
	}
}

// herdr lists an agent it is yet to resume: nothing runs in its pane.
func TestAgentHerdrHasYetToResumeIsReplaced(t *testing.T) {
	x := startIssue(t)
	pane := newTerminal(x, "tm-dev-1", false)
	x.h.pidErr = map[string]error{pane: &herdr.Error{Code: "pane_not_found"}}
	x.poll()
	if !isClosed(x, pane) || x.e.St.Agents["tm-dev-1"] != nil {
		t.Fatal("not replaced")
	}
}

func TestHandoffKeepsTheAgent(t *testing.T) {
	x := startIssue(t)
	pane := newTerminal(x, "tm-dev-1", true)
	x.poll()
	a := x.e.St.Agents["tm-dev-1"]
	if a == nil || isClosed(x, pane) || a.Terminal != x.h.panes[pane].TerminalID {
		t.Fatalf("agent %+v, closed %v", a, x.h.closed)
	}
}

func TestReleaseRightAfterHandoffClosesThePane(t *testing.T) {
	x := startIssue(t)
	pane := newTerminal(x, "tm-dev-1", true)
	x.h.agents["tm-dev-1"].AgentSession = nil
	if _, err := x.e.Release(context.Background(), "tm-dev-1"); err != nil {
		t.Fatal(err)
	}
	if !isClosed(x, pane) {
		t.Fatal("pane left open")
	}
}

// A shell PID that cannot be read says nothing: the agent waits for the next look.
func TestUnreadableShellPIDDecidesNothing(t *testing.T) {
	x := startIssue(t)
	pane := newTerminal(x, "tm-dev-1", false)
	x.h.pidErr = map[string]error{pane: errors.New("timeout")}
	x.poll()
	if x.e.St.Agents["tm-dev-1"] == nil || isClosed(x, pane) {
		t.Fatal("decided without knowing")
	}
}

func TestRestartedAgentInAnotherSessionIsHeldAndAskedAbout(t *testing.T) {
	for _, reported := range []string{"", "somebody-elses"} {
		x := startIssue(t)
		own := x.e.St.Agents["tm-dev-1"].Session
		pane := newTerminal(x, "tm-dev-1", false)
		x.h.agents["tm-dev-1"].AgentSession = session(reported)
		x.h.setStatus("tm-dev-1", "idle")
		prompts := x.h.promptCount("tm-dev-1")
		x.poll()
		if hasMsg(x, state.MsgFYI, "needs a look") {
			t.Fatal("asked at once: the session may only be late")
		}
		for range 3 {
			x.c.add(time.Hour)
			x.poll()
		}
		if x.e.St.Agents["tm-dev-1"] == nil || isClosed(x, pane) || x.h.promptCount("tm-dev-1") != prompts {
			t.Fatalf("session %q: not held", reported)
		}
		n := 0
		for _, m := range x.e.St.Messages {
			if strings.Contains(m.Text, "needs a look") {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("asked %d times", n)
		}
		x.h.agents["tm-dev-1"].AgentSession = session(own) // it was only late
		x.poll()
		if !isClosed(x, pane) {
			t.Fatal("the evidence was lost while waiting")
		}
	}
}

// State from before shell PIDs were recorded cannot tell a restart from a handoff.
func TestOlderRecordIsOnlyAskedAbout(t *testing.T) {
	x := startIssue(t)
	pane := newTerminal(x, "tm-dev-1", false)
	x.e.St.Agents["tm-dev-1"].ShellPID = 0
	x.poll()
	x.poll()
	if x.e.St.Agents["tm-dev-1"] == nil || isClosed(x, pane) || !hasMsg(x, state.MsgFYI, "needs a look") {
		t.Fatal("want it kept and asked about")
	}
	if _, err := x.e.Release(context.Background(), "tm-dev-1"); err != nil {
		t.Fatal(err)
	}
	if !isClosed(x, pane) {
		t.Fatal("released, but its pane stays open")
	}
}

func TestShellPIDOfAnOlderRecordIsFilledIn(t *testing.T) {
	x := startIssue(t)
	x.e.St.Agents["tm-dev-1"].ShellPID = 0
	x.poll()
	pane := newTerminal(x, "tm-dev-1", false)
	x.poll()
	if !isClosed(x, pane) {
		t.Fatal("not replaced")
	}
}

func TestNoReplacementWhileTheOldPaneIsOpen(t *testing.T) {
	x := startIssue(t)
	pane := newTerminal(x, "tm-dev-1", false)
	x.h.closeErr = errors.New("herdr busy")
	x.poll()
	x.reconcile()
	if x.e.St.Items["issue-1"].Worker != "tm-dev-1" || len(x.e.St.Agents) != 1 {
		t.Fatal("replaced while the old one may still work in the worktree")
	}
	x.h.closeErr = nil
	x.poll()
	x.reconcile()
	if w := x.e.St.Items["issue-1"].Worker; !isClosed(x, pane) || w == "tm-dev-1" || w == "" {
		t.Fatalf("worker %q after the pane could be closed", w)
	}
}

func TestHeldItemGetsNoReplacement(t *testing.T) {
	x := startIssue(t)
	x.e.St.Items["issue-1"].Held = true
	pane := newTerminal(x, "tm-dev-1", false)
	x.poll()
	x.reconcile()
	if !isClosed(x, pane) || len(x.e.St.Agents) != 0 || x.e.St.Items["issue-1"].KeptWorktree == "" {
		t.Fatalf("closed %v, agents %d, item %+v", x.h.closed, len(x.e.St.Agents), x.e.St.Items["issue-1"])
	}
}

func TestShellLeftByARestartIsClosed(t *testing.T) {
	x := startIssue(t)
	pane := newTerminal(x, "tm-dev-1", false)
	delete(x.h.agents, "tm-dev-1")
	x.poll()
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if !isClosed(x, pane) || it.Respawns != 0 || it.Worker == "tm-dev-1" || it.Worker == "" {
		t.Fatalf("closed %v, item %+v", x.h.closed, it)
	}
}

func TestRecoverClosesAHalfStartedAgentAfterARestart(t *testing.T) {
	x := startIssue(t)
	x.e.St.Agents["tm-dev-1"].Ready = false
	pane := newTerminal(x, "tm-dev-1", false)
	x.e.Recover(context.Background())
	if !isClosed(x, pane) {
		t.Fatal("pane left open")
	}
}

func TestLeftoverPaneIsClosedAfterARestart(t *testing.T) {
	x := startIssue(t)
	x.h.closeErr = errors.New("herdr busy")
	a := *x.e.St.Agents["tm-dev-1"]
	pane := newTerminal(x, "tm-dev-1", false)
	if _, err := x.e.Release(context.Background(), a.Name); err != nil {
		t.Fatal(err)
	}
	x.h.closeErr = nil
	x.reconcile()
	if !isClosed(x, pane) || len(x.e.St.Leftovers) != 0 {
		t.Fatalf("closed %v, leftovers %+v", x.h.closed, x.e.St.Leftovers)
	}
}

// An agent that may still be ours keeps its worktree to itself: it is neither
// removed nor given to a new worker until the pane is gone.
func TestUnsurePaneHoldsItsWorktree(t *testing.T) {
	x := startIssue(t)
	wt := x.e.St.Agents["tm-dev-1"].Worktree
	pane := newTerminal(x, "tm-dev-1", false)
	x.h.agents["tm-dev-1"].AgentSession = nil
	if _, err := x.e.Release(context.Background(), "tm-dev-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.e.Hold(context.Background(), "issue-1", false, ""); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	x.reconcile()
	if isClosed(x, pane) || len(x.e.St.Agents) != 0 {
		t.Fatalf("closed %v, agents %d", x.h.closed, len(x.e.St.Agents))
	}
	if !hasMsg(x, state.MsgFYI, "was left open") {
		t.Fatal("the coordinator was not told")
	}
	x.e.mu.Lock()
	x.e.removeAsync(state.Leftover{Agent: "issue-1", Worktree: wt, Careful: true})
	x.e.mu.Unlock()
	x.reconcile()
	if len(x.wt.removed)+len(x.wt.careful) != 0 {
		t.Fatal("worktree removed under an agent")
	}
	_ = x.h.PaneClose(context.Background(), pane)
	for range 3 {
		x.reconcile()
	}
	if len(x.wt.removed)+len(x.wt.careful) == 0 || x.e.St.Items["issue-1"].Worker == "" {
		t.Fatalf("not going on once the pane is gone: %+v", x.e.St.Items["issue-1"])
	}
}

// Only a shell came back, and the human resumed the conversation in it.
func TestSessionResumedByAHumanIsLeftAlone(t *testing.T) {
	for _, label := range []string{"tm-dev-1", ""} {
		x := startIssue(t)
		a := *x.e.St.Agents["tm-dev-1"]
		pane := newTerminal(x, "tm-dev-1", false)
		p := x.h.panes[pane]
		p.Label = label
		x.h.panes[pane] = p
		x.h.agents["tm-dev-1"].Name = ""
		if label == "" {
			if _, err := x.e.Release(context.Background(), a.Name); err != nil {
				t.Fatal(err)
			}
		}
		for range 3 {
			x.c.add(time.Hour)
			x.poll()
			x.reconcile()
		}
		if isClosed(x, pane) || len(x.wt.removed)+len(x.wt.careful) != 0 {
			t.Fatalf("label %q: closed %v, worktrees removed %v %v", label, x.h.closed, x.wt.removed, x.wt.careful)
		}
		if w := x.e.St.Items["issue-1"].Worker; w != a.Name && w != "" {
			t.Fatalf("label %q: %s works in the same worktree", label, w)
		}
		n := 0
		for _, m := range x.e.St.Messages {
			if strings.Contains(m.Text, "needs a look") || strings.Contains(m.Text, "was left open") {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("label %q: told %d times", label, n)
		}
	}
}

func TestDoubtedAgentGetsNothing(t *testing.T) {
	x := startIssue(t)
	pane := newTerminal(x, "tm-dev-1", false)
	own := x.h.agents["tm-dev-1"].AgentSession
	x.h.agents["tm-dev-1"].AgentSession = nil
	x.poll()
	a, prompts := x.e.St.Agents["tm-dev-1"], x.h.promptCount("tm-dev-1")
	if _, err := x.e.Tell(context.Background(), a.Name, "go on"); err == nil {
		t.Fatal("told")
	}
	if _, err := x.e.Keys(context.Background(), a.Name, []string{"enter"}); err == nil || len(x.h.keys[a.Name]) != 0 {
		t.Fatal("keys sent")
	}
	x.e.mu.Lock()
	queued := x.e.handoff(context.Background(), a, "findings")
	x.e.mu.Unlock()
	mustContain(t, queued, "queued")
	if x.h.promptCount(a.Name) != prompts {
		t.Fatal("prompted")
	}
	// it turns out to be a handoff: what was queued goes out
	x.h.agents[a.Name].AgentSession = own
	x.h.shells[x.h.panes[pane].TerminalID] = a.ShellPID
	x.h.setStatus(a.Name, "idle")
	x.poll()
	if x.h.lastPrompt(a.Name) != "findings" {
		t.Fatalf("still held: %q", x.h.lastPrompt(a.Name))
	}
}

func TestNoShellPIDDecidesNothing(t *testing.T) {
	for _, gone := range []bool{false, true} {
		x := startIssue(t)
		pane := newTerminal(x, "tm-dev-1", false)
		x.h.shells[x.h.panes[pane].TerminalID] = -1
		if gone {
			delete(x.h.agents, "tm-dev-1")
		}
		x.poll()
		if x.e.St.Agents["tm-dev-1"] == nil || isClosed(x, pane) {
			t.Fatalf("agent gone %v: decided without knowing", gone)
		}
	}
}
