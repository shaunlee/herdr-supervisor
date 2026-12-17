package engine

// Tests for the FINDINGS.md items (F01…F36). Each test names its item.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/registry"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

var errFake = errors.New("fake: rate limited")

func hasMsg(x *harness, kind, sub string) bool {
	for _, m := range x.e.St.Messages {
		if (kind == "" || m.Kind == kind) && strings.Contains(m.Text, sub) {
			return true
		}
	}
	return false
}

// F01: one PR can be registered for one item only, and only from that item's branch.
func TestF01PRBoundOnce(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.tr.issues["2"] = &tracker.Issue{Key: "2", State: "open"}
	x.reconcile()
	dev1, dev2 := x.e.St.Items["issue-1"].Worker, x.e.St.Items["issue-2"].Worker
	if dev1 == "" || dev2 == "" {
		t.Fatal("setup: two coders")
	}
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, dev1, EvPR, 10, "")
	if _, err := x.e.Report(context.Background(), dev2, EvPR, 10, ""); err == nil || !strings.Contains(err.Error(), "already registered for issue-1") {
		t.Fatalf("second item took the same PR: %v", err)
	}
	x.tr.prs[11] = &tracker.PR{Number: 11, State: "open", HeadRef: "sup/issue-1"}
	if _, err := x.e.Report(context.Background(), dev2, EvPR, 11, ""); err == nil || !strings.Contains(err.Error(), "sup/issue-2") {
		t.Fatalf("PR from another item's branch accepted: %v", err)
	}
	if it := x.e.St.Items["issue-2"]; it.PR != 0 || it.Phase != state.PhaseWorking {
		t.Fatalf("rejected registration changed the item: %+v", it)
	}
}

// F02: a PR-flow worker cannot end an issue with `done`; tasks and researchers can.
func TestF02DoneOnlyWithoutPRFlow(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if _, err := x.e.Report(context.Background(), it.Worker, EvDone, 0, "all done"); err == nil {
		t.Fatal("coder closed an issue with `done`, skipping PR, review and cleanup")
	}
	if x.tr.issues["1"].State != "open" || it.Phase != state.PhaseWorking || it.Worker == "" {
		t.Fatalf("rejected done changed things: issue=%s item=%+v", x.tr.issues["1"].State, it)
	}
	// a free-form coder task may end with done (nothing on the tracker to close)
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "coder", Task: "check the build"}); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	task := x.e.St.Items["task-1"]
	mustContain(t, x.h.lastPrompt(task.Worker), "calls for no change")
	x.report(t, task.Worker, EvDone, 0, "build ok")
	// a researcher issue still ends with done
	x.tr.issues["3"] = &tracker.Issue{Key: "3", State: "open", Labels: []string{"research"}}
	x.reconcile()
	r := x.e.St.Items["issue-3"]
	x.report(t, r.Worker, EvDone, 0, "answer")
	if x.tr.issues["3"].State != "closed" {
		t.Fatal("researcher done did not close its issue")
	}
}

// reviewWithHead takes issue-1 to review with the PR at head sha.
func reviewWithHead(t *testing.T, x *harness, sha string) *state.Item {
	t.Helper()
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", HeadSHA: sha}
	x.report(t, "tm-dev-1", EvPR, 10, "")
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.Reviewer != "tm-rev-1" {
		t.Fatalf("setup: %+v", it)
	}
	return it
}

// F04: the reviewer is pinned to the head it checked out; a merge at another
// head is flagged as unreviewed.
func TestF04MergePinnedToReviewedHead(t *testing.T) {
	x := newHarness(t, nil)
	reviewWithHead(t, x, "aaaa1111")
	mustContain(t, x.h.lastPrompt("tm-rev-1"), "commit aaaa1111")
	x.tr.prs[10].State, x.tr.prs[10].HeadSHA = "merged", "bbbb2222" // a push slipped in before the merge
	x.report(t, "tm-rev-1", EvMerged, 10, "lgtm")
	if !hasMsg(x, state.MsgFailed, "unreviewed") {
		t.Fatal("merge of an unreviewed head was not flagged")
	}

	y := newHarness(t, nil)
	reviewWithHead(t, y, "aaaa1111")
	y.tr.prs[10].State = "merged"
	y.report(t, "tm-rev-1", EvMerged, 10, "lgtm")
	if hasMsg(y, state.MsgFailed, "unreviewed") {
		t.Fatal("merge at the reviewed head was flagged")
	}
}

// F17: `pushed` must name the item's PR and come with a new head.
func TestF17PushedNeedsNewHead(t *testing.T) {
	x := newHarness(t, nil)
	it := reviewWithHead(t, x, "aaaa1111")
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad")
	x.tr.prs[11] = &tracker.PR{Number: 11, State: "open"}
	if _, err := x.e.Report(context.Background(), "tm-dev-1", EvPushed, 11, "fixed"); err == nil || !strings.Contains(err.Error(), "#10") {
		t.Fatalf("pushed for another PR accepted: %v", err)
	}
	if _, err := x.e.Report(context.Background(), "tm-dev-1", EvPushed, 10, "fixed"); err == nil || !strings.Contains(err.Error(), "nothing new") {
		t.Fatalf("pushed without a new head accepted: %v", err)
	}
	if it.Phase != state.PhaseFixing {
		t.Fatalf("rejected pushed moved the item to %s", it.Phase)
	}
	x.tr.prs[10].HeadSHA = "cccc3333"
	x.report(t, "tm-dev-1", EvPushed, 10, "fixed")
	mustContain(t, x.h.lastPrompt("tm-rev-1"), "commit cccc3333")
}

// F23: a refused `spawn --pr` leaves a held item held.
func TestF23RefusedSpawnKeepsHold(t *testing.T) {
	x := newHarness(t, nil)
	it := toReview(t, x)
	x.e.Hold(context.Background(), "issue-1", true, "human looking")
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "reviewer", PR: 10}); err == nil {
		t.Fatal("second reviewer accepted")
	}
	if !it.Held || it.HeldWhy != "human looking" {
		t.Fatalf("refused spawn changed the hold: %v %q", it.Held, it.HeldWhy)
	}
}

// F19: every finding needs a level; one labeled finding does not cover an unlabeled one.
func TestF19EveryFindingNeedsLevel(t *testing.T) {
	for _, in := range []string{
		"P2x1\n1. [P2] a.go:1 missing check\n2. b.go:9 race on the cache",
		"- [P2] a.go:1 missing check\n- b.go:9 race on the cache",
	} {
		if got, err := Tally(in); err == nil || !strings.Contains(err.Error(), "race on the cache") {
			t.Errorf("%q: tally %q, err %v", in, got, err)
		}
	}
	// detail lines and sub-bullets under a finding are not findings
	got, err := Tally("P1x1 P2x1\n1. [P1] a.go:1 bad\n   why: it panics\n   - repro: run x\n2. [P2] b.go:2 meh\n\nReviewed by rev-1.")
	if err != nil || got != "P1x1 P2x1" {
		t.Fatalf("details counted as findings: %q %v", got, err)
	}
	// the inline check sees the same findings: an unlabeled one is not skipped
	if b := findingBlocks("1. [P1] a.go:1 x (comment:4)\n2. b.go:2 y"); len(b) != 2 {
		t.Fatalf("blocks %q", b)
	}
}

// F20: follow-up entries are read one by one, by their leading issue.
func TestF20FollowUpsPerEntry(t *testing.T) {
	x := newHarness(t, nil)
	toReview(t, x)
	x.tr.issues["45"] = &tracker.Issue{Key: "45", State: "open"}
	report := func(text string) error {
		_, err := x.e.Report(context.Background(), "tm-rev-1", EvFindings, 10, text)
		return err
	}
	base := "P1x1\n1. [P1] a.go:1 bad\n\nOut of scope:\n"
	// one entry without an issue is not hidden by a valid one
	if err := report(base + "- #45 old leak\n- the cache is never pruned"); err == nil || !strings.Contains(err.Error(), "never pruned") {
		t.Fatalf("entry without issue accepted: %v", err)
	}
	// a title that mentions this item's issue is fine: only the leading ref counts
	if err := report(base + "- #45 leak first seen while reviewing #1"); err != nil {
		t.Fatalf("title mentioning #1 rejected: %v", err)
	}
}

// jiraTracker is fakeTracker named like the Jira adapter (issues on Jira, PRs on a code host).
type jiraTracker struct{ *fakeTracker }

func (j jiraTracker) Name() string { return "jira+github" }

// F21: Jira follow-ups are Jira keys, and the hints say so.
func TestF21JiraFollowUpKeys(t *testing.T) {
	x := newHarness(t, nil)
	x.e.Tracker = jiraTracker{x.tr}
	x.tr.issues["PROJ-1"] = &tracker.Issue{Key: "PROJ-1", State: "open"}
	x.reconcile()
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-PROJ-1"}
	x.report(t, x.e.St.Items["issue-PROJ-1"].Worker, EvPR, 10, "")
	x.reconcile()
	rv := x.e.St.Items["issue-PROJ-1"].Reviewer
	x.tr.issues["PROJ-2"] = &tracker.Issue{Key: "PROJ-2", State: "open"}
	_, err := x.e.Report(context.Background(), rv, EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad\nOut of scope:\n- #7 wrong format")
	if err == nil || !strings.Contains(err.Error(), "PROJ-123") {
		t.Fatalf("hint for Jira: %v", err)
	}
	x.report(t, rv, EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad\nOut of scope:\n- PROJ-2 old leak")
	if !hasMsg(x, "", "follow-up issue(s): PROJ-2") {
		t.Fatal("Jira follow-up not passed on")
	}
	v := x.e.vars("tm-rev-1", "reviewer", nil)
	if !strings.Contains(v.IssueRef, "PROJ") || strings.Contains(v.InlinePost, "your tracker's CLI") || strings.Contains(v.NewIssue, "your tracker's CLI or API") {
		t.Fatalf("composite tracker vars fall back to generic help: %+v", v)
	}
}

// F09: an issue closed while its worker starts: no assignment, no live agent.
func TestF09ClosedDuringSpawn(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.h.onStart = func(name string) {
		x.h.onStart = nil
		x.tr.mu.Lock()
		x.tr.issues["1"].State = "closed"
		x.tr.mu.Unlock()
		x.e.Reconcile(context.Background()) // retires the item mid-spawn
	}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.Active() {
		t.Fatalf("item still active: %+v", it)
	}
	if a := x.e.St.Agents["tm-dev-1"]; a != nil {
		t.Fatalf("worker of a closed issue became %+v", a)
	}
	if n := x.h.promptCount("tm-dev-1"); n != 0 {
		t.Fatalf("worker of a closed issue got %d prompt(s): %q", n, x.h.lastPrompt("tm-dev-1"))
	}
}

// F10: a queued issue whose PR already exists goes to review, not to a new coder.
func TestF10ExistingPRSkipsCoder(t *testing.T) {
	x := newHarness(t, nil)
	withClaims(x) // login "shaun": the PR's author can be verified
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", Author: "shaun"}
	x.reconcile()
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.PR != 10 || it.Worker != "" || it.Reviewer == "" {
		t.Fatalf("existing PR not reviewed directly: %+v", it)
	}
}

// F13: an explicit request is not dispatched while its issue cannot be looked up.
func TestF13UnconfirmedRequestWaits(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.getErr = errFake
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "coder", Issue: "99"}); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	it := x.e.St.Items["issue-99"]
	if it == nil || it.Worker != "" || it.Phase != state.PhaseQueued {
		t.Fatalf("unconfirmed request dispatched: %+v", it)
	}
	x.tr.getErr = nil
	x.tr.issues["99"] = &tracker.Issue{Key: "99", State: "open"}
	x.tr.hidden = map[string]bool{"99": true} // beyond the list limit
	x.reconcile()
	if it.Worker == "" {
		t.Fatalf("confirmed request not dispatched: %+v", it)
	}
}

// F14: an issue assigned to someone else after it was queued is not dispatched.
func TestF14AssignedAfterQueued(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.AutoDispatch = false })
	withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	if it := x.e.St.Items["issue-1"]; it == nil || it.Phase != state.PhaseQueued {
		t.Fatalf("setup: %+v", it)
	}
	x.tr.issues["1"].Assignees = []string{"bob"}
	x.e.Cfg.Policy.AutoDispatch = true
	x.reconcile()
	if it := x.e.St.Items["issue-1"]; it != nil && it.Worker != "" {
		t.Fatalf("dispatched although assigned to bob: %+v", it)
	}
	if !hasMsg(x, "", "assigned to bob after it was queued") {
		t.Fatal("coordinator not told")
	}
	// an explicit takeover still works
	x.report2(t, func() (string, error) { return x.e.Takeover(context.Background(), "issue-1", "bob is away") })
	x.reconcile()
	if it := x.e.St.Items["issue-1"]; it == nil || it.Worker == "" {
		t.Fatalf("takeover not dispatched: %+v", it)
	}
}

func (x *harness) report2(t *testing.T, f func() (string, error)) {
	t.Helper()
	if _, err := f(); err != nil {
		t.Fatal(err)
	}
}

// F15: a refused adoption still gets the normal external-PR handling.
func TestF15RefusedAdoptionIsExternalPR(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.ReviewExternalPRs = true })
	withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.tr.prs[61] = &tracker.PR{Number: 61, State: "open", HeadRef: "sup/issue-1", Author: "mallory"}
	x.reconcile()
	if x.e.St.Items["issue-1"].PR != 0 {
		t.Fatal("foreign PR adopted")
	}
	if it := x.e.St.Items["pr-61"]; it == nil {
		t.Fatal("refused PR skipped the external-PR review")
	}
}

// F08: with max_agents_total = 1 the coder waiting for review is parked so the
// reviewer can start, and the reviewer waiting for fixes is parked for the coder.
func TestF08TotalCapParksWaitingAgent(t *testing.T) {
	x := newHarness(t, nil)
	x.e.Admit = func() (bool, string, error) { // called with e.mu held
		n := 0
		for _, a := range x.e.St.Agents {
			if a.Admitted {
				n++
			}
		}
		if n >= 1 {
			return false, "machine-wide max_agents_total=1 reached (1 running or starting)", nil
		}
		return true, "", nil
	}
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, "tm-dev-1", EvPR, 10, "")
	x.h.setStatus("tm-dev-1", "idle")
	x.poll()
	x.reconcile() // reviewer refused by the cap: the idle coder is parked
	x.reconcile() // the freed slot goes to the reviewer
	if x.e.St.Agents["tm-dev-1"] != nil || it.Reviewer == "" {
		t.Fatalf("deadlock: coder %v reviewer %q", x.e.St.Agents["tm-dev-1"] != nil, it.Reviewer)
	}
	for _, p := range x.wt.removed {
		if strings.HasSuffix(p, "tm-dev-1") {
			t.Fatal("parked coder's branch worktree removed")
		}
	}
	rv := it.Reviewer
	x.report(t, rv, EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad")
	x.h.setStatus(rv, "idle")
	x.poll()
	x.reconcile()
	x.reconcile()
	if it.Worker == "" || x.e.St.Agents[rv] != nil {
		t.Fatalf("fix round deadlocked: worker %q reviewer alive %v", it.Worker, x.e.St.Agents[rv] != nil)
	}
	mustContain(t, x.h.lastPrompt(it.Worker), "findings to fix")
}

// F16: a handoff that cannot be delivered is kept and retried, and the reply says so.
func TestF16HandoffRetried(t *testing.T) {
	x := newHarness(t, nil)
	toReview(t, x)
	x.h.setStatus("tm-dev-1", "blocked") // a dialog: herdr refuses prompts
	out := x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad")
	if !strings.Contains(out, "failed") || !strings.Contains(out, "retries") {
		t.Fatalf("reply hides the failed handoff: %q", out)
	}
	before := x.h.promptCount("tm-dev-1")
	x.h.setStatus("tm-dev-1", "idle")
	x.poll()
	if x.h.promptCount("tm-dev-1") != before+1 || !strings.Contains(x.h.lastPrompt("tm-dev-1"), "found issues to fix") {
		t.Fatalf("queued findings not delivered: %q", x.h.lastPrompt("tm-dev-1"))
	}
	if a := x.e.St.Agents["tm-dev-1"]; len(a.Outbox) != 0 || !a.Expecting {
		t.Fatalf("outbox %v expecting %v", a.Outbox, a.Expecting)
	}
}

// F22: label and manual test scope are kept apart; lookups apply labels; a
// blocked worker gets the change later.
func TestF22TestScopeSources(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open", Labels: []string{"full-test"}}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if _, err := x.e.Tests(context.Background(), "issue-1", "full", "release check"); err != nil {
		t.Fatal(err)
	}
	x.reconcile() // the label is still there: the manual choice must survive it
	x.tr.issues["1"].Labels = nil
	x.reconcile()
	if !strings.Contains(it.FullTests, "release check") {
		t.Fatalf("manual full scope lost after label changes: %q", it.FullTests)
	}
	// an explicit request beyond the list limit gets its labels too
	x.tr.issues["99"] = &tracker.Issue{Key: "99", State: "open", Labels: []string{"release"}}
	x.tr.hidden = map[string]bool{"99": true}
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "coder", Issue: "99"}); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	if r := x.e.St.Items["issue-99"]; r.FullTests == "" {
		t.Fatalf("label of a looked-up issue not applied: %+v", r)
	}
	// a blocked worker gets the scope change once it can take it
	x.h.setStatus(it.Worker, "blocked")
	x.tr.issues["1"].Labels = []string{"full-test"}
	if _, err := x.e.Tests(context.Background(), "issue-1", "auto", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := x.e.Tests(context.Background(), "issue-1", "incremental", ""); err != nil {
		t.Fatal(err)
	}
	x.h.setStatus(it.Worker, "idle")
	x.poll()
	mustContain(t, x.h.lastPrompt(it.Worker), "incremental")
}

// F24: a failed issue close is retried, and the finished item is not re-queued.
func TestF24FailedCloseRetried(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["3"] = &tracker.Issue{Key: "3", State: "open", Labels: []string{"research"}}
	x.reconcile()
	it := x.e.St.Items["issue-3"]
	x.tr.closeErr = errFake
	out := x.report(t, it.Worker, EvDone, 0, "answer")
	_ = out
	if it.Active() || x.tr.issues["3"].State != "open" {
		t.Fatalf("setup: %+v", it)
	}
	x.c.add(time.Hour) // past the "reopened" window
	x.reconcile()
	if it.Phase != state.PhaseDone {
		t.Fatalf("finished item re-queued while its close is pending: %s", it.Phase)
	}
	x.tr.closeErr = nil
	x.reconcile()
	if x.tr.issues["3"].State != "closed" || it.PendingClose != "" {
		t.Fatalf("close not retried: issue %s pending %q", x.tr.issues["3"].State, it.PendingClose)
	}
}

// F29: failed pane/worktree cleanup is remembered and retried.
func TestF29CleanupRetried(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["3"] = &tracker.Issue{Key: "3", State: "open", Labels: []string{"research"}}
	x.reconcile()
	it := x.e.St.Items["issue-3"]
	a := *x.e.St.Agents[it.Worker]
	x.h.closeErr, x.wt.removeErr = errFake, errFake
	x.report(t, a.Name, EvDone, 0, "answer")
	x.e.Wait()
	// one record: the pane, carrying its worktree (removed after the pane, G02)
	if ls := x.e.St.Leftovers; len(ls) != 1 || ls[0].Pane == "" || ls[0].Worktree == "" {
		t.Fatalf("failed cleanup forgotten: %+v", x.e.St.Leftovers)
	}
	x.h.closeErr, x.wt.removeErr = nil, nil
	x.reconcile()
	x.e.Wait()
	if len(x.e.St.Leftovers) != 0 {
		t.Fatalf("leftovers not retried: %+v", x.e.St.Leftovers)
	}
	found := false
	for _, p := range x.h.closed {
		found = found || p == a.PaneID
	}
	if !found {
		t.Fatal("pane not closed on retry")
	}
}

// F05: a fix worker for an existing PR gets that PR's branch at its head, or
// the item is held: never a guessed branch, never a fork's branch name here.
func TestF05FixCheckoutVerified(t *testing.T) {
	spawnFix := func(t *testing.T, pr *tracker.PR, mut func(x *harness)) (*harness, *state.Item) {
		x := newHarness(t, nil)
		x.tr.prs[pr.Number] = pr
		if mut != nil {
			mut(x)
		}
		if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "coder", PR: pr.Number, Task: "fix the findings"}); err != nil {
			t.Fatal(err)
		}
		x.reconcile()
		return x, x.e.St.Items["pr-"+strconv.Itoa(pr.Number)]
	}
	x, it := spawnFix(t, &tracker.PR{Number: 70, State: "open", HeadRef: "feature", CrossRepo: true}, nil)
	if it.Worker != "" || !it.Held || !hasMsg(x, state.MsgFailed, "fork") {
		t.Fatalf("fork PR fix not held: %+v", it)
	}
	x, it = spawnFix(t, &tracker.PR{Number: 71, State: "open", HeadRef: "feature", HeadSHA: "abc"}, func(x *harness) {
		x.wt.missing = map[string]bool{"/repo/.supervisor/worktrees/tm-dev-1": true}
	})
	if it.Worker != "" || !it.Held || !hasMsg(x, state.MsgFailed, "does not contain the PR head") {
		t.Fatalf("stale checkout not refused: %+v", it)
	}
	x, it = spawnFix(t, &tracker.PR{Number: 72, State: "open", HeadRef: "feature", HeadSHA: "abc"}, nil)
	if it.Worker == "" || x.e.St.Agents[it.Worker].Branch != "feature" {
		t.Fatalf("verified fix not started on the PR branch: %+v", it)
	}
}

// F30: a slow worktree removal does not hold the engine lock.
func TestF30RemovalOffLock(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["3"] = &tracker.Issue{Key: "3", State: "open", Labels: []string{"research"}}
	x.reconcile()
	x.wt.block = make(chan struct{})
	done := make(chan struct{})
	go func() {
		x.report(t, x.e.St.Items["issue-3"].Worker, EvDone, 0, "answer")
		x.e.Status() // takes e.mu
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		close(x.wt.block)
		t.Fatal("engine blocked while git removed a worktree")
	}
	close(x.wt.block)
	x.e.Wait()
}

// F07: a local peer is taken over automatically only when its process is gone,
// the claim is our own account's, and it shows no fresh "working" heartbeat.
func TestF07NoTakeoverOfBusyPeer(t *testing.T) {
	x := newHarness(t, nil)
	withClaims(x)
	x.e.login = "shaun"
	now := x.e.Now()
	judge := func(owner tracker.Claim, teams []registry.Team) *state.Item {
		it := &state.Item{ID: "issue-5", Kind: state.KindIssue, Key: "5", Phase: state.PhaseQueued,
			Foreign: toForeign(owner, now)}
		x.e.St.Items[it.ID] = it
		x.e.judgeForeign(it, owner, time.Time{}, teams, now)
		return it
	}
	base := tracker.Claim{Instance: "peer", Host: x.e.Host, Login: "shaun", Status: "working"}
	// registry entry exists (process alive) but is stale: a busy daemon
	busy := judge(base, []registry.Team{{Instance: "peer", Alive: false}})
	if busy.Takeover != "" {
		t.Fatal("took over a daemon whose process is alive (stale registry entry)")
	}
	// no entry, but a fresh working heartbeat
	hb := base
	hb.BeatAt = now.Add(-time.Minute)
	if it := judge(hb, nil); it.Takeover != "" {
		t.Fatal("took over a claim with a fresh working heartbeat")
	}
	// another OS user's daemon on this host (its registry is not ours)
	other := base
	other.Login = "another-user"
	if it := judge(other, nil); it.Takeover != "" {
		t.Fatal("took over another account's local claim")
	}
	// own account, process gone, no fresh heartbeat: unambiguous
	if it := judge(base, nil); it.Takeover != "peer" {
		t.Fatalf("dead local peer not taken over: %+v", it)
	}
}

// F32: a posted claim that cannot be read back is not a won claim.
func TestF32UnconfirmedClaimNotWon(t *testing.T) {
	old := claimRetryDelay
	claimRetryDelay = 0
	defer func() { claimRetryDelay = old }()
	x := newHarness(t, nil)
	ct := withClaims(x)
	ct.afterComment = func(kind, key string) {
		ct.mu.Lock()
		ct.readErr = errFake
		ct.mu.Unlock()
	}
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.Worker != "" || len(x.e.St.Agents) != 0 {
		t.Fatalf("worker started on an unconfirmed claim: %+v", it)
	}
	ct.afterComment = nil
	ct.mu.Lock()
	ct.readErr = nil
	ct.mu.Unlock()
	x.reconcile()
	if it.Worker == "" || it.ClaimComment == 0 {
		t.Fatalf("confirmed claim: worker %q comment %d", it.Worker, it.ClaimComment)
	}
}

// jiraClaims is a Jira-like tracker: issue identity (account id) differs
// from the code host login.
type jiraClaims struct {
	*claimTracker
	code string
}

func (j jiraClaims) Name() string                               { return "jira+gitea" }
func (j jiraClaims) CodeWhoami(context.Context) (string, error) { return j.code, nil }

// F11: PR authors are compared with the code host login, not the Jira account id.
func TestF11CodeHostIdentity(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	ct.login = "557058:abc-123" // a Jira account id
	x.e.Tracker = jiraClaims{ct, "shaun"}
	x.reconcile()
	if why := x.e.foreignPR(tracker.PR{Number: 9, Author: "shaun"}, true); why != "" {
		t.Fatalf("own PR judged foreign: %s", why)
	}
	if why := x.e.foreignPR(tracker.PR{Number: 9, Author: "mallory"}, true); why == "" {
		t.Fatal("someone else's PR accepted")
	}
}

// F35: the fresh-session check normalizes "--opt=value" forms.
func TestF35ResumeArgForms(t *testing.T) {
	for _, c := range []struct {
		kind string
		args []string
		want bool
	}{
		{"claude", []string{"--resume=abc"}, true},
		{"claude", []string{"--session=abc"}, true},
		{"claude", []string{"--fork-session=1"}, true},
		{"claude", []string{"-c"}, true},
		{"codex", []string{"-c", "model_reasoning_effort=high"}, false},
		{"codex", []string{"-c=approval_policy=never"}, false},
		{"pi", []string{"--model=x", "--thinking=low"}, false},
	} {
		if got := resumeArg(c.kind, c.args) != ""; got != c.want {
			t.Errorf("%s %v: resume=%v, want %v", c.kind, c.args, got, c.want)
		}
	}
}

// F31: an agent missing from a stale list sample is not declared dead
// before herdr confirms it is gone.
func TestF31StaleListNoFalseDeath(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.h.listOmit = map[string]bool{"tm-dev-1": true} // listed before it became visible
	x.poll()
	if x.e.St.Agents["tm-dev-1"] == nil || hasMsg(x, state.MsgDied, "tm-dev-1") {
		t.Fatal("live agent declared dead from a stale list")
	}
	// really gone: still detected
	x.h.mu.Lock()
	delete(x.h.agents, "tm-dev-1")
	x.h.mu.Unlock()
	x.poll()
	if x.e.St.Agents["tm-dev-1"] != nil {
		t.Fatal("dead agent not detected")
	}
}

// F28: a failed state save is surfaced, not just logged.
func TestF28SaveFailureSurfaced(t *testing.T) {
	x := newHarness(t, nil)
	dir := t.TempDir()
	st, err := state.Load("tm", filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	x.e.St = st
	x.e.St.Coord = state.CoordRecord{Name: "tm-coord"}
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	if err := x.e.SaveErr(); err != nil {
		t.Fatal(err)
	}
	os.Chmod(dir, 0o500)
	defer os.Chmod(dir, 0o700)
	x.e.Hold(context.Background(), "issue-1", true, "x")
	if x.e.SaveErr() == nil || !hasMsg(x, state.MsgFailed, "Saving the supervisor state failed") {
		t.Fatal("save failure not surfaced")
	}
	os.Chmod(dir, 0o700)
	x.poll() // the next save retries
	if err := x.e.SaveErr(); err != nil {
		t.Fatalf("save not retried: %v", err)
	}
}

// F27: switching the coordinator takes effect in the running daemon.
func TestF27SwitchCoordinator(t *testing.T) {
	x := newHarness(t, nil)
	x.h.agents["tm-coord2"] = &herdr.Agent{Name: "tm-coord2", Status: "idle", PaneID: "w1:p9"}
	if _, err := x.e.SetCoordinator(state.CoordRecord{Name: "tm-coord2", Pane: "w1:p9"}); err != nil {
		t.Fatal(err)
	}
	if s := x.e.Status(); s.Coordinator != "tm-coord2" {
		t.Fatalf("status still shows %q", s.Coordinator)
	}
	x.e.mu.Lock()
	x.e.msg(state.MsgQuestion, "supervisor", "", "decide something", true)
	x.e.mu.Unlock()
	for i := 0; i < 5; i++ {
		x.c.add(30 * time.Second)
		x.poll()
	}
	if !strings.Contains(x.h.lastPrompt("tm-coord2"), "decide something") {
		t.Fatalf("message not delivered to the new coordinator; old got %q", x.h.lastPrompt("tm-coord"))
	}
}

// F29 (follow-up): a worktree removal is on record from before it starts until
// it succeeds, so a restart mid-removal retries it; a retry while it is still
// running does not start it twice.
func TestF29RemovalOnRecordUntilDone(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["3"] = &tracker.Issue{Key: "3", State: "open", Labels: []string{"research"}}
	x.reconcile()
	a := *x.e.St.Agents[x.e.St.Items["issue-3"].Worker]
	x.wt.block = make(chan struct{})
	x.report(t, a.Name, EvDone, 0, "answer")
	x.e.mu.Lock()
	saved := append([]state.Leftover(nil), x.e.St.Leftovers...)
	x.e.mu.Unlock()
	if len(saved) != 1 || saved[0].Worktree != a.Worktree {
		close(x.wt.block)
		t.Fatalf("removal in flight is not on record: %+v", saved)
	}
	calls := func() int { x.wt.mu.Lock(); defer x.wt.mu.Unlock(); return x.wt.calls }
	for i := 0; calls() == 0 && i < 500; i++ {
		time.Sleep(2 * time.Millisecond) // until the removal runs (blocked in Remove)
	}
	x.e.Reconcile(context.Background()) // retry pass while the first removal still runs (no Wait: it is blocked)
	n := calls()
	close(x.wt.block)
	x.e.Wait()
	if n != 1 {
		t.Fatalf("removal started %d times while in flight", n)
	}
	if len(x.e.St.Leftovers) != 0 {
		t.Fatalf("finished removal still on record: %+v", x.e.St.Leftovers)
	}

	// a daemon restarted with that record (the old one died mid-removal) retries it
	y := newHarness(t, nil)
	y.e.St.Leftovers = saved
	y.reconcile()
	y.e.Wait()
	if len(y.e.St.Leftovers) != 0 || !contains(y.wt.removed, a.Worktree) {
		t.Fatalf("restart lost the pending removal: left %+v removed %v", y.e.St.Leftovers, y.wt.removed)
	}
}

// F08 (follow-up): a coder parked for the machine-wide cap still cleans up
// after the merge: it is respawned for cleanup instead of the item ending.
func TestF08ParkedCoderCleansUpAfterMerge(t *testing.T) {
	x := newHarness(t, nil)
	x.e.Admit = func() (bool, string, error) {
		n := 0
		for _, a := range x.e.St.Agents {
			if a.Admitted {
				n++
			}
		}
		if n >= 1 {
			return false, "machine-wide max_agents_total=1 reached (1 running or starting)", nil
		}
		return true, "", nil
	}
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, "tm-dev-1", EvPR, 10, "")
	x.h.setStatus("tm-dev-1", "idle")
	x.poll()
	x.reconcile() // the coder is parked
	x.reconcile() // the reviewer gets the slot
	if !it.WorkerParked || it.Reviewer == "" {
		t.Fatalf("setup: parked %v reviewer %q", it.WorkerParked, it.Reviewer)
	}
	x.tr.prs[10].State = "merged"
	x.report(t, it.Reviewer, EvMerged, 10, "merged")
	if it.Phase != state.PhaseCleanup {
		t.Fatalf("merge skipped cleanup: phase %s", it.Phase)
	}
	x.reconcile() // the reviewer's slot goes to the cleanup coder
	if it.Worker == "" {
		t.Fatal("no coder respawned to clean up")
	}
	mustContain(t, x.h.lastPrompt(it.Worker), "is merged")
	mustContain(t, x.h.lastPrompt(it.Worker), leaveScratch)
	x.report(t, it.Worker, EvCleaned, 0, "removed the test db")
	if it.Phase != state.PhaseDone || it.WorkerParked {
		t.Fatalf("cleanup did not finish the item: phase %s parked %v", it.Phase, it.WorkerParked)
	}
}

// F29 (second follow-up): the removal starts only once the state file on disk
// holds its record; while the state cannot be saved it does not start at all.
func TestF29RecordOnDiskBeforeRemoval(t *testing.T) {
	x := newHarness(t, nil)
	dir := t.TempDir()
	path := filepath.Join(dir, "state", "state.json")
	x.e.St = state.New("tm", path)
	x.e.St.Coord = state.CoordRecord{Name: "tm-coord"}
	x.tr.issues["3"] = &tracker.Issue{Key: "3", State: "open", Labels: []string{"research"}}
	x.reconcile()
	a := *x.e.St.Agents[x.e.St.Items["issue-3"].Worker]
	var onDisk []state.Leftover
	x.wt.onRemove = func(string) {
		st, err := state.Load("tm", path)
		if err != nil {
			t.Errorf("load: %v", err)
			return
		}
		onDisk = st.Leftovers
	}
	// the state cannot be saved: the removal must wait
	if err := os.Chmod(filepath.Dir(path), 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(filepath.Dir(path), 0o700)
	x.report(t, a.Name, EvDone, 0, "answer")
	x.e.Wait()
	if x.wt.calls != 0 {
		t.Fatalf("removal started although its record could not be saved")
	}
	if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	x.reconcile() // saves, then starts the queued removal
	if x.wt.calls != 1 {
		t.Fatalf("queued removal not started after a good save: %d call(s)", x.wt.calls)
	}
	if len(onDisk) != 1 || onDisk[0].Worktree != a.Worktree {
		t.Fatalf("removal started before its record was on disk: %+v", onDisk)
	}
	st, err := state.Load("tm", path)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Leftovers) != 0 {
		t.Fatalf("finished removal still on disk: %+v", st.Leftovers)
	}
}

// parkedThenFindings: max_agents_total=1 run up to a reviewer's findings, with
// the coder parked. refuse makes Admit refuse everything.
func parkedThenFindings(t *testing.T) (*harness, *state.Item, *bool) {
	x := newHarness(t, nil)
	refuse := new(bool)
	x.e.Admit = func() (bool, string, error) {
		n := 0
		for _, a := range x.e.St.Agents {
			if a.Admitted {
				n++
			}
		}
		if *refuse || n >= 1 {
			return false, "machine-wide max_agents_total=1 reached (1 running or starting)", nil
		}
		return true, "", nil
	}
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, "tm-dev-1", EvPR, 10, "")
	x.h.setStatus("tm-dev-1", "idle")
	x.poll()
	x.reconcile()
	x.reconcile()
	if !it.WorkerParked || it.Reviewer == "" {
		t.Fatalf("setup: parked %v reviewer %q", it.WorkerParked, it.Reviewer)
	}
	x.report(t, it.Reviewer, EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad")
	return x, it, refuse
}

// F08 (second follow-up): the coder's respawn is postponed for capacity and the
// PR is merged outside meanwhile: the parked mark survives, so cleanup runs.
func TestF08DeferredRespawnStillCleansUp(t *testing.T) {
	x, it, refuse := parkedThenFindings(t)
	*refuse = true
	x.reconcile() // the fix coder's spawn is postponed
	if it.Worker != "" {
		t.Fatalf("setup: worker %q started", it.Worker)
	}
	if !it.WorkerParked {
		t.Fatal("a postponed respawn dropped the parked mark")
	}
	x.tr.mu.Lock()
	x.tr.prs[10].State = "merged"
	x.tr.mu.Unlock()
	x.reconcile() // merged outside the flow, still no capacity
	if it.Phase != state.PhaseCleanup {
		t.Fatalf("merge skipped cleanup: phase %s", it.Phase)
	}
	*refuse = false
	x.reconcile()
	x.reconcile()
	if it.Worker == "" {
		t.Fatal("no coder respawned to clean up")
	}
	mustContain(t, x.h.lastPrompt(it.Worker), "is merged")
}

// F08 (third follow-up): merged while the respawned coder is still starting:
// its first prompt is already the cleanup task, never the stale fix task.
func TestF08MergedWhileRespawnStarts(t *testing.T) {
	x, it, _ := parkedThenFindings(t)
	x.h.setStatus(it.Reviewer, "idle")
	x.poll()
	x.h.onStart = func(name string) {
		if !strings.Contains(name, "-dev-") {
			return
		}
		x.h.onStart = nil
		x.tr.mu.Lock()
		x.tr.prs[10].State = "merged"
		x.tr.mu.Unlock()
		x.e.Reconcile(context.Background()) // merged outside, mid-spawn
	}
	x.reconcile() // reviewer parked
	x.reconcile() // coder respawns; the PR is merged while it starts
	if it.Phase != state.PhaseCleanup || it.Worker == "" {
		t.Fatalf("phase %s worker %q", it.Phase, it.Worker)
	}
	if it.WorkerParked {
		t.Fatal("parked mark kept after the worker started")
	}
	ps := x.h.allPrompts(it.Worker)
	if len(ps) != 1 || !strings.Contains(ps[0], "is merged") {
		t.Fatalf("prompts to the cleanup coder: %q", ps)
	}
}

// F08: merged right after the first prompt went out: a follow-up turns the
// worker to cleanup.
func TestF08MergedAfterFirstPrompt(t *testing.T) {
	x, it, _ := parkedThenFindings(t)
	x.h.setStatus(it.Reviewer, "idle")
	x.poll()
	x.h.onPrompt = func(target, text string) {
		if !strings.Contains(target, "-dev-") || !strings.Contains(text, "findings to fix") {
			return
		}
		x.h.onPrompt = nil
		x.tr.mu.Lock()
		x.tr.prs[10].State = "merged"
		x.tr.mu.Unlock()
		x.e.Reconcile(context.Background())
	}
	x.reconcile()
	x.reconcile()
	if it.Phase != state.PhaseCleanup || it.Worker == "" {
		t.Fatalf("phase %s worker %q", it.Phase, it.Worker)
	}
	mustContain(t, x.h.lastPrompt(it.Worker), "Change of plan")
	mustContain(t, x.h.lastPrompt(it.Worker), leaveScratch)
}

// F29 (third follow-up): a branch worktree with a removal queued, running or
// waiting for its retry is not handed to a new worker until it is gone.
func TestF29PendingRemovalNotReused(t *testing.T) {
	x := newHarness(t, nil)
	old := "/repo/.supervisor/worktrees/tm-dev-9"
	x.wt.reuse = map[string]string{"sup/issue-1": old}
	x.e.St.Leftovers = []state.Leftover{{Agent: "tm-dev-9", Worktree: old, Branch: "sup/issue-1", Tries: 1, Err: "busy"}}
	x.wt.removeErr = errFake
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile() // the retry fails again; the worker must not get that worktree
	it := x.e.St.Items["issue-1"]
	for _, a := range x.e.St.Agents {
		if a.Worktree == old {
			t.Fatalf("%s got a worktree pending removal", a.Name)
		}
	}
	if it.Worker != "" {
		t.Fatalf("worker %q started on a worktree pending removal", it.Worker)
	}
	x.wt.removeErr = nil
	x.wt.mu.Lock()
	delete(x.wt.reuse, "sup/issue-1") // once removed, Branch makes a fresh one
	x.wt.mu.Unlock()
	x.reconcile() // the removal succeeds
	x.reconcile() // now the worker starts
	if it.Worker == "" || len(x.e.St.Leftovers) != 0 {
		t.Fatalf("worker %q leftovers %+v", it.Worker, x.e.St.Leftovers)
	}
}

// The local base branch is synced on the first reconcile, after a merge, and
// every few minutes otherwise; sync_base = false turns it off.
func TestSyncBaseScheduling(t *testing.T) {
	x := newHarness(t, nil)
	syncs := func() int { x.wt.mu.Lock(); defer x.wt.mu.Unlock(); return x.wt.syncs }
	toReview(t, x)
	n := syncs()
	if n != 1 {
		t.Fatalf("first reconciles: %d sync(s)", n)
	}
	x.reconcile()
	if syncs() != n {
		t.Fatal("synced again without a merge or the interval")
	}
	x.tr.prs[10].State = "merged"
	x.report(t, "tm-rev-1", EvMerged, 10, "merged")
	x.reconcile()
	if syncs() != n+1 {
		t.Fatalf("no sync after the merge: %d", syncs())
	}
	x.c.add(baseSyncEvery)
	x.reconcile()
	if syncs() != n+2 {
		t.Fatalf("no periodic sync: %d", syncs())
	}

	off := newHarness(t, func(c *config.Config) { c.Policy.SyncBase = false })
	off.reconcile()
	if off.wt.syncs != 0 {
		t.Fatal("synced with sync_base = false")
	}
}
