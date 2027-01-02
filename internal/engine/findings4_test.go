package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// 18 (round 6): the first save that says "online" already holds the items
// whose owner is not yet confirmed, so a daemon restarted from that snapshot
// sends nothing queued before the checks.
func TestF18OnlineSnapshotHolds(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.h.setStatus("tm-dev-1", "idle")
	x.poll()
	x.e.GoOffline()
	x.c.add(time.Hour)
	var snap *state.State
	ct.onComments = func(kind, key string) {
		if snap != nil {
			return
		}
		x.e.mu.Lock() // claimChecks reads without the lock: this is what was saved
		b, err := json.Marshal(x.e.St)
		x.e.mu.Unlock()
		if err != nil {
			t.Error(err)
			return
		}
		snap = &state.State{}
		if err := json.Unmarshal(b, snap); err != nil {
			t.Error(err)
		}
	}
	if _, err := x.e.GoOnline(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if snap == nil {
		t.Fatal("no claim check ran")
	}
	if snap.Offline || !snap.OwnerWait["issue-1"] {
		t.Fatalf("online snapshot before the checks: offline=%v hold=%v", snap.Offline, snap.OwnerWait)
	}
	if x.e.St.OwnerWait["issue-1"] {
		t.Fatal("hold kept after the owner was confirmed")
	}
}

// 18 (round 6): a claim result that no longer applies (the item's agents
// changed while it was read) does not lift the hold.
func TestF18StaleResultKeepsHold(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.e.GoOffline()
	x.c.add(time.Hour)
	changed := false
	ct.onComments = func(kind, key string) {
		if changed || kind != "issue" {
			return
		}
		changed = true
		x.e.mu.Lock()
		x.e.St.Items["issue-1"].Reviewer = "tm-rev-9" // changed meanwhile
		x.e.mu.Unlock()
	}
	if _, err := x.e.GoOnline(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	x.e.mu.Lock()
	defer x.e.mu.Unlock()
	if !changed {
		t.Fatal("no claim check ran")
	}
	if !x.e.St.OwnerWait["issue-1"] {
		t.Fatal("a discarded result lifted the hold")
	}
	if !x.e.St.Items["issue-1"].OwnerChecked.IsZero() {
		t.Fatal("not checked again at the next reconcile")
	}
}

// 28: two pushes while the reviewer is blocked. The base of the second
// incremental prompt is the commit a finished round covered (A), not B,
// which was only announced.
func TestF28IncrementalBaseIsReviewedCommit(t *testing.T) {
	x := newHarness(t, nil)
	reviewWithHead(t, x, "aaaa1111")
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad")
	x.h.setStatus("tm-rev-1", "blocked")
	x.poll()
	for _, sha := range []string{"bbbb2222", "cccc3333"} {
		x.tr.prs[10].HeadSHA = sha
		x.report(t, "tm-dev-1", EvPushed, 10, "fixed "+sha)
	}
	x.h.setStatus("tm-rev-1", "idle")
	x.poll()
	all := strings.Join(x.h.allPrompts("tm-rev-1"), "\n---\n")
	mustContain(t, all, "git diff aaaa1111 cccc3333")
	if strings.Contains(all, "git diff bbbb2222") {
		t.Fatalf("B, never reviewed, used as the base:\n%s", all)
	}
}

// 28: findings for a round whose head moved meanwhile do not make the moved
// head the base: what the reviewer covered is unknown, so the base stays at
// the last commit a round covered in full.
func TestF28FindingsAfterMovedRoundKeepOldBase(t *testing.T) {
	x := newHarness(t, nil)
	it := reviewWithHead(t, x, "aaaa1111")
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad")
	x.tr.prs[10].HeadSHA = "bbbb2222"
	x.report(t, "tm-dev-1", EvPushed, 10, "fixed")
	x.tr.prs[10].HeadSHA = "cccc3333" // pushed again while round 2 runs
	x.report(t, "tm-dev-1", EvPushed, 10, "more")
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:2 still bad")
	if it.ReviewedSHA != "aaaa1111" {
		t.Fatalf("base after a moved round: %q", it.ReviewedSHA)
	}
	x.tr.prs[10].HeadSHA = "dddd4444"
	x.report(t, "tm-dev-1", EvPushed, 10, "fixed again")
	mustContain(t, x.h.lastPrompt("tm-rev-1"), "git diff aaaa1111 dddd4444")
	// an unmoved round moves the base
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:3 nit")
	if it.ReviewedSHA != "dddd4444" {
		t.Fatalf("base after a clean round: %q", it.ReviewedSHA)
	}
}

// 29: a release whose pane does not close keeps the (maybe still running)
// agent's scratch dir; it goes once the pane is closed.
func TestF29ScratchWaitsForPaneClose(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	report := filepath.Join(x.e.Cfg.ScratchDir("tm-dev-1"), "report.md")
	if err := os.WriteFile(report, []byte("not sent yet"), 0o600); err != nil {
		t.Fatal(err)
	}
	x.h.closeErr = errFake
	if _, err := x.e.Release(context.Background(), "tm-dev-1"); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	if _, err := os.Stat(report); err != nil {
		t.Fatalf("scratch of an agent whose pane did not close was removed: %v", err)
	}
	// the hourly sweep leaves it too, however long it has been unchanged
	old := time.Now().Add(-orphanGrace - time.Hour)
	if err := os.Chtimes(x.e.Cfg.ScratchDir("tm-dev-1"), old, old); err != nil {
		t.Fatal(err)
	}
	x.e.mu.Lock()
	x.e.sweepScratch()
	x.e.mu.Unlock()
	if _, err := os.Stat(report); err != nil {
		t.Fatalf("swept while its pane is still open: %v", err)
	}
	x.h.closeErr = nil
	x.reconcile()
	x.reconcile()
	if _, err := os.Stat(x.e.Cfg.ScratchDir("tm-dev-1")); !os.IsNotExist(err) {
		t.Fatalf("scratch kept after the pane closed: %v", err)
	}
}

// 27 (round 6): the open list can be narrowed by the tracker query itself
// (jira_jql) or cut by its limit, so an empty list is not "every issue
// closed": the tracker's whole-project count decides.
func TestF27FullQAAsksTheWholeProject(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.tr.issues["2"] = &tracker.Issue{Key: "2", State: "open"}
	x.tr.hidden = map[string]bool{"2": true} // outside the team's query
	setDispatch(x, false)
	x.reconcile()
	closeAll(x, "1")
	setDispatch(x, true)
	reconcileN(x, 3)
	if len(qaItems(x.e, qaAll)) != 0 {
		t.Fatal("full acceptance while issue #2 (outside the query) is open")
	}
	// the count cannot be had: no acceptance, the coordinator is told once
	x.tr.mu.Lock()
	x.tr.openErr = errors.New("jira: set tracker.jira_project")
	x.tr.mu.Unlock()
	closeAll(x, "2")
	for i := 0; i < 3; i++ {
		x.c.add(qaConfirmEvery + time.Minute)
		x.reconcile()
	}
	if len(qaItems(x.e, qaAll)) != 0 {
		t.Fatal("full acceptance without the whole-project count")
	}
	n := 0
	for _, m := range x.e.St.Messages {
		if strings.Contains(m.Text, "cannot be checked") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("told %d times", n)
	}
	x.tr.mu.Lock()
	x.tr.openErr = nil
	x.tr.mu.Unlock()
	x.c.add(qaConfirmEvery + time.Minute)
	reconcileN(x, 2)
	if len(qaItems(x.e, qaAll)) != 1 {
		t.Fatal("full acceptance not started once the whole project is closed")
	}
}

// 18 (round 7): while an item's owner is unconfirmed after `sup online`, a
// worker's own report does not move it either (no merge accepted, no issue
// closed); once confirmed, the same report goes through.
func TestF18ReportsWaitForOwner(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	it := toReview(t, x)
	x.e.GoOffline()
	x.c.add(time.Hour)
	ct.mu.Lock()
	ct.readErr = errors.New("comments: timeout")
	ct.mu.Unlock()
	if _, err := x.e.GoOnline(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if !x.e.St.OwnerWait["issue-1"] {
		t.Fatal("setup: item not held")
	}
	x.tr.prs[10].State = "merged"
	if _, err := x.e.Report(context.Background(), "tm-rev-1", EvMerged, 10, "merged"); err == nil {
		t.Fatal("merge report accepted before the owner was confirmed")
	}
	if it.Phase != state.PhaseReviewing || x.tr.issues["1"].State != "open" {
		t.Fatalf("item moved: phase %s issue %s", it.Phase, x.tr.issues["1"].State)
	}
	ct.mu.Lock()
	ct.readErr = nil
	ct.mu.Unlock()
	x.c.add(x.e.Cfg.Timing.OwnerCheck.Duration + time.Minute)
	x.reconcile()
	if x.e.St.OwnerWait["issue-1"] {
		t.Fatal("hold not lifted after the check")
	}
	x.report(t, "tm-rev-1", EvMerged, 10, "merged")
	if it.Phase != state.PhaseCleanup {
		t.Fatalf("phase %s after the owner was confirmed", it.Phase)
	}
}

// 28 (round 7): a replacement reviewer has not seen the PR: a push during its
// round asks for a full review, not an incremental one from the commit its
// predecessor reviewed.
func TestF28ReplacementReviewerReviewsInFull(t *testing.T) {
	x := newHarness(t, nil)
	it := reviewWithHead(t, x, "aaaa1111")
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad")
	if _, err := x.e.Release(context.Background(), "tm-rev-1"); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	x.e.mu.Lock()
	it.Held, it.HeldWhy = false, "" // the coordinator lets it go on
	x.e.mu.Unlock()
	x.tr.prs[10].HeadSHA = "bbbb2222"
	x.report(t, "tm-dev-1", EvPushed, 10, "fixed")
	x.reconcile()
	if it.Reviewer == "" || it.Reviewer == "tm-rev-1" {
		t.Fatalf("setup: no replacement reviewer (%q) phase %s held %v %q", it.Reviewer, it.Phase, it.Held, it.HeldWhy)
	}
	x.tr.prs[10].HeadSHA = "cccc3333"
	x.report(t, "tm-dev-1", EvPushed, 10, "more")
	p := x.h.lastPrompt(it.Reviewer)
	// (the re-review scope rule may name aaaa1111: that limit holds for any reviewer)
	if strings.Contains(p, "Re-review incrementally") || strings.Contains(p, "you reviewed aaaa1111") {
		t.Fatalf("replacement told to review incrementally from its predecessor's commit:\n%s", p)
	}
	mustContain(t, p, "full review")
}

// 30: a pane whose identity cannot be told is left alone, and so is the
// checkout its agent may still be working in: not removed now, nor by the
// orphan sweep, while the record is checked again quietly. Once the pane is
// gone, cleanup goes on.
func TestF30UnknownPaneKeepsWorktree(t *testing.T) {
	x := newHarness(t, nil)
	wt := "/repo/.supervisor/worktrees/tm-dev-1"
	setPaneTerminal(x, "w1:p9", "term-new")
	x.wt.mu.Lock()
	x.wt.list = map[string]string{wt: "sup/issue-1"} // it exists
	x.wt.mu.Unlock()
	x.e.mu.Lock()
	x.e.St.Leftovers = append(x.e.St.Leftovers, state.Leftover{Agent: "tm-dev-1", Pane: "w1:p9", Worktree: wt, Branch: "sup/issue-1", Since: x.c.now()})
	x.e.mu.Unlock()
	for i := 0; i < 3; i++ {
		x.c.add(orphanGrace + 2*orphanSweepEvery)
		x.reconcile()
	}
	x.e.Wait()
	x.wt.mu.Lock()
	touched := append(append([]string{}, x.wt.careful...), x.wt.removed...)
	x.wt.mu.Unlock()
	if len(touched) != 0 {
		t.Fatalf("worktree of a pane that may still run was removed: %v", touched)
	}
	n := 0
	for _, m := range x.e.St.Messages {
		if strings.Contains(m.Text, "is kept too") {
			n++
		}
	}
	if n != 1 || len(x.e.St.Leftovers) != 1 || !x.e.St.Leftovers[0].Unsure {
		t.Fatalf("told %d times; leftovers %+v", n, x.e.St.Leftovers)
	}
	// the pane is gone now: the checkout goes the normal way
	x.h.mu.Lock()
	delete(x.h.panes, "w1:p9")
	x.h.mu.Unlock()
	x.reconcile()
	x.reconcile()
	x.e.Wait()
	x.wt.mu.Lock()
	defer x.wt.mu.Unlock()
	if !strings.Contains(strings.Join(append(x.wt.careful, x.wt.removed...), "\n"), wt) {
		t.Fatalf("not cleaned up once the pane was gone: %v %v", x.wt.careful, x.wt.removed)
	}
}

// Round 8 #1: with an item's owner unconfirmed after `sup online`, reconcile
// does not act on a merge it sees either (no issue closed, no cleanup);
// after the check it does.
func TestR8ReconcileWaitsForOwner(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	it := toReview(t, x)
	x.e.GoOffline()
	x.c.add(time.Hour)
	ct.mu.Lock()
	ct.readErr = errors.New("comments: timeout")
	ct.mu.Unlock()
	if _, err := x.e.GoOnline(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	x.e.mu.Lock()
	x.e.St.Agents["tm-rev-1"].Expecting = false
	x.e.mu.Unlock()
	x.tr.mu.Lock()
	x.tr.prs[10].State = "merged"
	x.tr.issues["1"].State = "closed" // closed by the merge, as trackers do
	x.tr.mu.Unlock()
	x.reconcile()
	x.reconcile()
	if it.Phase != state.PhaseReviewing || !it.Active() {
		t.Fatalf("item moved while its owner is unconfirmed: %s", it.Phase)
	}
	ct.mu.Lock()
	ct.readErr = nil
	ct.mu.Unlock()
	x.c.add(x.e.Cfg.Timing.OwnerCheck.Duration + time.Minute)
	x.reconcile()
	x.reconcile()
	if it.Phase == state.PhaseReviewing {
		t.Fatal("merge not handled after the owner was confirmed")
	}
}

// Round 8 #2: a checkout kept because an unidentified pane may still run its
// agent is not handed to a new worker on the same branch.
func TestR8KeptPaneWorktreeNotReused(t *testing.T) {
	x := newHarness(t, nil)
	wt := "/repo/.supervisor/worktrees/tm-dev-1"
	setPaneTerminal(x, "w1:p9", "term-new")
	x.wt.mu.Lock()
	x.wt.list = map[string]string{wt: "sup/issue-1"}
	x.wt.reuse = map[string]string{"sup/issue-1": wt} // the branch is checked out there
	x.wt.mu.Unlock()
	x.e.mu.Lock()
	x.e.St.Leftovers = append(x.e.St.Leftovers, state.Leftover{Agent: "tm-dev-1", Pane: "w1:p9", Worktree: wt, Branch: "sup/issue-1", Since: x.c.now()})
	x.e.mu.Unlock()
	x.reconcile() // the pane cannot be identified: kept, checkout kept
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.reconcile()
	for _, a := range x.e.St.Agents {
		if a.Worktree == wt {
			t.Fatalf("%s got the checkout an earlier agent may still use", a.Name)
		}
	}
	if !hasMsg(x, state.MsgFailed, "may still be working") {
		t.Fatal("coordinator not told why it waits")
	}
	// the human removed it: work starts
	x.wt.mu.Lock()
	x.wt.reuse = nil
	x.wt.list = map[string]string{}
	x.wt.mu.Unlock()
	x.c.add(orphanSweepEvery + time.Minute)
	x.reconcile()
	x.reconcile()
	if w := x.e.St.Items["issue-1"].Worker; w == "" {
		t.Fatal("no coder once the checkout was gone")
	}
}

func setAgentSession(x *harness, name, sess string) {
	x.h.mu.Lock()
	defer x.h.mu.Unlock()
	x.h.agents[name].AgentSession = &struct {
		Value string `json:"value"`
	}{sess}
}

// Round 8 #3: the same reviewer name in a new CLI session (restarted in its
// pane) has not seen the PR: the next round is a full review.
func TestR8SameNameNewSessionReviewsInFull(t *testing.T) {
	x := newHarness(t, nil)
	reviewWithHead(t, x, "aaaa1111")
	setAgentSession(x, "tm-rev-1", "sess-1")
	x.poll()
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad")
	// same session: incremental
	x.tr.prs[10].HeadSHA = "bbbb2222"
	x.report(t, "tm-dev-1", EvPushed, 10, "fixed")
	mustContain(t, x.h.lastPrompt("tm-rev-1"), "git diff aaaa1111 bbbb2222")
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:2 bad")
	// restarted under the same name
	setAgentSession(x, "tm-rev-1", "sess-2")
	x.poll()
	x.tr.prs[10].HeadSHA = "cccc3333"
	x.report(t, "tm-dev-1", EvPushed, 10, "fixed again")
	p := x.h.lastPrompt("tm-rev-1")
	if strings.Contains(p, "incrementally") {
		t.Fatalf("new session told to review incrementally:\n%s", p)
	}
	mustContain(t, p, "full review")
}

// Round 8 #4: the sweep judges a scratch dir by its newest file, not the
// directory's own time (rewriting a file does not change it), and never
// takes one whose agent an unidentified pane may still run.
func TestR8ScratchSweepSeesRewrites(t *testing.T) {
	x := newHarness(t, nil)
	dir := x.e.Cfg.ScratchDir("tm-dev-7")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(dir, "report.md")
	os.WriteFile(f, []byte("v1"), 0o600)
	old := time.Now().Add(-orphanGrace - time.Hour)
	os.Chtimes(f, old, old)
	os.Chtimes(dir, old, old)
	os.WriteFile(f, []byte("v2, just now"), 0o600) // rewritten: only the file's time moves
	os.Chtimes(dir, old, old)
	x.e.mu.Lock()
	x.e.sweepScratch()
	x.e.mu.Unlock()
	if _, err := os.Stat(f); err != nil {
		t.Fatalf("scratch with a fresh rewrite swept: %v", err)
	}
	// an agent an unidentified pane may still run: kept however old
	os.Chtimes(f, old, old)
	x.e.mu.Lock()
	x.e.St.Orphans = map[string]state.Orphan{"/repo/.supervisor/worktrees/tm-dev-7": {Left: "pane", Pane: "w1:p9", Agent: "tm-dev-7"}}
	x.e.sweepScratch()
	x.e.mu.Unlock()
	if _, err := os.Stat(f); err != nil {
		t.Fatalf("scratch of an agent that may still run swept: %v", err)
	}
	x.e.mu.Lock()
	x.e.St.Orphans = nil
	x.e.sweepScratch()
	x.e.mu.Unlock()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("old, unused scratch kept: %v", err)
	}
}

// onlineUnconfirmed: offline, back online with the claims unreadable, so
// every item with agents is held.
func onlineUnconfirmed(t *testing.T, x *harness, ct *claimTracker) {
	t.Helper()
	x.e.GoOffline()
	x.c.add(time.Hour)
	ct.mu.Lock()
	ct.readErr = errors.New("comments: timeout")
	ct.mu.Unlock()
	if _, err := x.e.GoOnline(context.Background(), false); err != nil {
		t.Fatal(err)
	}
}

func confirmOwner(x *harness, ct *claimTracker) {
	ct.mu.Lock()
	ct.readErr = nil
	ct.mu.Unlock()
	x.c.add(x.e.Cfg.Timing.OwnerCheck.Duration + time.Minute)
	x.reconcile()
}

// Round 9 #3: while the owner is unconfirmed, a pending issue close is not
// retried, and no replacement reviewer starts; both happen after the check
// (also when no agent of the item is left to make it "worked on").
func TestR9OwnerWaitHoldsClosesAndReplacements(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	it := toReview(t, x)
	onlineUnconfirmed(t, x, ct)
	x.e.mu.Lock()
	it.PendingClose = "Resolved by PR #10."
	x.e.mu.Unlock()
	if _, err := x.e.Release(context.Background(), "tm-rev-1"); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	x.e.mu.Lock()
	it.Held, it.HeldWhy = false, ""
	x.e.mu.Unlock()
	x.reconcile()
	x.reconcile()
	if x.tr.issues["1"].State != "open" {
		t.Fatal("issue closed while its owner is unconfirmed")
	}
	if it.Reviewer != "" {
		t.Fatalf("replacement reviewer %s started while the owner is unconfirmed", it.Reviewer)
	}
	confirmOwner(x, ct)
	x.reconcile()
	if x.e.St.OwnerWait["issue-1"] {
		t.Fatal("hold not lifted")
	}
	if it.Reviewer == "" {
		t.Fatal("no reviewer after the owner was confirmed")
	}
}

// Round 9 #4a: a session herdr reports on the first look that differs from
// the one the reviewer was started with is a new context: full review.
func TestR9FirstSightingOfReplacedSession(t *testing.T) {
	x := newHarness(t, nil)
	it := reviewWithHead(t, x, "aaaa1111")
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad")
	started := x.e.St.Agents["tm-rev-1"].Session
	if started == "" {
		t.Fatal("setup: no start session")
	}
	setAgentSession(x, "tm-rev-1", "someone-else")
	x.poll()
	if x.e.St.Agents["tm-rev-1"].Epoch != 1 {
		t.Fatal("a replaced session seen first was not noticed")
	}
	x.tr.prs[10].HeadSHA = "bbbb2222"
	x.report(t, "tm-dev-1", EvPushed, 10, "fixed")
	if p := x.h.lastPrompt(it.Reviewer); strings.Contains(p, "incrementally") {
		t.Fatalf("incremental for a new session:\n%s", p)
	}
}

// Round 9 #4b: an incremental prompt queued for the reviewer goes out as a
// full review if its CLI session changed before delivery.
func TestR9QueuedIncrementalRebuiltForNewSession(t *testing.T) {
	x := newHarness(t, nil)
	reviewWithHead(t, x, "aaaa1111")
	setAgentSession(x, "tm-rev-1", x.e.St.Agents["tm-rev-1"].Session)
	x.poll()
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad")
	x.h.setStatus("tm-rev-1", "blocked")
	x.poll()
	x.tr.prs[10].HeadSHA = "bbbb2222"
	x.report(t, "tm-dev-1", EvPushed, 10, "fixed") // queued: incremental A..B
	if q := strings.Join(x.e.St.Agents["tm-rev-1"].Outbox, "\n"); !strings.Contains(q, "incrementally") {
		t.Fatalf("setup: queued prompt not incremental: %q", q)
	}
	setAgentSession(x, "tm-rev-1", "restarted")
	x.h.setStatus("tm-rev-1", "idle")
	x.poll()
	all := strings.Join(x.h.allPrompts("tm-rev-1"), "\n---\n")
	if strings.Contains(all, "Re-review incrementally") {
		t.Fatalf("queued incremental prompt delivered to a new session:\n%s", all)
	}
	mustContain(t, x.h.lastPrompt("tm-rev-1"), "full review")
}

// Round 9 #5: a kept-checkout mark saved by an older version (reason text
// only) still keeps the checkout from a new worker, and its agent's scratch.
func TestR9OldFormatPaneMarkHonored(t *testing.T) {
	x := newHarness(t, nil)
	wt := "/repo/.supervisor/worktrees/tm-dev-1"
	x.wt.mu.Lock()
	x.wt.list = map[string]string{wt: "sup/issue-1"}
	x.wt.reuse = map[string]string{"sup/issue-1": wt}
	x.wt.mu.Unlock()
	b, _ := json.Marshal(map[string]any{"seen": x.c.now(), "left": "its pane w1:p9 may still run tm-dev-1"})
	var o state.Orphan
	if err := json.Unmarshal(b, &o); err != nil {
		t.Fatal(err)
	}
	x.e.mu.Lock()
	x.e.St.Orphans = map[string]state.Orphan{wt: o}
	x.e.mu.Unlock()
	dir := x.e.Cfg.ScratchDir("tm-dev-1")
	os.MkdirAll(dir, 0o700)
	old := time.Now().Add(-orphanGrace - time.Hour)
	os.Chtimes(dir, old, old)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.reconcile()
	for _, a := range x.e.St.Agents {
		if a.Worktree == wt {
			t.Fatalf("%s got a checkout an older mark keeps", a.Name)
		}
	}
	x.e.mu.Lock()
	x.e.sweepScratch()
	x.e.mu.Unlock()
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("scratch of an agent an older mark keeps was swept: %v", err)
	}
}

// Round 9 #6: an unidentified pane with no checkout keeps its agent's
// scratch dir however old it gets.
func TestR9UnsurePaneWithoutWorktreeKeepsScratch(t *testing.T) {
	x := newHarness(t, nil)
	setPaneTerminal(x, "w1:p9", "term-new")
	dir := x.e.Cfg.ScratchDir("tm-res-1")
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "report.md"), []byte("not sent"), 0o600)
	x.e.mu.Lock()
	x.e.St.Leftovers = append(x.e.St.Leftovers, state.Leftover{Agent: "tm-res-1", Pane: "w1:p9", Since: x.c.now()})
	x.e.mu.Unlock()
	x.reconcile()
	old := time.Now().Add(-orphanGrace - time.Hour)
	os.Chtimes(filepath.Join(dir, "report.md"), old, old)
	os.Chtimes(dir, old, old)
	x.c.add(orphanGrace + 2*orphanSweepEvery)
	x.reconcile()
	x.e.mu.Lock()
	x.e.sweepScratch()
	x.e.mu.Unlock()
	if _, err := os.Stat(filepath.Join(dir, "report.md")); err != nil {
		t.Fatalf("scratch of an agent an unidentified pane may run was swept: %v", err)
	}
}

// Round 9 #3: an item held for its owner with none of its agents left is
// still checked, so the hold does not last forever.
func TestR9OwnerCheckedWithNoAgentsLeft(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	it := toReview(t, x)
	onlineUnconfirmed(t, x, ct)
	for _, n := range []string{"tm-rev-1", "tm-dev-1"} {
		if _, err := x.e.Release(context.Background(), n); err != nil {
			t.Fatal(err)
		}
	}
	x.e.Wait()
	x.e.mu.Lock()
	it.Held, it.HeldWhy = false, ""
	x.e.mu.Unlock()
	if !x.e.St.OwnerWait["issue-1"] {
		t.Fatal("setup: not held")
	}
	confirmOwner(x, ct)
	x.reconcile()
	if x.e.St.OwnerWait["issue-1"] {
		t.Fatal("hold never lifted for an item with no agents left")
	}
}

// Round 10 #1a: with the owner unconfirmed, an open PR on the item's branch
// is not linked (nor taken as external) until the check.
func TestR10NoAdoptionWhileOwnerUnconfirmed(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	onlineUnconfirmed(t, x, ct)
	x.tr.mu.Lock()
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", Author: "shaun"}
	x.tr.mu.Unlock()
	x.c.add(2 * time.Minute)
	x.reconcile()
	x.reconcile()
	if it.PR != 0 || x.e.St.Items["pr-10"] != nil {
		t.Fatalf("PR linked while the owner is unconfirmed: pr %d", it.PR)
	}
	confirmOwner(x, ct)
	x.reconcile()
	if it.PR != 10 {
		t.Fatalf("PR not linked after the check: %d", it.PR)
	}
}

// Round 10 #1b: the claim is not renewed (heartbeat) while its owner is
// unconfirmed; it is once confirmed.
func TestR10NoHeartbeatWhileOwnerUnconfirmed(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	onlineUnconfirmed(t, x, ct)
	ct.mu.Lock()
	before := ct.edits
	ct.mu.Unlock()
	x.c.add(30 * time.Minute)
	x.e.Heartbeats(context.Background())
	x.reconcile()
	ct.mu.Lock()
	after := ct.edits
	ct.mu.Unlock()
	if after != before {
		t.Fatalf("claim renewed %d time(s) while its owner is unconfirmed", after-before)
	}
	confirmOwner(x, ct)
	x.c.add(30 * time.Minute)
	x.e.Heartbeats(context.Background())
	ct.mu.Lock()
	defer ct.mu.Unlock()
	if ct.edits == after {
		t.Fatal("no heartbeat after the owner was confirmed")
	}
}

// Round 10 #1c: a worker already starting when its item is put on hold gets
// no task; one starts after the check.
func TestR10StartingWorkerGetsNoTaskWhileHeld(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.h.onStart = func(name string) {
		x.e.mu.Lock()
		if x.e.St.OwnerWait == nil {
			x.e.St.OwnerWait = map[string]bool{}
		}
		x.e.St.OwnerWait["issue-1"] = true // put on hold while it starts
		x.e.mu.Unlock()
	}
	x.reconcile()
	x.h.onStart = nil
	if p := x.h.lastPrompt("tm-dev-1"); strings.Contains(p, "issue #1") {
		t.Fatalf("starting worker got its task while the item is held:\n%s", p)
	}
	ct.mu.Lock()
	ct.readErr = nil
	ct.mu.Unlock()
	confirmOwner(x, ct)
	x.reconcile()
	if w := x.e.St.Items["issue-1"].Worker; w == "" || !strings.Contains(x.h.lastPrompt(w), "issue #1") {
		t.Fatalf("no worker with its task after the check (%q)", w)
	}
}

// Round 10 #2: the reviewer's CLI session changes between two polls and the
// push comes before the next poll: the prompt that goes out at once is a
// full review.
func TestR10SessionChangeBetweenPolls(t *testing.T) {
	x := newHarness(t, nil)
	reviewWithHead(t, x, "aaaa1111")
	setAgentSession(x, "tm-rev-1", x.e.St.Agents["tm-rev-1"].Session)
	x.poll()
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad")
	setAgentSession(x, "tm-rev-1", "restarted") // no poll after this
	x.tr.prs[10].HeadSHA = "bbbb2222"
	x.report(t, "tm-dev-1", EvPushed, 10, "fixed")
	p := x.h.lastPrompt("tm-rev-1")
	if strings.Contains(p, "incrementally") {
		t.Fatalf("new session told to review incrementally:\n%s", p)
	}
	mustContain(t, p, "full review")
}

// Round 11 #1a: an item put on hold while a heartbeat batch is being sent
// is not written.
func TestR11HeartbeatBatchRechecksHold(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Limits.MaxAgents = 4 })
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.tr.issues["2"] = &tracker.Issue{Key: "2", State: "open"}
	x.reconcile()
	x.reconcile()
	i1, i2 := x.e.St.Items["issue-1"], x.e.St.Items["issue-2"]
	if i1.ClaimComment == 0 || i2.ClaimComment == 0 {
		t.Fatal("setup: both claimed")
	}
	x.c.add(30 * time.Minute)
	ct.mu.Lock()
	before := map[string]string{}
	for k, cs := range ct.comments {
		for _, c := range cs {
			before[k] += c.Body
		}
	}
	ct.mu.Unlock()
	first := true
	ct.onEdit = func() {
		if first {
			first = false
			x.e.mu.Lock()
			if x.e.St.OwnerWait == nil {
				x.e.St.OwnerWait = map[string]bool{}
			}
			x.e.St.OwnerWait["issue-1"], x.e.St.OwnerWait["issue-2"] = true, true
			x.e.mu.Unlock()
		}
	}
	x.e.Heartbeats(context.Background())
	ct.mu.Lock()
	defer ct.mu.Unlock()
	if ct.edits != 1 {
		t.Fatalf("%d heartbeat(s) written; the second item was on hold by then", ct.edits)
	}
}

// Round 11 #1b: put on hold after it got a slot, a spawn neither assigns the
// issue nor posts a claim.
func TestR11NoClaimWhenHeldAfterAdmission(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.e.Admit = func() (bool, string, error) {
		if x.e.St.OwnerWait == nil {
			x.e.St.OwnerWait = map[string]bool{}
		}
		x.e.St.OwnerWait["issue-1"] = true // (called with e.mu held)
		return true, "", nil
	}
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	ct.mu.Lock()
	defer ct.mu.Unlock()
	if len(ct.assigned) != 0 || len(ct.comments["issue/1"]) != 0 {
		t.Fatalf("tracker written for a held item: assigned %v comments %d", ct.assigned, len(ct.comments["issue/1"]))
	}
}

// Round 11 #2: herdr cannot say the reviewer's session right now: the round
// is a full review.
func TestR11SessionUnknownMeansFullReview(t *testing.T) {
	x := newHarness(t, nil)
	reviewWithHead(t, x, "aaaa1111")
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad")
	x.h.mu.Lock()
	x.h.getErr = map[string]error{"tm-rev-1": &herdr.Error{Code: "timeout"}}
	x.h.mu.Unlock()
	x.tr.prs[10].HeadSHA = "bbbb2222"
	x.report(t, "tm-dev-1", EvPushed, 10, "fixed")
	x.h.mu.Lock()
	x.h.getErr = nil
	x.h.mu.Unlock()
	x.poll() // it was queued: nothing is typed into an agent herdr cannot tell about
	p := x.h.lastPrompt("tm-rev-1")
	if strings.Contains(p, "incrementally") {
		t.Fatalf("incremental with the session unknown:\n%s", p)
	}
	mustContain(t, p, "full review")
}

// Round 11 #3: a protected checkout path (an unidentified pane may still
// run there) is not prepared (cleared, recreated) for a new qa agent.
func TestR11ProtectedPathNotPrepared(t *testing.T) {
	x := newHarness(t, nil)
	path := x.wt.Path("tm-qa-1")
	setPaneTerminal(x, "w1:p9", "term-new")
	x.e.mu.Lock()
	x.e.St.Leftovers = append(x.e.St.Leftovers, state.Leftover{Agent: "tm-old-1", Pane: "w1:p9", Worktree: path, Unsure: true, Since: x.c.now()})
	x.e.mu.Unlock()
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "closed", Milestone: "v1"}
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "qa", QA: "milestone:v1"}); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	x.wt.mu.Lock()
	defer x.wt.mu.Unlock()
	if contains(x.wt.detached, "tm-qa-1") {
		t.Fatal("the protected checkout was prepared for a new agent")
	}
}
