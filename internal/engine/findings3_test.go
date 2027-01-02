package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// setPaneTerminal puts another terminal in the pane, one without our label.
func setPaneTerminal(x *harness, pane, term string) {
	x.h.mu.Lock()
	defer x.h.mu.Unlock()
	p := x.h.panes[pane]
	p.PaneID, p.TerminalID, p.Label = pane, term, ""
	x.h.panes[pane] = p
}

// 17: a pane that failed to close is retried only while it holds the same
// terminal; a reused pane id is left alone.
func TestF17PaneCloseRetryNeedsSameTerminal(t *testing.T) {
	for _, reused := range []bool{true, false} {
		x := newHarness(t, nil)
		x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
		x.reconcile()
		pane := x.e.St.Agents["tm-dev-1"].PaneID
		setPaneTerminal(x, pane, "term-a")
		x.e.St.Agents["tm-dev-1"].Terminal = "term-a" // the terminal it was started in
		x.h.mu.Lock()
		x.h.closeErr = errors.New("herdr busy")
		x.h.mu.Unlock()
		if _, err := x.e.Release(context.Background(), "tm-dev-1"); err != nil {
			t.Fatal(err)
		}
		x.e.Wait()
		x.h.mu.Lock()
		x.h.closeErr = nil
		x.h.mu.Unlock()
		if reused {
			setPaneTerminal(x, pane, "term-b") // someone else's terminal got the id
			x.h.mu.Lock()
			delete(x.h.agents, "tm-dev-1")
			x.h.mu.Unlock()
		}
		x.reconcile()
		closed := false
		x.h.mu.Lock()
		for _, c := range x.h.closed {
			closed = closed || c == pane
		}
		x.h.mu.Unlock()
		if closed == reused {
			t.Fatalf("reused=%v: pane closed %v", reused, closed)
		}
		for _, l := range x.e.St.Leftovers {
			if l.Pane == pane {
				t.Fatalf("reused=%v: leftover kept: %+v", reused, l)
			}
		}
	}
}

// 18: after `sup online` with the owner unconfirmed, queued prompts wait
// until a claim check confirms it.
func TestF18QueuedPromptsWaitForOwner(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.h.setStatus("tm-dev-1", "idle")
	x.poll()
	x.e.GoOffline()
	x.e.mu.Lock()
	x.e.St.Agents["tm-dev-1"].Outbox = []string{"[supervisor] fix the findings"}
	x.e.mu.Unlock()
	x.c.add(time.Hour)
	ct.readErr = errors.New("comments: timeout")
	before := len(x.h.prompts["tm-dev-1"])
	if _, err := x.e.GoOnline(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	x.poll()
	x.c.add(10 * time.Minute)
	x.poll()
	if n := len(x.h.prompts["tm-dev-1"]); n != before {
		t.Fatalf("prompted before its owner was confirmed: %q", x.h.prompts["tm-dev-1"][before:])
	}
	ct.readErr = nil
	x.c.add(x.e.Cfg.Timing.OwnerCheck.Duration + time.Minute)
	x.reconcile()
	x.poll()
	if !strings.Contains(strings.Join(x.h.prompts["tm-dev-1"][before:], "\n"), "fix the findings") {
		t.Fatal("queued prompt not delivered once the owner was confirmed")
	}
}

// 19: offline, reports that need the tracker are refused (nothing is sent
// on, the tracker is not called); handoffs queue.
func TestF19OfflineReportsWait(t *testing.T) {
	x := newHarness(t, nil)
	toReview(t, x)
	x.e.GoOffline()
	before := len(x.h.prompts["tm-dev-1"])
	lists := x.tr.lists
	for _, r := range []struct{ agent, ev string }{{"tm-rev-1", EvFindings}, {"tm-dev-1", EvPushed}, {"tm-rev-1", EvMerged}} {
		_, err := x.e.Report(context.Background(), r.agent, r.ev, 10, "1. [P2] x (comment:1)")
		if err == nil || !strings.Contains(err.Error(), "offline") {
			t.Fatalf("%s %s offline: %v", r.agent, r.ev, err)
		}
	}
	if len(x.h.prompts["tm-dev-1"]) != before || x.tr.lists != lists {
		t.Fatal("offline report reached the coder or the tracker")
	}
	x.e.mu.Lock()
	note := x.e.handoff(context.Background(), x.e.St.Agents["tm-dev-1"], "[supervisor] hello")
	x.e.mu.Unlock()
	if !strings.Contains(note, "offline") || len(x.h.prompts["tm-dev-1"]) != before {
		t.Fatalf("handoff sent offline: %q", note)
	}
}

// 20a: going offline while a reconcile reads the tracker: what it read is
// not acted on (no worker starts).
func TestF20ReconcileStopsWhenOfflineMidRead(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.tr.onList = func() { x.e.GoOffline() }
	x.reconcile()
	if len(x.e.St.Agents) != 0 || len(x.h.startArgs) != 0 {
		t.Fatalf("worker started after going offline: %v", x.e.St.Agents)
	}
}

// 20b: `sup offline` while `sup online` checks the tracker: it stays offline.
func TestF20OfflineDuringOnline(t *testing.T) {
	x := newHarness(t, nil)
	x.e.GoOffline()
	var out string
	x.tr.onList = func() { out = x.e.GoOffline() }
	if _, err := x.e.GoOnline(context.Background(), false); err == nil {
		t.Fatal("online finished although `sup offline` came in")
	}
	if !x.e.IsOffline() || x.e.resuming || !strings.Contains(out, "cancelled") {
		t.Fatalf("offline %v resuming %v: %q", x.e.IsOffline(), x.e.resuming, out)
	}
}

// 21: a PR first taken as external is linked to its issue when the issue
// shows up; no coder starts for it.
func TestF21ExternalPRAdoptedLater(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.ReviewExternalPRs = true })
	withClaims(x)
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", Author: "shaun"}
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.tr.hidden = map[string]bool{"1": true} // missing from the list
	x.reconcile()
	ext := x.e.St.Items["pr-10"]
	if ext == nil {
		t.Fatal("setup: no external item")
	}
	rv := ext.Reviewer
	x.tr.hidden = nil
	x.reconcile()
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it == nil || it.PR != 10 || x.e.St.Items["pr-10"] != nil {
		t.Fatalf("not linked: %+v", it)
	}
	for name := range x.h.startArgs {
		if strings.Contains(name, "-dev-") {
			t.Fatalf("a coder (%s) started for an issue whose PR exists", name)
		}
	}
	if rv != "" && (it.Reviewer != rv || x.e.St.Agents[rv].ItemID != "issue-1") {
		t.Fatalf("review not carried over: reviewer %q", it.Reviewer)
	}
}

// 22: merged outside the flow at another head than the reviewed one.
func TestF22MergedOutsideUnreviewedHead(t *testing.T) {
	x := newHarness(t, nil)
	it := toReview(t, x)
	x.e.mu.Lock()
	it.ReviewSHA = "aaa111"
	x.e.St.Agents["tm-rev-1"].Expecting = false
	x.e.mu.Unlock()
	x.tr.mu.Lock()
	x.tr.prs[10].State, x.tr.prs[10].HeadSHA = "merged", "bbb222"
	x.tr.mu.Unlock()
	x.reconcile()
	if !hasMsg(x, state.MsgFailed, "went in unreviewed") {
		t.Fatal("no unreviewed-commits warning")
	}
}

// 24: removals queued when the daemon drains for a re-exec are not started
// by the last save; their records stay for the next process.
func TestF24NoRemovalStartsWhileDraining(t *testing.T) {
	x := newHarness(t, nil)
	x.e.mu.Lock()
	x.e.removeAsync(state.Leftover{Agent: "tm-dev-9", Worktree: "/repo/.supervisor/worktrees/tm-dev-9", Since: x.c.now()})
	x.e.mu.Unlock()
	if err := x.e.Quiesce(); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	if x.wt.calls != 0 || leftoverAt(x.e.St.Leftovers, "/repo/.supervisor/worktrees/tm-dev-9") < 0 {
		t.Fatalf("removal started during the drain (calls %d) or its record lost", x.wt.calls)
	}
}

var _ = herdr.Pane{}

// Offline, worktree removals wait (they may need the remote); online, they run.
// With claims on, `cleaned` waits too (finishing releases the issue claim).
func TestOfflineDefersRemovalsAndCleaned(t *testing.T) {
	x := newHarness(t, nil)
	withClaims(x)
	toReview(t, x)
	x.tr.prs[10].State = "merged"
	x.report(t, "tm-rev-1", EvMerged, 10, "merged")
	x.e.Wait()
	calls := x.wt.calls
	x.e.GoOffline()
	if _, err := x.e.Report(context.Background(), "tm-dev-1", EvCleaned, 0, "cleaned"); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Fatalf("cleaned offline with claims on: %v", err)
	}
	x.e.mu.Lock()
	x.e.removeAsync(state.Leftover{Agent: "tm-dev-9", Worktree: "/repo/.supervisor/worktrees/tm-dev-9", Since: x.c.now()})
	x.e.save()
	x.e.mu.Unlock()
	x.reconcile()
	if x.wt.calls != calls {
		t.Fatal("removal ran offline")
	}
	if _, err := x.e.GoOnline(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	if x.wt.calls == calls {
		t.Fatal("deferred removal not run after online")
	}
}

// 17 (recheck): an older record with no terminal, and an unnamed terminal in
// the pane now: not closed, the human is told.
func TestF17UnknownTerminalNotClosed(t *testing.T) {
	x := newHarness(t, nil)
	setPaneTerminal(x, "w1:p9", "term-new")
	x.e.mu.Lock()
	x.e.St.Leftovers = append(x.e.St.Leftovers, state.Leftover{Agent: "tm-dev-1", Pane: "w1:p9", Since: x.c.now()})
	x.e.mu.Unlock()
	x.reconcile()
	for _, c := range x.h.closed {
		if c == "w1:p9" {
			t.Fatal("pane of unknown identity closed")
		}
	}
	if !hasMsg(x, state.MsgFYI, "cannot be told") {
		t.Fatal("human not told")
	}
}

// 18 (recheck): a busy agent of an unconfirmed item is held too, and the
// hold survives a restart (it is in the state).
func TestF18HoldCoversBusyAgentsAndRestart(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.h.setStatus("tm-dev-1", "working") // busy: not told to continue
	x.poll()
	x.e.GoOffline()
	x.e.mu.Lock()
	x.e.St.Agents["tm-dev-1"].Outbox = []string{"[supervisor] fix the findings"}
	x.e.mu.Unlock()
	x.c.add(time.Hour)
	ct.readErr = errors.New("comments: timeout")
	if _, err := x.e.GoOnline(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if !x.e.St.OwnerWait["issue-1"] {
		t.Fatal("busy agent's item not held")
	}
	before := len(x.h.prompts["tm-dev-1"])
	x.h.setStatus("tm-dev-1", "idle")
	x.c.add(time.Minute)
	x.poll()
	if len(x.h.prompts["tm-dev-1"]) != before {
		t.Fatal("queued prompt sent to an unconfirmed item's agent")
	}
	// restart: the state is all a new engine has
	b, err := json.Marshal(x.e.St)
	if err != nil {
		t.Fatal(err)
	}
	var st state.State
	if err := json.Unmarshal(b, &st); err != nil || !st.OwnerWait["issue-1"] {
		t.Fatalf("hold not in the saved state: %v", err)
	}
	x.e.mu.Lock()
	x.e.St.OwnerWait = st.OwnerWait
	x.e.mu.Unlock()
	x.poll()
	if len(x.h.prompts["tm-dev-1"]) != before {
		t.Fatal("queued prompt sent after a restart")
	}
}

// 22 (recheck): with the reviewer still expected to report, a merge at an
// unreviewed head is handled (and flagged) at once; a merge at the reviewed
// head waits for the report, but not forever.
func TestF22ReviewerExpectingDoesNotHideMerge(t *testing.T) {
	for _, unreviewed := range []bool{true, false} {
		x := newHarness(t, nil)
		it := toReview(t, x)
		x.e.mu.Lock()
		it.ReviewSHA = "aaa111"
		x.e.mu.Unlock()
		head := "aaa111"
		if unreviewed {
			head = "bbb222"
		}
		x.tr.mu.Lock()
		x.tr.prs[10].State, x.tr.prs[10].HeadSHA = "merged", head
		x.tr.mu.Unlock()
		x.reconcile()
		if unreviewed {
			if it.Phase == state.PhaseReviewing || !hasMsg(x, state.MsgFailed, "went in unreviewed") {
				t.Fatalf("unreviewed merge waited: phase %s", it.Phase)
			}
			continue
		}
		if it.Phase != state.PhaseReviewing {
			t.Fatalf("did not wait for the reviewer's report: %s", it.Phase)
		}
		x.c.add(mergeReportWait + time.Minute)
		x.reconcile()
		if it.Phase == state.PhaseReviewing {
			t.Fatal("waited forever for the reviewer's report")
		}
	}
}

// 27: full acceptance waits for every open issue, in the team's scope or not.
func TestF27FullQAWaitsForAllIssues(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Tracker.ExcludeLabels = []string{"later"} })
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.tr.issues["2"] = &tracker.Issue{Key: "2", State: "open", Labels: []string{"later"}}
	setDispatch(x, false)
	x.reconcile()
	closeAll(x, "1")
	setDispatch(x, true)
	reconcileN(x, 3)
	if len(qaItems(x.e, qaAll)) != 0 {
		t.Fatal("full acceptance with issue #2 still open")
	}
	closeAll(x, "2")
	reconcileN(x, 2)
	if len(qaItems(x.e, qaAll)) != 1 {
		t.Fatal("full acceptance not started once every issue is closed")
	}
}

// A coder starts only on an issue assigned to this account, a reviewer only
// on a PR assigned to it; the PR is assigned before the review prompt.
func TestAssignBeforeWork(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	ct.assignErr = map[string]error{"issue/1": errors.New("403 no permission")}
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	if x.e.St.Items["issue-1"].Worker != "" || len(x.h.startArgs) != 0 {
		t.Fatal("coder started on an issue that could not be assigned")
	}
	ct.mu.Lock()
	ct.assignErr = map[string]error{"pr/10": errors.New("403 no permission")}
	ct.mu.Unlock()
	x.c.add(time.Minute)
	x.reconcile()
	coder := x.e.St.Items["issue-1"].Worker
	if coder == "" {
		t.Fatal("coder not started once the issue could be assigned")
	}
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, coder, EvPR, 10, "")
	x.reconcile()
	if x.e.St.Items["issue-1"].Reviewer != "" {
		t.Fatal("reviewer started on a PR that could not be assigned")
	}
	ct.mu.Lock()
	ct.assignErr = nil
	ct.mu.Unlock()
	assignedAtPrompt := false
	x.h.mu.Lock()
	x.h.onPrompt = func(target, text string) {
		if strings.HasPrefix(target, "tm-rev-") && strings.Contains(text, "Review PR #10") {
			ct.mu.Lock()
			assignedAtPrompt = strings.Contains(strings.Join(ct.assigned, ","), "pr/10")
			ct.mu.Unlock()
		}
	}
	x.h.mu.Unlock()
	x.c.add(time.Minute)
	x.reconcile()
	rv := x.e.St.Items["issue-1"].Reviewer
	if rv == "" || !assignedAtPrompt {
		t.Fatalf("reviewer %q; PR assigned before the review prompt: %v", rv, assignedAtPrompt)
	}
}
