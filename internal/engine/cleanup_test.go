package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// (1) A coder released without cleaning up keeps its branch checkout for a
// successor; when the item ends without one, the checkout goes, carefully
// (nothing lost), and the branch only if merged or pushed.
func TestKeptWorktreeRemovedWhenItemEnds(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	wt := x.e.St.Agents["tm-dev-1"].Worktree
	if _, err := x.e.Release(context.Background(), "tm-dev-1"); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	if it.KeptWorktree != wt || len(x.wt.careful) != 0 {
		t.Fatalf("kept %q careful %v", it.KeptWorktree, x.wt.careful)
	}
	x.e.mu.Lock()
	x.e.retire(context.Background(), it, "Issue closed by hand.")
	x.e.save()
	x.e.mu.Unlock()
	x.e.Wait()
	if it.Phase != state.PhaseDone || len(x.wt.careful) != 1 || x.wt.careful[0] != wt+" sup/issue-1 merged=" {
		t.Fatalf("phase %s careful %v", it.Phase, x.wt.careful)
	}
	if it.KeptWorktree != "" || len(x.e.St.Leftovers) != 0 {
		t.Fatalf("kept %q leftovers %+v", it.KeptWorktree, x.e.St.Leftovers)
	}
}

// (1)+(3) merged outside the flow with nobody to clean up: the kept checkout
// goes with its branch (merged), and the remote sup/ branch is deleted at the
// merged commit.
func TestMergedOutsideCleansKeptAndRemote(t *testing.T) {
	x := newHarness(t, nil)
	it := toReview(t, x)
	x.tr.prs[10].HeadSHA = "abc123"
	if _, err := x.e.Release(context.Background(), "tm-dev-1"); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	x.e.mu.Lock()
	x.e.St.Agents["tm-rev-1"].Expecting = false // not about to report it: merged by someone else
	x.e.mu.Unlock()
	x.tr.mu.Lock()
	x.tr.prs[10].State = "merged"
	x.tr.mu.Unlock()
	x.reconcile()
	if it.Phase != state.PhaseDone || !it.Merged {
		t.Fatalf("phase %s merged %v", it.Phase, it.Merged)
	}
	if !strings.Contains(strings.Join(x.wt.careful, "\n"), "tm-dev-1 sup/issue-1 merged=abc123") {
		t.Fatalf("careful %v", x.wt.careful)
	}
	if len(x.wt.remoteDel) != 1 || x.wt.remoteDel[0] != "sup/issue-1 abc123" {
		t.Fatalf("remote %v", x.wt.remoteDel)
	}
}

// (3) only sup/ branches of this repo, only with the policy on.
func TestRemoteBranchDeletionLimits(t *testing.T) {
	for _, tc := range []struct {
		name string
		pr   tracker.PR
		mut  func(*config.Config)
	}{
		{"policy off", tracker.PR{HeadRef: "sup/issue-1", HeadSHA: "a"}, func(c *config.Config) { c.Policy.DeleteMergedBranches = false }},
		{"not a sup branch", tracker.PR{HeadRef: "feature/x", HeadSHA: "a"}, nil},
		{"fork", tracker.PR{HeadRef: "sup/issue-1", HeadSHA: "a", CrossRepo: true}, nil},
		{"no commit", tracker.PR{HeadRef: "sup/issue-1"}, nil},
	} {
		x := newHarness(t, tc.mut)
		x.e.mu.Lock()
		x.e.deleteMergedBranch(tc.pr)
		x.e.mu.Unlock()
		x.e.Wait()
		if len(x.wt.remoteDel) != 0 {
			t.Fatalf("%s: deleted %v", tc.name, x.wt.remoteDel)
		}
	}
}

// (3) a verified merge by the reviewer deletes the remote branch too.
func TestReviewerMergeDeletesRemoteBranch(t *testing.T) {
	x := newHarness(t, nil)
	toReview(t, x)
	x.tr.prs[10].HeadSHA = "def456"
	x.tr.prs[10].State = "merged"
	x.report(t, "tm-rev-1", EvMerged, 10, "merged")
	x.e.Wait()
	if len(x.wt.remoteDel) != 1 || x.wt.remoteDel[0] != "sup/issue-1 def456" {
		t.Fatalf("remote %v", x.wt.remoteDel)
	}
}

// (2) the sweep: an unused worktree goes after the grace period; one in use
// stays; one with uncommitted work is left, said once, not retried.
func TestOrphanSweep(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	used := x.e.St.Agents["tm-dev-1"].Worktree
	x.wt.mu.Lock()
	x.wt.list = map[string]string{used: "sup/issue-1", "/repo/.supervisor/worktrees/old-1": "sup/gone-1",
		"/repo/.supervisor/worktrees/old-2": "", "/repo/.supervisor/worktrees/wip": "sup/gone-2"}
	x.wt.unsaved = map[string]string{"/repo/.supervisor/worktrees/wip": "it has uncommitted or untracked changes"}
	x.wt.mu.Unlock()
	x.c.add(orphanSweepEvery)
	x.reconcile() // first seen
	if len(x.wt.careful) != 0 || len(x.e.St.Orphans) != 3 {
		t.Fatalf("removed before the grace period: %v orphans %v", x.wt.careful, x.e.St.Orphans)
	}
	x.c.add(orphanGrace + orphanSweepEvery)
	x.reconcile()
	got := strings.Join(x.wt.careful, "\n")
	if !strings.Contains(got, "old-1 sup/gone-1 merged=") || !strings.Contains(got, "old-2  merged=") || strings.Contains(got, used) {
		t.Fatalf("careful %v", x.wt.careful)
	}
	if o := x.e.St.Orphans["/repo/.supervisor/worktrees/wip"]; o.Left == "" || !hasMsg(x, state.MsgFYI, "Left worktree") {
		t.Fatalf("wip not left alone: %+v", o)
	}
	if !hasMsg(x, state.MsgFYI, "For the human (not for agents): look at it and remove it by hand") {
		t.Fatal("the left-in-place note does not leave the removal to the human")
	}
	n := len(x.wt.careful)
	x.c.add(orphanGrace + orphanSweepEvery)
	x.reconcile()
	if len(x.wt.careful) != n {
		t.Fatalf("left-alone worktree retried: %v", x.wt.careful)
	}
}

var _ = time.Second

// Finding 16: the normal `cleaned` path removes the coder's checkout the safe
// way too, with the merged head, so unsaved work and an unpushed branch stay.
func TestCleanedUsesSafeRemoval(t *testing.T) {
	x := newHarness(t, nil)
	toReview(t, x)
	x.tr.prs[10].HeadSHA = "def456"
	x.tr.prs[10].State = "merged"
	x.report(t, "tm-rev-1", EvMerged, 10, "merged")
	x.wt.mu.Lock()
	x.wt.unsaved = map[string]string{"/repo/.supervisor/worktrees/tm-dev-1": "it has uncommitted changes or untracked files (notes.txt)"}
	x.wt.mu.Unlock()
	x.report(t, "tm-dev-1", EvCleaned, 0, "cleaned")
	x.e.Wait()
	x.e.mu.Lock()
	defer x.e.mu.Unlock()
	if !strings.Contains(strings.Join(x.wt.careful, "\n"), "tm-dev-1 sup/issue-1 merged=def456") {
		t.Fatalf("coder checkout not removed the safe way: %v", x.wt.careful)
	}
	if o := x.e.St.Orphans["/repo/.supervisor/worktrees/tm-dev-1"]; o.Left == "" || !hasMsg(x, state.MsgFYI, "Left worktree") {
		t.Fatalf("unsaved work not left in place and reported: %+v", o)
	}
}

// Every request to clean up tells the agent to leave $SUP_SCRATCH alone: the
// merge handoff to the coder, the reviewer's merge instructions, and the
// change of plan sent to a worker whose task went stale (F08).
func TestCleanupPromptsLeaveScratch(t *testing.T) {
	x := newHarness(t, nil)
	toReview(t, x)
	mustContain(t, x.h.lastPrompt("tm-rev-1"), leaveScratch)
	x.tr.prs[10].HeadSHA = "def456"
	x.tr.prs[10].State = "merged"
	x.report(t, "tm-rev-1", EvMerged, 10, "merged")
	mustContain(t, x.h.lastPrompt("tm-dev-1"), leaveScratch)
	// a report that does not fit the cleanup phase is answered with the hint
	if _, err := x.e.Report(context.Background(), "tm-dev-1", EvPushed, 10, "x"); err == nil {
		t.Fatal("pushed accepted during cleanup")
	} else {
		mustContain(t, err.Error(), leaveScratch)
	}

	// merged outside the review flow (after findings: no report is due from the reviewer)
	x = newHarness(t, nil)
	toReview(t, x)
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad")
	x.tr.mu.Lock()
	x.tr.prs[10].State = "merged"
	x.tr.mu.Unlock()
	x.reconcile()
	x.h.setStatus("tm-dev-1", "idle")
	x.poll()
	mustContain(t, x.h.lastPrompt("tm-dev-1"), "was merged")
	mustContain(t, x.h.lastPrompt("tm-dev-1"), leaveScratch)

	// retired while its worker works
	x = newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.e.mu.Lock()
	x.e.retire(context.Background(), x.e.St.Items["issue-1"], "Issue closed by hand.")
	x.e.mu.Unlock()
	mustContain(t, x.h.lastPrompt("tm-dev-1"), "Issue closed by hand.")
	mustContain(t, x.h.lastPrompt("tm-dev-1"), leaveScratch)
}
