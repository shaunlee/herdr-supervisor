package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

func ownerOf(ct *claimTracker, key string) (tracker.Claim, bool) {
	return tracker.Owner(ct.claims("issue", key), tracker.WorkerRole)
}

func settling(x *harness, key string) bool {
	x.e.mu.Lock()
	defer x.e.mu.Unlock()
	_, ok := x.e.St.ClaimSettle[key]
	return ok
}

// claimedIssue: issue #1 claimed by a running worker.
func claimedIssue(t *testing.T) (*harness, *claimTracker, *state.Item) {
	t.Helper()
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.ClaimComment == 0 {
		t.Fatal("setup: not claimed")
	}
	if !settling(x, "1") {
		t.Fatal("the claim went out without being on the settle list")
	}
	return x, ct, it
}

// Round 14 #6: a release the tracker refuses is made by a later reconcile,
// and the issue leaves the list once its claim reads released.
func TestR14RefusedReleaseSettled(t *testing.T) {
	x, ct, it := claimedIssue(t)
	ct.mu.Lock()
	ct.failRelease = 1
	ct.mu.Unlock()
	x.e.mu.Lock()
	x.e.finish(context.Background(), it)
	x.e.mu.Unlock()
	if _, ok := ownerOf(ct, "1"); !ok {
		t.Fatal("setup: the release was not refused")
	}
	x.e.Reconcile(context.Background())
	x.e.Wait()
	if o, ok := ownerOf(ct, "1"); ok {
		t.Fatalf("still owned after reconcile: %+v", o)
	}
	x.e.Reconcile(context.Background())
	x.e.Wait()
	if settling(x, "1") {
		t.Fatal("still on the settle list after the release read back")
	}
}

// An issue reopened and claimed again is ours in progress: its new claim is
// not released.
func TestR14ReclaimedNotReleased(t *testing.T) {
	x, ct, it := claimedIssue(t)
	x.e.mu.Lock()
	x.e.finish(context.Background(), it)
	it.Closed = it.Closed.Add(-24 * 60 * 60 * 1e9) // long ago: open again means reopened
	x.e.mu.Unlock()
	for _, a := range x.e.St.Agents {
		x.e.Release(context.Background(), a.Name)
	}
	x.e.Wait()
	x.reconcile() // reopened: queued, a new worker claims it
	x.reconcile()
	x.e.mu.Lock()
	active, worker := it.Active(), it.Worker
	x.e.mu.Unlock()
	if !active || worker == "" {
		t.Fatalf("setup: not reworked (active %v worker %q)", active, worker)
	}
	for i := 0; i < 3; i++ {
		x.reconcile()
	}
	o, ok := ownerOf(ct, "1")
	if !ok || o.Instance != x.e.St.Instance {
		t.Fatalf("the new claim was released: %+v %v", o, ok)
	}
}

// On the list but no claim of ours was ever posted: one read, dropped, no
// comment written.
func TestR14SettleWithoutClaim(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["5"] = &tracker.Issue{Key: "5", State: "closed"}
	x.e.mu.Lock()
	x.e.settleLater("5", "")
	x.e.mu.Unlock()
	x.e.Reconcile(context.Background())
	x.e.Wait()
	if settling(x, "5") {
		t.Fatal("not dropped")
	}
	ct.mu.Lock()
	defer ct.mu.Unlock()
	if n := len(ct.comments["issue/5"]); n != 0 {
		t.Fatalf("%d comment(s) written", n)
	}
}

// Offline, nothing is settled (no tracker writes); online again it is.
func TestR14NoSettleOffline(t *testing.T) {
	x, ct, it := claimedIssue(t)
	ct.mu.Lock()
	ct.failRelease = 1
	ct.mu.Unlock()
	x.e.mu.Lock()
	x.e.finish(context.Background(), it)
	x.e.mu.Unlock()
	x.e.GoOffline()
	ct.mu.Lock()
	n := len(ct.comments["issue/1"])
	ct.mu.Unlock()
	x.e.Reconcile(context.Background())
	x.e.Wait()
	ct.mu.Lock()
	m := len(ct.comments["issue/1"])
	ct.mu.Unlock()
	if m != n {
		t.Fatal("a release written offline")
	}
	if _, err := x.e.GoOnline(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	x.e.Reconcile(context.Background())
	x.e.Wait()
	if _, ok := ownerOf(ct, "1"); ok {
		t.Fatal("not released once online")
	}
}

// Round 14 #5: the issue closes while the claim is being made; the re-read
// sees it closed: no task for the worker, and the claim ends up released.
func TestR14ClosedOnRereadNoTask(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	ct.afterComment = func(kind, key string) {
		if kind == "issue" {
			ct.afterComment = nil
			x.tr.mu.Lock()
			x.tr.issues["1"].State = "closed"
			x.tr.mu.Unlock()
		}
	}
	x.e.Reconcile(context.Background())
	x.e.Wait()
	x.h.mu.Lock()
	for name, ps := range x.h.prompts {
		for _, p := range ps {
			if strings.Contains(p, "issue #1") {
				x.h.mu.Unlock()
				t.Fatalf("%s got the task of a closed issue", name)
			}
		}
	}
	x.h.mu.Unlock()
	for i := 0; i < 2; i++ {
		x.e.Reconcile(context.Background())
		x.e.Wait()
	}
	if o, ok := ownerOf(ct, "1"); ok {
		t.Fatalf("the closed issue keeps our claim: %+v", o)
	}
}

// A retired checkout that holds work is reported to the coordinator at once.
func TestR14KeptInAtticReported(t *testing.T) {
	x := newHarness(t, nil)
	x.wt.mu.Lock()
	x.wt.kept = map[string]string{"/repo/.supervisor/worktrees/tm-dev-1": "it has untracked files (?? notes.txt)"}
	x.wt.mu.Unlock()
	x.e.mu.Lock()
	x.e.removeAsync(state.Leftover{Agent: "tm-dev-1", Worktree: "/repo/.supervisor/worktrees/tm-dev-1", Since: x.c.now()})
	x.e.mu.Unlock()
	x.e.Wait()
	x.e.mu.Lock()
	x.e.save()
	x.e.mu.Unlock()
	x.reconcile()
	x.e.mu.Lock()
	defer x.e.mu.Unlock()
	if !hasMsg(x, state.MsgFYI, "notes.txt") {
		t.Fatal("the coordinator was not told")
	}
	// the coordinator passes it on: removing it is the human's call
	if !hasMsg(x, state.MsgFYI, "For the human (not for agents): look at it, then `git worktree remove --force") {
		t.Fatal("the attic note does not leave the removal to the human")
	}
}
