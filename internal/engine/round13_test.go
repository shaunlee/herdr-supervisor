package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// Round 13 #4: the issue is closed while the claim comment is on its way,
// and reconcile's release lands before it: the claim does not stay active.
func TestR13ClaimLandingAfterReleaseIsReleased(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	ct.beforeComment = func(kind, key, body string) {
		if kind != "issue" || !strings.Contains(body, "active") {
			return
		}
		ct.beforeComment = nil
		// reconcile meanwhile: the issue is closed, the item finished and
		// its release posted (this comment lands first)
		x.e.mu.Lock()
		if it := x.e.St.Items["issue-1"]; it != nil {
			it.Phase, it.Closed = state.PhaseDone, x.c.now()
			ct.mu.Lock()
			ct.add("issue", "1", ct.login, tracker.FormatClaim(x.e.claimFor("supervisor", "coordinator", "", "released", "Work finished.", "")))
			ct.mu.Unlock()
		}
		x.e.mu.Unlock()
	}
	x.e.Reconcile(context.Background())
	x.e.Wait()
	x.e.Reconcile(context.Background()) // settleClaims sees our late claim
	x.e.Wait()
	if o, ok := tracker.Owner(ct.claims("issue", "1"), tracker.WorkerRole); ok {
		t.Fatalf("the tracker still names an owner of the closed issue: %+v", o)
	}
	x.e.Reconcile(context.Background()) // and confirms it is released
	x.e.mu.Lock()
	if _, ok := x.e.St.ClaimSettle["1"]; ok {
		x.e.mu.Unlock()
		t.Fatal("issue still on the settle list after the release read back")
	}
	x.e.mu.Unlock()
	x.e.mu.Lock()
	defer x.e.mu.Unlock()
	if it := x.e.St.Items["issue-1"]; it.Phase != state.PhaseDone {
		t.Fatalf("phase %q", it.Phase)
	}
	for _, a := range x.e.St.Agents {
		t.Fatalf("an agent was left for the closed issue: %s", a.Name)
	}
}

// Round 13 #4 (the other side): put on hold while the comment is on its
// way, the item stays ours, so its claim is not released.
func TestR13ClaimKeptWhenOnlyHeld(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	ct.beforeComment = func(kind, key, body string) {
		if kind != "issue" || !strings.Contains(body, "active") {
			return
		}
		ct.beforeComment = nil
		x.e.mu.Lock()
		if x.e.St.OwnerWait == nil {
			x.e.St.OwnerWait = map[string]bool{}
		}
		x.e.St.OwnerWait["issue-1"] = true
		x.e.mu.Unlock()
	}
	x.e.Reconcile(context.Background())
	x.e.Wait()
	for _, c := range ct.claims("issue", "1") {
		if c.State == "released" {
			t.Fatalf("claim released for an item that is only held: %+v", c)
		}
	}
}
