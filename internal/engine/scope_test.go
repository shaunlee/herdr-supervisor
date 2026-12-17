package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// scopeRound2 runs review round 1 at aaaa1111 (finding thread 7 on a.go:3)
// and the coder's push to bbbb2222, returning the item in round 2.
func scopeRound2(t *testing.T) (*harness, *inlineTracker, *state.Item) {
	t.Helper()
	x := newHarness(t, nil)
	it2 := &inlineTracker{fakeTracker: x.tr}
	x.e.Tracker = it2
	it := reviewWithHead(t, x, "aaaa1111")
	if p := x.h.lastPrompt("tm-rev-1"); strings.Contains(p, "Re-review scope") {
		t.Fatalf("round 1 got a re-review limit:\n%s", p)
	}
	it2.post(7, "a.go", 3)
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:3, nil deref (comment:7)")
	x.tr.prs[10].HeadSHA = "bbbb2222"
	x.report(t, "tm-dev-1", EvPushed, 10, "fixed")
	if it.ScopeBase != "aaaa1111" {
		t.Fatalf("scope base = %q, want aaaa1111", it.ScopeBase)
	}
	mustContainAll(t, x.h.lastPrompt("tm-rev-1"), "Re-review scope", "git diff aaaa1111 bbbb2222", "fixed in this PR")
	x.wt.changed = map[string][][2]int{"a.go": {{10, 12}}}
	return x, it2, it
}

func findings(x *harness, text string) error {
	_, err := x.e.Report(context.Background(), "tm-rev-1", EvFindings, 10, text)
	return err
}

// A re-review may not open new [P2]/[P3] threads on lines unchanged since the
// round before; replies in earlier threads and changed lines are fine.
func TestReReviewNewFindingOnUnchangedLineRejected(t *testing.T) {
	x, it2, it := scopeRound2(t)
	it2.post(9, "a.go", 20) // new thread, line 20 unchanged since aaaa1111
	it2.post(10, "a.go", 3) // reply in thread 7: the old finding, unfixed
	it2.post(11, "a.go", 11)
	err := findings(x, "P1x1 P2x2\n1. [P1] a.go:3, still nil (comment:7)\n2. [P2] a.go:20, also wrong (comment:9)\n3. [P2] a.go:11, new bug (comment:11)")
	if err == nil {
		t.Fatal("new finding on an unchanged line accepted")
	}
	mustContainAll(t, err.Error(), "finding 2", "a.go:20", "has not changed since aaaa1111", "follow-up issue", "Out of scope:", "reply in its original thread", "[P0] or [P1], it is fixed in this PR")
	if strings.Contains(err.Error(), "finding 1") || strings.Contains(err.Error(), "finding 3") {
		t.Fatalf("flagged a finding that is allowed:\n%v", err)
	}
	if it.Rounds != 1 || it.Phase != state.PhaseReviewing {
		t.Fatalf("a rejected report changed the item: rounds %d phase %s", it.Rounds, it.Phase)
	}
	// moved to a follow-up issue: accepted
	x.tr.issues["2"] = &tracker.Issue{Key: "2", State: "open"}
	if err := findings(x, "P1x1 P2x1\n1. [P1] a.go:3, still nil (comment:7)\n2. [P2] a.go:11, new bug (comment:11)\n\nOut of scope:\n- #2 also wrong"); err != nil {
		t.Fatal(err)
	}
}

// [P0] and [P1] are fixed in this PR, never refused; nor is what cannot be told.
func TestReReviewScopeExemptions(t *testing.T) {
	t.Run("P0", func(t *testing.T) {
		x, it2, _ := scopeRound2(t)
		it2.post(9, "a.go", 20)
		if err := findings(x, "P0x1\n1. [P0] a.go:20, sql injection (comment:9)"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("P1", func(t *testing.T) {
		x, it2, it := scopeRound2(t)
		it2.post(9, "a.go", 20)
		if err := findings(x, "P1x1\n1. [P1] a.go:20, off by one (comment:9)"); err != nil {
			t.Fatal(err)
		}
		if it.Phase != state.PhaseFixing {
			t.Fatalf("a late [P1] did not go back to the coder: phase %s", it.Phase)
		}
	})
	t.Run("removed line", func(t *testing.T) {
		x, it2, _ := scopeRound2(t)
		it2.cs = append(it2.cs, tracker.ReviewComment{ID: 9, Path: "a.go", Line: 20, Old: true})
		if err := findings(x, "P2x1\n1. [P2] a.go:20, lost check (comment:9)"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("diff fails", func(t *testing.T) {
		x, it2, _ := scopeRound2(t)
		x.wt.changeErr = errors.New("aaaa1111 is not an ancestor of bbbb2222")
		it2.post(9, "a.go", 20)
		if err := findings(x, "P2x1\n1. [P2] a.go:20, x (comment:9)"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("head moved during the round", func(t *testing.T) {
		x, it2, it := scopeRound2(t)
		x.tr.prs[10].HeadSHA = "cccc3333"
		x.report(t, "tm-dev-1", EvPushed, 10, "more")
		if !it.RoundMoved {
			t.Fatal("setup: round not moved")
		}
		it2.post(9, "a.go", 20)
		if err := findings(x, "P2x1\n1. [P2] a.go:20, x (comment:9)"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("reviewer never told", func(t *testing.T) {
		x, it2, it := scopeRound2(t)
		it.ScopeBase = "" // e.g. its prompt came from a version without the rule
		it2.post(9, "a.go", 20)
		if err := findings(x, "P2x1\n1. [P2] a.go:20, x (comment:9)"); err != nil {
			t.Fatal(err)
		}
		if len(x.wt.diffs) != 0 {
			t.Fatalf("diffed without a base: %v", x.wt.diffs)
		}
	})
}

// A replacement reviewer spawned for a later round is told the same limit
// in its task prompt, and held to it.
func TestReReviewScopeInReplacementTask(t *testing.T) {
	x := newHarness(t, nil)
	it2 := &inlineTracker{fakeTracker: x.tr}
	x.e.Tracker = it2
	it := reviewWithHead(t, x, "aaaa1111")
	it2.post(7, "a.go", 3)
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:3, nil deref (comment:7)")
	if _, err := x.e.Release(context.Background(), "tm-rev-1"); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	x.e.mu.Lock()
	it.Held, it.HeldWhy = false, ""
	x.e.mu.Unlock()
	x.tr.prs[10].HeadSHA = "bbbb2222"
	x.report(t, "tm-dev-1", EvPushed, 10, "fixed")
	x.reconcile()
	if it.Reviewer == "" || it.Reviewer == "tm-rev-1" {
		t.Fatalf("setup: no replacement reviewer (%q) phase %s", it.Reviewer, it.Phase)
	}
	mustContainAll(t, x.h.lastPrompt(it.Reviewer), "Re-review scope", "git diff aaaa1111 bbbb2222")
	if it.ScopeBase != "aaaa1111" {
		t.Fatalf("replacement's scope base = %q", it.ScopeBase)
	}
	x.wt.changed = map[string][][2]int{"a.go": {{10, 12}}}
	it2.post(9, "a.go", 20)
	if _, err := x.e.Report(context.Background(), it.Reviewer, EvFindings, 10, "P2x1\n1. [P2] a.go:20, x (comment:9)"); err == nil {
		t.Fatal("replacement's new finding on an unchanged line accepted")
	}
}

func mustContainAll(t *testing.T, s string, subs ...string) {
	t.Helper()
	for _, sub := range subs {
		mustContain(t, s, sub)
	}
}

// After the coder merged the base in, the base's own changes are in the
// diff since the last round, but they are not this PR's: no new [P2]/[P3]
// threads there either.
func TestReReviewScopeIgnoresMergedBase(t *testing.T) {
	x, it2, _ := scopeRound2(t)
	x.wt.mergeBase = "mmmm0000"
	x.wt.changed = map[string][][2]int{"a.go": {{10, 30}}}                              // since aaaa1111, base merge included
	x.wt.changedFrom = map[string]map[string][][2]int{"mmmm0000": {"a.go": {{10, 12}}}} // the PR's own
	it2.post(9, "a.go", 20)
	err := findings(x, "P2x1\n1. [P2] a.go:20, x (comment:9)")
	if err == nil {
		t.Fatal("a new finding on a line only the merged base changed was accepted")
	}
	mustContain(t, err.Error(), "base branch merged in does not count")
	it2.post(10, "a.go", 11)
	if err := findings(x, "P2x1\n1. [P2] a.go:11, x (comment:10)"); err != nil {
		t.Fatal(err)
	}
}
