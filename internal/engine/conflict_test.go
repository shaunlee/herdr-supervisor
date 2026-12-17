package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

func noAutoReview(c *config.Config) { c.Policy.AutoReview = false }

// openPR runs issue 1 up to its PR #10 at head.
func openPR(t *testing.T, x *harness, head string) (*state.Item, string) {
	t.Helper()
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", HeadSHA: head}
	out := x.report(t, "tm-dev-1", EvPR, 10, "")
	return x.e.St.Items["issue-1"], out
}

func prompts(x *harness, to string) int {
	x.h.mu.Lock()
	defer x.h.mu.Unlock()
	return len(x.h.prompts[to])
}

// A PR that does not merge into the base is registered but goes back to
// the coder before any reviewer starts; once it merges, review starts.
func TestConflictingPRNotReviewed(t *testing.T) {
	x := newHarness(t, nil)
	x.wt.conflicts = map[string][]string{"aaaa1111": {"a.go", "sp ace.go"}}
	it, out := openPR(t, x, "aaaa1111")
	mustContainAll(t, out, "registered", "does not merge", "a.go, sp ace.go", "git rebase origin/main", "sup report pushed --pr 10")
	if it.Phase != state.PhaseFixing || it.PR != 10 {
		t.Fatalf("phase %s pr %d", it.Phase, it.PR)
	}
	n := prompts(x, "tm-dev-1")
	x.reconcile()
	x.reconcile()
	if it.Reviewer != "" {
		t.Fatalf("a reviewer started on a PR that does not merge: %s", it.Reviewer)
	}
	if got := prompts(x, "tm-dev-1"); got != n {
		t.Fatalf("the coder was told again (%d prompts, was %d):\n%s", got, n, x.h.lastPrompt("tm-dev-1"))
	}
	x.tr.prs[10].HeadSHA = "bbbb2222" // merged the base in: clean
	x.report(t, "tm-dev-1", EvPushed, 10, "merged origin/main")
	x.reconcile()
	if it.Reviewer == "" {
		t.Fatalf("no reviewer once it merges: phase %s", it.Phase)
	}
}

// A push that still conflicts is refused, and the item stays as it was.
func TestConflictingPushRejected(t *testing.T) {
	x, _, it := scopeRound2Fixing(t)
	x.wt.conflicts = map[string][]string{"bbbb2222": {"b.go"}}
	x.tr.prs[10].HeadSHA = "bbbb2222"
	_, err := x.e.Report(context.Background(), "tm-dev-1", EvPushed, 10, "fixed")
	if err == nil {
		t.Fatal("a push that does not merge was sent to review")
	}
	mustContainAll(t, err.Error(), "does not merge", "b.go", "git merge origin/main", "not a rebase")
	if it.Phase != state.PhaseFixing || it.ReviewSHA != "aaaa1111" || len(it.Conflicts) != 0 {
		t.Fatalf("a refused push changed the item: phase %s review %s conflicts %v", it.Phase, it.ReviewSHA, it.Conflicts)
	}
	delete(x.wt.conflicts, "bbbb2222")
	x.report(t, "tm-dev-1", EvPushed, 10, "fixed")
	if it.Phase != state.PhaseReviewing {
		t.Fatalf("phase %s", it.Phase)
	}
}

// scopeRound2Fixing: round 1 found something; the coder is fixing.
func scopeRound2Fixing(t *testing.T) (*harness, *inlineTracker, *state.Item) {
	t.Helper()
	x := newHarness(t, nil)
	it2 := &inlineTracker{fakeTracker: x.tr}
	x.e.Tracker = it2
	it := reviewWithHead(t, x, "aaaa1111")
	it2.post(7, "a.go", 3)
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:3, nil deref (comment:7)")
	if it.Phase != state.PhaseFixing {
		t.Fatalf("setup: phase %s", it.Phase)
	}
	return x, it2, it
}

// The base moves under a PR waiting for review: the coder hears it once
// per head, and a replacement coder's task carries it.
func TestBaseMoveSendsPRBack(t *testing.T) {
	x := newHarness(t, noAutoReview)
	it, _ := openPR(t, x, "aaaa1111")
	if it.Phase != state.PhasePROpen {
		t.Fatalf("setup: phase %s", it.Phase)
	}
	x.wt.base = "base0002"
	x.wt.conflicts = map[string][]string{"aaaa1111": {"x.go"}}
	x.e.conflictDue = true
	x.reconcile()
	if it.Phase != state.PhaseFixing {
		t.Fatalf("not sent back: phase %s", it.Phase)
	}
	mustContainAll(t, x.h.lastPrompt("tm-dev-1"), "PR #10 no longer merges", "x.go", "sup report pushed --pr 10")
	n := prompts(x, "tm-dev-1")
	x.wt.base = "base0003" // moves again, same head: nothing new to say
	x.e.conflictDue = true
	x.reconcile()
	if got := prompts(x, "tm-dev-1"); got != n {
		t.Fatalf("told again for the same head:\n%s", x.h.lastPrompt("tm-dev-1"))
	}
	if !strings.HasPrefix(it.ConflictSeen, "base0003..") {
		t.Fatalf("latest check not recorded: %s", it.ConflictSeen)
	}

	if _, err := x.e.Release(context.Background(), "tm-dev-1"); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	x.e.mu.Lock()
	it.Held, it.HeldWhy = false, ""
	x.e.mu.Unlock()
	x.reconcile()
	if it.Worker == "" || it.Worker == "tm-dev-1" {
		t.Fatalf("no replacement coder: %q", it.Worker)
	}
	mustContainAll(t, x.h.lastPrompt(it.Worker), "no longer merges", "x.go", "sup report pushed --pr 10")
}

// A base move during a review round does not interrupt it; the findings
// take the conflict back to the coder.
func TestBaseMoveDuringReview(t *testing.T) {
	x := newHarness(t, nil)
	it2 := &inlineTracker{fakeTracker: x.tr}
	x.e.Tracker = it2
	it := reviewWithHead(t, x, "aaaa1111")
	nc, nr := prompts(x, "tm-dev-1"), prompts(x, "tm-rev-1")
	x.wt.base = "base0002"
	x.wt.conflicts = map[string][]string{"aaaa1111": {"y.go"}}
	x.e.conflictDue = true
	x.reconcile()
	if it.Phase != state.PhaseReviewing || prompts(x, "tm-dev-1") != nc || prompts(x, "tm-rev-1") != nr {
		t.Fatalf("the round was interrupted: phase %s", it.Phase)
	}
	it2.post(7, "a.go", 3)
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:3, nil deref (comment:7)")
	mustContainAll(t, x.h.lastPrompt("tm-dev-1"), "nil deref", "the base branch moved during the review", "y.go", "git merge origin/main")
	n := prompts(x, "tm-dev-1")
	x.e.conflictDue = true
	x.reconcile()
	if prompts(x, "tm-dev-1") != n {
		t.Fatalf("told again:\n%s", x.h.lastPrompt("tm-dev-1"))
	}
}

// What cannot be told does not hold anything up; a result for an item
// that moved on meanwhile is dropped.
func TestConflictUnknownAndStale(t *testing.T) {
	x := newHarness(t, nil)
	x.wt.conflictErr = errors.New("git too old")
	it, _ := openPR(t, x, "aaaa1111")
	x.reconcile()
	if it.Reviewer == "" {
		t.Fatalf("an unknown merge check held up the review: phase %s", it.Phase)
	}

	x.e.mu.Lock()
	defer x.e.mu.Unlock()
	before := *it
	x.e.applyConflict(context.Background(), conflictResult{
		conflictCheck: conflictCheck{id: it.ID, phase: it.Phase, reviewSHA: "old", pr: 10, head: "aaaa1111"},
		base:          "base0002", files: []string{"z.go"}})
	if it.ConflictSeen != before.ConflictSeen || len(it.Conflicts) != 0 || it.Phase != before.Phase {
		t.Fatalf("a stale result was applied: %+v", it)
	}
}

// A check that cannot be done waits for the next due scan instead of
// fetching again on every reconcile.
func TestConflictScanPaced(t *testing.T) {
	x := newHarness(t, nil)
	x.wt.conflictErr = errors.New("git too old")
	openPR(t, x, "aaaa1111")
	x.reconcile()
	n := len(x.wt.checks)
	x.reconcile()
	x.reconcile()
	if got := len(x.wt.checks); got != n {
		t.Fatalf("an unknown result was checked again on every reconcile: %d checks, was %d", got, n)
	}
	x.wt.fetchErr = errors.New("offline")
	x.e.conflictDue = true
	x.reconcile()
	f := x.wt.fetches
	x.reconcile()
	if x.wt.fetches != f {
		t.Fatalf("a failed fetch was retried on every reconcile: %d fetches, was %d", x.wt.fetches, f)
	}
	x.e.conflictDue = true // a merge
	x.reconcile()
	if x.wt.fetches != f+1 {
		t.Fatalf("a merge did not bring a new check: %d fetches", x.wt.fetches)
	}
}

// The coder sent back at `pr` is expected to report again.
func TestConflictAtPRExpectsReport(t *testing.T) {
	x := newHarness(t, nil)
	x.wt.conflicts = map[string][]string{"aaaa1111": {"a.go"}}
	openPR(t, x, "aaaa1111")
	if a := x.e.St.Agents["tm-dev-1"]; !a.Expecting {
		t.Fatal("the coder sent back to resolve a conflict is not expected to report")
	}
}

// A replacement coder for a findings round also hears about a conflict,
// after the base moved more than once.
func TestReplacementFixerGetsConflict(t *testing.T) {
	x, _, it := scopeRound2Fixing(t)
	x.wt.conflicts = map[string][]string{"aaaa1111": {"q.go"}}
	for _, b := range []string{"base0002", "base0003"} {
		x.wt.base = b
		x.e.conflictDue = true
		x.reconcile()
	}
	mustContainAll(t, x.h.lastPrompt("tm-dev-1"), "base branch moved while you fix", "q.go")
	if _, err := x.e.Release(context.Background(), "tm-dev-1"); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	x.e.mu.Lock()
	it.Held, it.HeldWhy = false, ""
	x.e.mu.Unlock()
	x.reconcile()
	if it.Worker == "" || it.Worker == "tm-dev-1" {
		t.Fatalf("no replacement coder: %q", it.Worker)
	}
	mustContainAll(t, x.h.lastPrompt(it.Worker), "nil deref", "Also:", "q.go", "git merge origin/main")
}

// With auto_review off, a PR sent back at `pr` for a conflict is put to the
// coordinator for review once the coder pushed the resolution.
func TestConflictAtPRNoAutoReviewAsksForReviewer(t *testing.T) {
	x := newHarness(t, noAutoReview)
	x.wt.conflicts = map[string][]string{"aaaa1111": {"a.go"}}
	it, _ := openPR(t, x, "aaaa1111")
	x.tr.prs[10].HeadSHA = "bbbb2222"
	out := x.report(t, "tm-dev-1", EvPushed, 10, "merged the base")
	x.reconcile()
	x.reconcile()
	if it.Phase != state.PhasePROpen || it.Reviewer != "" {
		t.Fatalf("setup: phase %s reviewer %q", it.Phase, it.Reviewer)
	}
	asked := false
	for _, m := range x.e.Inbox() {
		asked = asked || (m.Kind == state.MsgQuestion && strings.Contains(m.Text, "sup spawn reviewer --pr 10"))
	}
	if !asked {
		t.Fatal("nobody was asked to start a reviewer")
	}
	if strings.Contains(out, "a reviewer will be assigned") {
		t.Fatalf("the coder was promised a reviewer nobody starts: %s", out)
	}
}

// A coder replacing one that resolved the conflict (the latest check is
// clean) is told to confirm it merges, not handed an empty findings list.
func TestReplacementAfterConflictResolved(t *testing.T) {
	x := newHarness(t, nil)
	x.wt.conflicts = map[string][]string{"aaaa1111": {"a.go"}}
	it, _ := openPR(t, x, "aaaa1111")
	x.tr.prs[10].HeadSHA = "bbbb2222" // pushed, not reported yet
	x.reconcile()
	if it.Phase != state.PhaseFixing || len(it.Conflicts) != 0 || it.Findings != "" {
		t.Fatalf("setup: phase %s conflicts %v findings %q", it.Phase, it.Conflicts, it.Findings)
	}
	if _, err := x.e.Release(context.Background(), "tm-dev-1"); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	x.e.mu.Lock()
	it.Held, it.HeldWhy = false, ""
	x.e.mu.Unlock()
	x.reconcile()
	if it.Worker == "" || it.Worker == "tm-dev-1" {
		t.Fatalf("no replacement coder: %q", it.Worker)
	}
	p := x.h.lastPrompt(it.Worker)
	if strings.Contains(p, "review findings to fix") {
		t.Fatalf("handed an empty findings list:\n%s", p)
	}
	mustContainAll(t, p, "did not merge into origin/main", "merges now", "sup report pushed --pr 10")
}

// Once a pushed head passes the merge check, the old send-back is over: a
// later coder on the item is not told about a conflict that is gone.
func TestResolvedConflictForgotten(t *testing.T) {
	x := newHarness(t, noAutoReview)
	x.wt.conflicts = map[string][]string{"aaaa1111": {"a.go"}}
	it, _ := openPR(t, x, "aaaa1111")
	if it.ConflictTold == "" {
		t.Fatal("setup: not sent back")
	}
	x.tr.prs[10].HeadSHA = "bbbb2222"
	x.report(t, "tm-dev-1", EvPushed, 10, "merged the base")
	if it.ConflictTold != "" {
		t.Fatalf("a resolved send-back is kept: %q", it.ConflictTold)
	}
}
