package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

func otherClaim(x *harness) string {
	return tracker.FormatClaim(tracker.Claim{Instance: "other", Host: "mac-b", Team: "tm", Agent: "tm-dev-9", Role: "coder",
		Session: "s9", State: "active", Status: "working", Beat: x.e.Now().UTC().Format(time.RFC3339)})
}

// theirPR: issue 1 is claimed by another sup under login, with PR 10 open.
func theirPR(x *harness, ct *claimTracker, login string) {
	openIssue(x, "1")
	x.tr.issues["1"].Assignees = []string{login}
	ct.add("issue", "1", login, otherClaim(x))
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", Author: login}
}

func wantUntouched(t *testing.T, x *harness, ct *claimTracker) {
	t.Helper()
	if len(x.h.startArgs) != 0 || len(ct.claims("pr", "10")) != 0 {
		t.Fatalf("worked on another sup's PR: started %v, PR claims %+v", x.h.startArgs, ct.claims("pr", "10"))
	}
	if q := msgsWith(x, state.MsgQuestion, ""); len(q) != 0 {
		t.Fatalf("asked about another sup's work: %s", q[0].Text)
	}
}

func TestOtherSupsPRIsLeftAlone(t *testing.T) {
	for _, external := range []bool{false, true} {
		for _, login := range []string{"shaun", "alice"} {
			x := newHarness(t, func(c *config.Config) { c.Policy.ReviewExternalPRs = external })
			ct := withClaims(x)
			theirPR(x, ct, login)
			for range 3 {
				x.reconcile()
				x.c.add(6 * time.Minute)
			}
			wantUntouched(t, x, ct)
			if it := x.e.St.Items["issue-1"]; login == "shaun" && (it == nil || it.Foreign == nil || it.PR != 0) {
				t.Fatalf("not left to the other sup: %+v", it)
			}
		}
	}
}

func TestOtherSupsPRIsAskedAboutOnceItsClaimEnds(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	theirPR(x, ct, "alice")
	x.reconcile()
	wantUntouched(t, x, ct)
	x.c.add(x.e.Cfg.Timing.HeartbeatTimeout.Duration + time.Minute)
	x.reconcile()
	x.reconcile()
	if q := msgsWith(x, state.MsgQuestion, "not managed by the supervisor"); len(q) != 1 {
		t.Fatalf("heartbeat stopped, want one question: %+v", q)
	}
}

// The claim lands after the reconcile looked: the check right before the start.
func TestReviewerNotStartedWhenClaimLandsLate(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	openIssue(x, "1")
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", Author: "shaun"}
	reads := 0
	ct.onComments = func(kind, key string) {
		if reads++; reads == 2 {
			ct.add("issue", "1", "shaun", otherClaim(x))
		}
	}
	x.reconcile()
	x.reconcile()
	wantUntouched(t, x, ct)
	if it := x.e.St.Items["issue-1"]; it.Foreign == nil || it.PR != 0 || it.Phase != state.PhaseQueued {
		t.Fatalf("not left to the other sup: %+v", it)
	}
}

func TestReviewerWaitsWhileClaimsCannotBeRead(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	openIssue(x, "1")
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", Author: "shaun"}
	ct.readErr = errors.New("tracker down")
	x.reconcile()
	wantUntouched(t, x, ct)
	ct.readErr = nil
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.Reviewer == "" {
		t.Fatalf("no reviewer once the claims can be read: %+v", it)
	}
	if o, _ := tracker.Owner(ct.claims("issue", "1"), tracker.WorkerRole); o.Instance != x.e.St.Instance {
		t.Fatalf("reviewing an issue we did not claim: %+v", o)
	}
}

func TestTakeoverOfAPRClaimsItsIssue(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	theirPR(x, ct, "shaun")
	x.reconcile()
	if _, err := x.e.Takeover(context.Background(), "issue-1", "abandoned"); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	reviewer := it.Reviewer
	if reviewer == "" || it.PR != 10 {
		t.Fatalf("PR not reviewed after the takeover: %+v", it)
	}
	for range 3 {
		x.c.add(11 * time.Minute)
		x.reconcile()
	}
	o, _ := tracker.Owner(ct.claims("issue", "1"), tracker.WorkerRole)
	if it.Reviewer != reviewer || it.Foreign != nil || o.Instance != x.e.St.Instance || x.e.Now().Sub(o.BeatAt) > time.Minute {
		t.Fatalf("takeover did not hold: owner %+v, item %+v", o, it)
	}
	if n := len(ct.claims("issue", "1")); n != 2 {
		t.Fatalf("%d claims on the issue, want theirs and ours", n)
	}
}

func TestPRClaimReleasedWhenReviewerLeaves(t *testing.T) {
	for _, why := range []string{"superseded", "merged"} {
		t.Run(why, func(t *testing.T) {
			x := newHarness(t, nil)
			ct := withClaims(x)
			it := toReview(t, x)
			x.reconcile()
			if cs := ct.claims("pr", "10"); len(cs) != 1 || cs[0].State != "active" {
				t.Fatalf("claim while the review runs: %+v", cs)
			}
			before := ct.claims("pr", "10")[0]
			ct.editErr = errors.New("tracker refuses")
			if why == "superseded" {
				c := strings.Replace(otherClaim(x), `"state":"active"`, `"state":"active","supersedes":"`+x.e.St.Instance+`"`, 1)
				ct.add("issue", "1", "shaun", c)
				x.c.add(6 * time.Minute)
				x.reconcile()
			} else {
				x.tr.prs[10].State = "merged"
				x.report(t, it.Reviewer, EvMerged, 10, "ok")
			}
			x.reconcile()
			if !x.e.St.PRClaims[10] {
				t.Fatal("failed release forgotten")
			}
			ct.editErr = nil
			x.reconcile()
			x.reconcile()
			cs := ct.claims("pr", "10")
			if len(cs) != 1 || cs[0].State != "released" || cs[0].CommentID != before.CommentID || cs[0].Session != before.Session {
				t.Fatalf("want the same comment, released: %+v", cs)
			}
			if len(x.e.St.PRClaims) != 0 {
				t.Fatalf("still settling: %v", x.e.St.PRClaims)
			}
		})
	}
}

func TestDependencyOnOtherSupsIssueWaits(t *testing.T) {
	for _, login := range []string{"shaun", "alice"} {
		x := newHarness(t, nil)
		ct := withClaims(x)
		dt := withDeps(x)
		x.e.Tracker = struct {
			*claimTracker
			tracker.DepReader
		}{ct, dt}
		theirPR(x, ct, login)
		openIssue(x, "2")
		dt.deps["2"] = []tracker.Dep{{Ref: "#1", Key: "1"}}
		for range 4 {
			x.reconcile()
			x.c.add(pendingGrace)
		}
		wantUntouched(t, x, ct)
		if o := unworked(x, "2"); o.Class != openDeps || o.Why != "waits for #1" {
			t.Fatalf("%s: sup status: %+v", login, o)
		}
		x.c.add(x.e.Cfg.Timing.HeartbeatTimeout.Duration)
		x.reconcile()
		if q := msgsWith(x, state.MsgQuestion, "waits for #1"); len(q) != 1 {
			t.Fatalf("%s: the other sup went silent, want one question: %+v", login, q)
		}
	}
}
