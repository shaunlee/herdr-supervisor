package engine

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// 1: a message number is a message, never also an issue number.
func TestReviewEscalateMessageNotIssue(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.e.mu.Lock()
	m := x.e.msg(state.MsgFailed, "supervisor", "", "tracker error", true) // no item
	it := x.e.St.Items["issue-1"]
	if m.ID != 1 {
		// make the clash: the message number names issue-<n>
		x.e.St.Items["issue-"+strconv.Itoa(m.ID)] = it
	}
	x.e.mu.Unlock()
	if _, err := x.e.Escalate(context.Background(), strconv.Itoa(m.ID), "what now?"); err != nil {
		t.Fatal(err)
	}
	x.e.mu.Lock()
	defer x.e.mu.Unlock()
	if it.Held {
		t.Fatalf("issue held by an escalation of message #%d: %s", m.ID, it.HeldWhy)
	}
	for _, mm := range x.e.St.Messages {
		if strings.HasPrefix(mm.Text, "ESCALATED") && mm.ItemID != "" {
			t.Fatalf("escalation filed under %s", mm.ItemID)
		}
	}
}

// 2: `sup spawn coder --issue N` on an item under way keeps its step; one
// that is not its next step is refused.
func TestReviewSpawnIssueKeepsPhase(t *testing.T) {
	for _, ph := range []string{state.PhaseCleanup, state.PhaseFixing, state.PhaseWorking} {
		x := newHarness(t, nil)
		x.tr.issues["12"] = &tracker.Issue{Key: "12", State: "open", Title: "t"}
		x.e.mu.Lock()
		x.e.St.Items["issue-12"] = &state.Item{ID: "issue-12", Kind: state.KindIssue, Key: "12", Role: "coder", Phase: ph, PR: 4,
			Held: true, HeldWhy: "worker died", Findings: "old findings"}
		x.e.mu.Unlock()
		if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "coder", Issue: "12"}); err != nil {
			t.Fatalf("%s: %v", ph, err)
		}
		x.e.mu.Lock()
		it := x.e.St.Items["issue-12"]
		if it.Phase != ph || it.Held || it.PR != 4 {
			x.e.mu.Unlock()
			t.Fatalf("%s: became %s (held %v, pr %d)", ph, it.Phase, it.Held, it.PR)
		}
		x.e.mu.Unlock()
	}
	x := newHarness(t, nil)
	x.e.mu.Lock()
	x.e.St.Items["issue-12"] = &state.Item{ID: "issue-12", Kind: state.KindIssue, Key: "12", Role: "coder", Phase: state.PhasePROpen, PR: 4}
	x.e.mu.Unlock()
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "coder", Issue: "12"}); err == nil {
		t.Fatal("a coder was queued for an item waiting for review")
	}
	if x.e.St.Items["issue-12"].Phase != state.PhasePROpen {
		t.Fatal("phase changed by a refused request")
	}
}

// 8: a failed issue lookup keeps the title and URL already known.
func TestReviewSpawnIssueLookupFails(t *testing.T) {
	x := newHarness(t, nil)
	x.e.mu.Lock()
	x.e.St.Items["issue-12"] = &state.Item{ID: "issue-12", Kind: state.KindIssue, Key: "12", Title: "Known title", URL: "http://x/12", Phase: state.PhaseQueued}
	x.e.mu.Unlock()
	x.tr.mu.Lock()
	x.tr.getErr = errors.New("timeout")
	x.tr.mu.Unlock()
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "coder", Issue: "12"}); err != nil {
		t.Fatal(err)
	}
	if it := x.e.St.Items["issue-12"]; it.Title != "Known title" || it.URL != "http://x/12" {
		t.Fatalf("title/url wiped: %q %q", it.Title, it.URL)
	}
}

// 3: a half-started agent's pane is closed on recovery only while it still
// holds the agent's terminal; herdr may have given the id to another.
func TestReviewRecoverPaneReused(t *testing.T) {
	for _, reused := range []bool{true, false} {
		x := newHarness(t, nil)
		x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
		x.reconcile()
		x.e.mu.Lock()
		a := x.e.St.Agents["tm-dev-1"]
		a.Ready = false // as if the daemon died while it started
		pane, term := a.PaneID, a.Terminal
		x.e.mu.Unlock()
		if term == "" {
			t.Fatal("spawn did not record the pane's terminal")
		}
		if reused {
			setPaneTerminal(x, pane, "someone-else")
		}
		x.e.Recover(context.Background())
		closed := false
		x.h.mu.Lock()
		for _, c := range x.h.closed {
			closed = closed || c == pane
		}
		x.h.mu.Unlock()
		if closed == reused {
			t.Fatalf("reused=%v: pane closed %v", reused, closed)
		}
	}
}

// 3: the same for an agent that died (no agent in its pane any more) and a
// release: never a pane holding another terminal.
func TestReviewDiedAndReleasedPaneReused(t *testing.T) {
	for _, how := range []string{"died", "released"} {
		x := newHarness(t, nil)
		x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
		x.reconcile()
		pane := x.e.St.Agents["tm-dev-1"].PaneID
		setPaneTerminal(x, pane, "someone-else")
		if how == "died" {
			x.h.mu.Lock()
			delete(x.h.agents, "tm-dev-1")
			x.h.mu.Unlock()
			x.poll()
		} else if _, err := x.e.Release(context.Background(), "tm-dev-1"); err != nil {
			t.Fatal(err)
		}
		x.e.Wait()
		x.h.mu.Lock()
		for _, c := range x.h.closed {
			if c == pane {
				x.h.mu.Unlock()
				t.Fatalf("%s: closed a pane that holds another terminal", how)
			}
		}
		x.h.mu.Unlock()
	}
}

// 5: an auto-answer that does not end the dialog is tried a couple of
// times, then the dialog is forwarded.
func TestReviewAutoAnswerGivesUp(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	a := x.e.St.Agents["tm-dev-1"]
	x.h.screens[a.PaneID] = "Is this a project you trust?\n❯ No, exit\n  Yes, I trust this folder"
	x.h.setStatus("tm-dev-1", "blocked")
	for i := 0; i < 6; i++ {
		x.poll() // the keys do not end it: still blocked, same episode
	}
	if n := len(x.h.keys["tm-dev-1"]); n != maxAutoTries {
		t.Fatalf("auto-answer sent %d times, want %d", n, maxAutoTries)
	}
	n := 0
	for _, m := range x.e.St.Messages {
		if m.Kind == state.MsgBlocked {
			n++
			mustContain(t, m.Text, "auto-answer")
		}
	}
	if n != 1 {
		t.Fatalf("%d BLOCKED message(s), want 1", n)
	}
	// a new episode is answered again
	x.h.setStatus("tm-dev-1", "working")
	x.poll()
	x.h.setStatus("tm-dev-1", "blocked")
	x.poll()
	if n := len(x.h.keys["tm-dev-1"]); n != maxAutoTries+1 {
		t.Fatalf("new dialog not auto-answered: %d", n)
	}
}

// 7: an upgrade does not drain the team while a coordinator restart runs.
func TestReviewQuiesceWaitsForCoordinatorRestart(t *testing.T) {
	x := newHarness(t, nil)
	x.e.mu.Lock()
	x.e.coordRestart = "waiting for the coordinator to be idle"
	x.e.mu.Unlock()
	if err := x.e.Quiesce(); !errors.Is(err, ErrCoordRestart) {
		t.Fatalf("Quiesce during a coordinator restart: %v", err)
	}
	x.e.mu.Lock()
	draining := x.e.draining
	x.e.coordRestart = ""
	x.e.mu.Unlock()
	if draining {
		t.Fatal("drained while the restart runs")
	}
	if err := x.e.Quiesce(); err != nil {
		t.Fatal(err)
	}
	x.e.Resume()
}

// 10: cut texts never split a character.
func TestReviewCutKeepsCharacters(t *testing.T) {
	s := "新增減法功能並補上測試與說明文件"
	for n := 1; n < len(s); n++ {
		if got := oneLine(s, n); !utf8.ValidString(got) {
			t.Fatalf("oneLine(%d) = %q", n, got)
		}
		if got := clip(s, n); !utf8.ValidString(got) {
			t.Fatalf("clip(%d) = %q", n, got)
		}
	}
}

// Round 2 #1: an agent from before Terminal was recorded (a hot upgrade)
// learns it at the next poll, so when its CLI exits its pane is closed and
// the replacement gets the checkout.
func TestReviewTerminalLearnedAtPoll(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.e.mu.Lock()
	a := x.e.St.Agents["tm-dev-1"]
	a.Terminal = "" // as recorded by the old version
	pane, wt := a.PaneID, a.Worktree
	x.e.mu.Unlock()
	x.poll()
	x.e.mu.Lock()
	learned := x.e.St.Agents["tm-dev-1"].Terminal
	x.e.mu.Unlock()
	if learned == "" {
		t.Fatal("terminal not learned at poll")
	}
	// the CLI exits; the pane stays, a shell in the same terminal
	x.h.mu.Lock()
	delete(x.h.agents, "tm-dev-1")
	x.h.mu.Unlock()
	x.poll()
	x.e.Wait()
	closed := false
	x.h.mu.Lock()
	for _, c := range x.h.closed {
		closed = closed || c == pane
	}
	x.h.mu.Unlock()
	if !closed {
		t.Fatal("the dead agent's pane was not closed")
	}
	x.e.mu.Lock()
	for _, l := range x.e.St.Leftovers {
		if l.Pane == pane {
			x.e.mu.Unlock()
			t.Fatalf("left as a leftover: %+v", l)
		}
	}
	x.e.mu.Unlock()
	x.wt.mu.Lock()
	x.wt.reuse = map[string]string{"sup/issue-1": wt} // as git does: the branch's checkout
	x.wt.mu.Unlock()
	x.reconcile()
	x.e.mu.Lock()
	defer x.e.mu.Unlock()
	w := x.e.St.Items["issue-1"].Worker
	if w == "" || x.e.St.Agents[w] == nil || x.e.St.Agents[w].Worktree != wt {
		t.Fatalf("replacement %q did not get the checkout %s", w, wt)
	}
}

// Round 2 #2: on an item under way, a role other than its next step's is
// refused; -m that cannot be used is said so; --keep applies.
func TestReviewSpawnIssueUnderWayRoleAndFlags(t *testing.T) {
	x := newHarness(t, nil)
	x.e.mu.Lock()
	x.e.St.Items["issue-12"] = &state.Item{ID: "issue-12", Kind: state.KindIssue, Key: "12", Role: "coder", Phase: state.PhaseCleanup, PR: 4, Held: true}
	x.e.mu.Unlock()
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "writer", Issue: "12"}); err == nil {
		t.Fatal("a writer accepted for a coder's cleanup")
	}
	if x.e.St.Items["issue-12"].Held != true {
		t.Fatal("a refused request changed the item")
	}
	out, err := x.e.Spawn(context.Background(), SpawnReq{Role: "coder", Issue: "12", Task: "do X", Keep: true})
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, out, "-m was not used")
	if it := x.e.St.Items["issue-12"]; !it.KeepAgent || it.Held {
		t.Fatalf("--keep not applied or still held: %+v", it)
	}
}
