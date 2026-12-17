package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/capacity"
	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// P1-1: a takeover that lands while ClaimChecks is reading the tracker must not crash it.
func TestTakeoverDuringOwnerCheck(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.e.login = "shaun"
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	other := tracker.Claim{Instance: "other-inst", Host: "mac-b", Team: "tm", Agent: "a", Role: "coder", Session: "s9", State: "active"}
	ct.add("issue", "1", "shaun", tracker.FormatClaim(other))
	x.e.St.Items["issue-1"] = &state.Item{ID: "issue-1", Kind: state.KindIssue, Key: "1", Phase: state.PhaseQueued,
		Created: x.c.now(), Updated: x.c.now(), Foreign: &state.ForeignClaim{Instance: "other-inst", Since: x.c.now()}}
	ct.onComments = func(kind, key string) {
		ct.onComments = nil
		if _, err := x.e.Takeover(context.Background(), "issue-1", "abandoned"); err != nil {
			t.Error(err)
		}
	}
	x.c.add(2 * time.Minute)
	x.e.ClaimChecks(context.Background()) // panicked: it.Foreign was nil
	it := x.e.St.Items["issue-1"]
	if it.Foreign != nil || it.Takeover != "other-inst" {
		t.Fatalf("the stale check result overrode the takeover: %+v", it)
	}
}

// P1-4: in-flight work (a reviewer) must not depend on how many finished
// items sort before it.
func TestReviewerNotBlockedByHistory(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Limits.MaxAgents = 1 })
	old := x.c.now().Add(-time.Hour)
	for i := 0; i < 600; i++ {
		id := fmt.Sprintf("issue-h%d", i)
		x.e.St.Items[id] = &state.Item{ID: id, Kind: state.KindIssue, Key: fmt.Sprintf("h%d", i), Phase: state.PhaseDone, Created: old, Updated: old}
	}
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.Worker == "" {
		t.Fatal("setup: no coder")
	}
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, it.Worker, EvPR, 10, "done")
	x.reconcile()
	if it.Reviewer == "" {
		t.Fatalf("reviewer blocked by max_agents after 600 finished items: %+v", it)
	}
}

// P2-5: state from an older sup has no ClaimSupersede; the first heartbeat
// must keep the Supersedes already in our claim comment.
func TestHeartbeatKeepsSupersedesFromOldState(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.e.login = "shaun"
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	dead := tracker.Claim{Instance: "dead-inst", Host: "mac-a", Team: "tm", Agent: "a", Role: "coder", Session: "s3", State: "active"}
	ct.add("issue", "1", "shaun", tracker.FormatClaim(dead))
	ours := x.e.claimWith(who{"tm-dev-1", "coder", "s-ours", "claude", "opus", ""}, "active", "", "dead-inst")
	ct.add("issue", "1", "shaun", tracker.FormatClaim(ours))
	mine := ct.comments["issue/1"][1].ID
	// what an older sup left in state.json: no ClaimSupersede, no ClaimModel
	x.e.St.Items["issue-1"] = &state.Item{ID: "issue-1", Kind: state.KindIssue, Key: "1", Phase: state.PhaseWorking,
		Created: x.c.now(), Updated: x.c.now(), ClaimComment: mine, ClaimAgent: "tm-dev-1", ClaimRole: "coder", ClaimSession: "s-ours"}
	x.c.add(11 * time.Minute)
	x.e.Heartbeats(context.Background())
	if ct.edits == 0 {
		t.Fatal("no heartbeat")
	}
	if o, _ := tracker.Owner(ct.claims("issue", "1"), tracker.WorkerRole); o.Instance != x.e.St.Instance {
		t.Fatalf("first heartbeat after upgrade revived the old claim: %+v", o)
	}
	if c := ct.claims("issue", "1")[1]; c.Model != "opus" {
		t.Fatalf("model from the existing comment lost: %+v", c)
	}
}

// P2-6: a transient lookup error must not drop a queued manual request.
func TestQueuedRequestSurvivesLookupError(t *testing.T) {
	x := newHarness(t, nil)
	x.e.Sample = func() (capacity.Sample, error) { // no room: the item stays queued
		return capacity.Sample{NCPU: 8, Load1: 8, LoadRatio: 1, MemTotalMB: 32000, MemAvailMB: 100, MemUsed: .99}, nil
	}
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.tr.hidden = map[string]bool{"1": true}
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "coder", Issue: "1"}); err != nil {
		t.Fatal(err)
	}
	x.tr.getErr = errors.New("HTTP 502")
	x.reconcile()
	if x.e.St.Items["issue-1"] == nil {
		t.Fatal("one 502 dropped a queued request")
	}
	x.tr.getErr = nil
	x.tr.issues["1"].State = "closed"
	x.reconcile()
	if x.e.St.Items["issue-1"] != nil {
		t.Fatal("closed issue still queued")
	}
}
