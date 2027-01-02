package engine

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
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
	if a := x.e.St.Agents["tm-dev-1"]; a == nil || a.Shell == "" {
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
	x.e.St.Agents["tm-dev-1"].Shell = ""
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
	x.e.St.Agents["tm-dev-1"].Shell = ""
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
	for _, label := range []string{"tm-dev-1", "", "mine now"} {
		for _, release := range []bool{false, true} {
			x := startIssue(t)
			name := "tm-dev-1"
			pane := newTerminal(x, name, false)
			setLabel(x, pane, label)
			x.h.agents[name].Name = ""
			x.h.screens[pane] = "private"
			if release {
				if _, err := x.e.Release(context.Background(), name); err != nil {
					t.Fatal(err)
				}
				if _, err := x.e.Hold(context.Background(), "issue-1", false, ""); err != nil {
					t.Fatal(err)
				}
			}
			for range 3 {
				x.c.add(time.Hour)
				x.poll()
				x.reconcile()
			}
			if isClosed(x, pane) || len(x.wt.removed)+len(x.wt.careful) != 0 {
				t.Fatalf("label %q release %v: closed %v, worktrees removed %v %v", label, release, x.h.closed, x.wt.removed, x.wt.careful)
			}
			if w := x.e.St.Items["issue-1"].Worker; w != name && w != "" {
				t.Fatalf("label %q release %v: %s works in the same worktree", label, release, w)
			}
			if n := timesTold(x, "needs a look") + timesTold(x, "was left open"); n != 1 || timesTold(x, "private") != 0 {
				t.Fatalf("label %q release %v: told %d times, screen shown %d", label, release, n, timesTold(x, "private"))
			}
			_ = x.h.PaneClose(context.Background(), pane) // the human is done
			for range 3 {
				x.poll()
				x.reconcile()
			}
			if w := x.e.St.Items["issue-1"].Worker; w == name || w == "" {
				t.Fatalf("label %q release %v: nobody took over (%q)", label, release, w)
			}
		}
	}
}

func setLabel(x *harness, pane, label string) {
	x.h.mu.Lock()
	defer x.h.mu.Unlock()
	p := x.h.panes[pane]
	p.Label = label
	x.h.panes[pane] = p
}

func timesTold(x *harness, text string) int {
	n := 0
	for _, m := range x.e.St.Messages {
		if strings.Contains(m.Text, text) {
			n++
		}
	}
	return n
}

// Somebody works in the agent's worktree, with nothing else of the agent's.
func TestWorktreeWithSomebodyInItIsHeld(t *testing.T) {
	x := startIssue(t)
	a := *x.e.St.Agents["tm-dev-1"]
	pane := newTerminal(x, a.Name, false)
	setLabel(x, pane, "")
	x.h.mu.Lock()
	p := x.h.panes[pane]
	p.ForegroundCwd = a.Worktree + "/src"
	x.h.panes[pane] = p
	x.h.agents[a.Name].Name, x.h.agents[a.Name].AgentSession = "", session("theirs")
	x.h.mu.Unlock()
	x.poll()
	x.reconcile()
	if isClosed(x, pane) || x.e.St.Items["issue-1"].Worker != a.Name {
		t.Fatalf("closed %v, worker %q", x.h.closed, x.e.St.Items["issue-1"].Worker)
	}
}

func TestSomebodyElsesPaneIsNotRead(t *testing.T) {
	x := startIssue(t)
	pane := newTerminal(x, "tm-dev-1", false)
	setLabel(x, pane, "")
	delete(x.h.agents, "tm-dev-1")
	x.h.screens[pane] = "private"
	x.poll()
	if x.e.St.Agents["tm-dev-1"] != nil || isClosed(x, pane) || timesTold(x, "private") != 0 || timesTold(x, "exited unexpectedly") != 1 {
		t.Fatalf("closed %v, messages %d", x.h.closed, timesTold(x, "private"))
	}
}

// Nothing is learnt from, or typed into, an agent that is not proven to be
// ours: an older record, or a shell PID that cannot be read.
func TestUnprovenAgentIsNotTouched(t *testing.T) {
	for _, how := range []string{"older record", "pid timeout", "no pid", "no start"} {
		x := startIssue(t)
		x.h.defaultScreen = ""
		a := x.e.St.Agents["tm-dev-1"]
		own := a.Session
		pane := newTerminal(x, a.Name, false)
		switch how {
		case "older record":
			a.Shell = ""
			x.h.agents[a.Name].AgentSession = session("somebody-elses")
		case "pid timeout":
			x.h.pidErr = map[string]error{pane: errors.New("timeout")}
		case "no pid":
			x.h.shells[x.h.panes[pane].TerminalID] = -1
		case "no start":
			x.e.Started = func(int) (string, error) { return "", errors.New("no such process") }
		}
		a.Outbox = []string{"queued"}
		prompts := x.h.promptCount(a.Name)
		x.h.screens[pane] = "Is this a project you trust?\n❯ No, exit\n  Yes, I trust this folder"
		x.h.setStatus(a.Name, "blocked")
		x.poll()
		x.h.setStatus(a.Name, "idle")
		x.c.add(time.Hour)
		x.poll()
		if _, err := x.e.Tell(context.Background(), a.Name, "go on"); err == nil {
			t.Fatalf("%s: told", how)
		}
		if _, err := x.e.Keys(context.Background(), a.Name, []string{"enter"}); err == nil {
			t.Fatalf("%s: keys sent", how)
		}
		if x.h.promptCount(a.Name) != prompts || len(x.h.keys[a.Name]) != 0 || len(a.Outbox) != 1 {
			t.Fatalf("%s: typed into it: keys %v, outbox %v", how, x.h.keys, a.Outbox)
		}
		if lastSession(a) != own || timesTold(x, "needs a look") != 1 {
			t.Fatalf("%s: session %q (was %q), asked %d times", how, lastSession(a), own, timesTold(x, "needs a look"))
		}
		if _, err := x.e.Release(context.Background(), a.Name); err != nil {
			t.Fatal(err)
		}
		if isClosed(x, pane) {
			t.Fatalf("%s: closed", how)
		}
	}
}

// A reboot may give a pane the PID it had.
func TestReusedShellPIDProvesNothing(t *testing.T) {
	for _, theirs := range []bool{true, false} {
		x := startIssue(t)
		pane := newTerminal(x, "tm-dev-1", true)
		x.h.boot++
		if theirs {
			setLabel(x, pane, "")
			x.h.agents["tm-dev-1"].Name, x.h.agents["tm-dev-1"].AgentSession = "somebody", session("theirs")
			if _, err := x.e.Release(context.Background(), "tm-dev-1"); err != nil {
				t.Fatal(err)
			}
		} else {
			x.poll()
		}
		if isClosed(x, pane) == theirs || x.e.St.Agents["tm-dev-1"] != nil {
			t.Fatalf("theirs %v: closed %v", theirs, x.h.closed)
		}
	}
}

// A state file from before Hold: the checkout an open pane may still use is
// found again, and neither reused nor removed.
func TestOlderLeftoverPaneHoldsItsCheckout(t *testing.T) {
	for _, known := range []string{"item", "cwd", "name"} {
		x := startIssue(t)
		a := *x.e.St.Agents["tm-dev-1"]
		x.h.closeErr = errors.New("herdr busy")
		if _, err := x.e.Release(context.Background(), a.Name); err != nil {
			t.Fatal(err)
		}
		it := x.e.St.Items["issue-1"]
		var old state.Leftover
		if err := json.Unmarshal([]byte(`{"agent":"tm-dev-1","pane":"`+a.PaneID+`","terminal":"`+a.Terminal+`","since":"2026-01-01T00:00:00Z","tries":1}`), &old); err != nil {
			t.Fatal(err)
		}
		x.e.St.Leftovers = []state.Leftover{old}
		want := a.Worktree
		switch known {
		case "item":
			want = x.e.Cfg.WorktreeDir() + "/tm-dev-0" // taken over from an earlier agent
			it.KeptWorktree = want
		case "cwd":
			want = x.e.Cfg.WorktreeDir() + "/tm-dev-0"
			it.WorkerNames = nil
			x.h.mu.Lock()
			p := x.h.panes[a.PaneID]
			p.Cwd = want + "/src"
			x.h.panes[a.PaneID] = p
			x.h.mu.Unlock()
		case "name":
			it.WorkerNames = nil
		}
		x.wt.reuse = map[string]string{a.Branch: want}
		x.e.Recover(context.Background())
		if got := x.e.St.Leftovers[0].Hold; got != want {
			t.Fatalf("%s: holds %q, want %q", known, got, want)
		}
		if _, err := x.e.Hold(context.Background(), it.ID, false, ""); err != nil {
			t.Fatal(err)
		}
		x.reconcile()
		if it.Worker != "" {
			t.Fatalf("%s: %s got the checkout", known, it.Worker)
		}
		x.e.mu.Lock()
		x.e.removeAsync(state.Leftover{Agent: it.ID, Worktree: want, Careful: true})
		x.e.mu.Unlock()
		x.reconcile()
		if len(x.wt.removed)+len(x.wt.careful) != 0 {
			t.Fatalf("%s: checkout removed", known)
		}
		x.h.closeErr = nil
		for range 3 {
			x.reconcile()
		}
		if !isClosed(x, a.PaneID) || it.Worker == "" {
			t.Fatalf("%s: does not go on: %+v", known, x.e.St.Leftovers)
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
	mustContain(t, queued, "the supervisor retries")
	if x.h.promptCount(a.Name) != prompts {
		t.Fatal("prompted")
	}
	// it turns out to be a handoff: what was queued goes out
	x.h.agents[a.Name].AgentSession = own
	x.h.shells[x.h.panes[pane].TerminalID], _ = strconv.Atoi(strings.Fields(a.Shell)[0])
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

// The agent's name or its label alone is part of the evidence: not ours to
// close, and not somebody else's either.
func TestNameOrLabelAloneIsUnsure(t *testing.T) {
	for _, c := range []struct {
		name, label string
		want        paneOwner
	}{{"tm-dev-1", "", paneUnsure}, {"", "tm-dev-1", paneUnsure}, {"", "", paneGone}} {
		x := startIssue(t)
		l := x.e.paneOf(x.e.St.Agents["tm-dev-1"])
		pane := newTerminal(x, "tm-dev-1", false)
		setLabel(x, pane, c.label)
		x.h.agents["tm-dev-1"].Name, x.h.agents["tm-dev-1"].AgentSession = c.name, session("theirs")
		if got, err := x.e.identify(context.Background(), l); got != c.want || err != nil {
			t.Fatalf("name %q label %q: %v, %v, want %v", c.name, c.label, got, err, c.want)
		}
	}
}
