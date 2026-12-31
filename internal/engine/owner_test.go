package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	for _, external := range []bool{false, true} {
		x := newHarness(t, func(c *config.Config) { c.Policy.ReviewExternalPRs = external })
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
		if len(x.h.startArgs) != 0 {
			t.Fatalf("reviewed without asking: %v", x.h.startArgs)
		}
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
	for range claimReadTries + 1 {
		x.reconcile()
		if len(x.h.startArgs) != 0 || len(ct.claims("pr", "10")) != 0 {
			t.Fatalf("started %v", x.h.startArgs)
		}
		if it := x.e.St.Items["issue-1"]; it.PR != 0 || it.Phase != state.PhaseQueued {
			t.Fatalf("adopted before its claims were read: %+v", it)
		}
	}
	q := msgsWith(x, state.MsgQuestion, "cannot be read")
	if len(q) != 1 || !q[0].Closed.IsZero() {
		t.Fatalf("want one open question about the unreadable claims: %+v", q)
	}
	ct.readErr = nil
	x.c.add(6 * time.Minute)
	x.reconcile()
	if q[0].Closed.IsZero() {
		t.Fatal("question still open though the claims can be read")
	}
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
			if len(x.e.St.PRClaims) != 1 {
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

type depClaims struct {
	*claimTracker
	tracker.DepReader
}

// Issue 1 was read as unclaimed for a dependency; then another sup claims it
// and opens its PR: the old reading does not count.
func TestNewPRReadsTheClaimsAgain(t *testing.T) {
	for _, external := range []bool{false, true} {
		x := newHarness(t, func(c *config.Config) { c.Policy.ReviewExternalPRs = external })
		ct, dt := withClaims(x), withDeps(x)
		x.e.Tracker = depClaims{ct, dt}
		openIssue(x, "1")
		x.tr.issues["1"].Assignees = []string{"alice"}
		openIssue(x, "2")
		dt.deps["2"] = []tracker.Dep{{Ref: "#1", Key: "1"}}
		x.reconcile()
		x.reconcile()
		if who, _ := x.e.ownerOf("1"); who != ownerNone {
			t.Fatalf("setup: %v", who)
		}
		theirPR(x, ct, "alice")
		ct.readErr = errors.New("tracker down")
		x.reconcile() // the old reading does not stand in for one that failed
		wantUntouched(t, x, ct)
		if x.e.St.Items["pr-10"] != nil {
			t.Fatal("taken as external on a reading from before the PR")
		}
		ct.readErr = nil
		x.reconcile()
		wantUntouched(t, x, ct)
		if who, _ := x.e.ownerOf("1"); who != ownerOther {
			t.Fatal("the new PR did not have the claims read again")
		}
	}
}

func TestTwoPRsOfOneBranchAreBothAskedAbout(t *testing.T) {
	x := newHarness(t, nil)
	withClaims(x)
	openIssue(x, "1")
	x.tr.issues["1"].Assignees = []string{"alice"}
	for _, n := range []int{10, 11} {
		x.tr.prs[n] = &tracker.PR{Number: n, State: "open", HeadRef: "sup/issue-1", Author: "alice"}
	}
	x.reconcile()
	x.reconcile()
	if q := msgsWith(x, state.MsgQuestion, "not managed by the supervisor"); len(q) != 2 {
		t.Fatalf("%d questions, want one for each PR", len(q))
	}
}

// An external PR on the branch of an issue nobody had claimed; then another
// sup claims it. ours: whether we have an item for the issue too.
func TestExternalPRIsLeftOnceItsIssueIsClaimed(t *testing.T) {
	for _, ours := range []bool{false, true} {
		for _, during := range []bool{false, true} {
			t.Run(fmt.Sprintf("ours=%v during=%v", ours, during), func(t *testing.T) {
				x := newHarness(t, func(c *config.Config) { c.Policy.ReviewExternalPRs, c.Policy.AutoDispatch = true, false })
				ct := withClaims(x)
				admit := during
				x.e.Admit = func() (bool, string, error) { return admit, "no capacity", nil }
				openIssue(x, "1")
				if !ours {
					x.tr.issues["1"].Assignees = []string{"alice"}
				}
				x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", Author: "alice"}
				x.reconcile()
				if it := x.e.St.Items["pr-10"]; it == nil || (it.Reviewer != "") != during || (x.e.St.Items["issue-1"] != nil) != ours {
					t.Fatalf("setup: %+v", x.e.St.Items)
				}
				ct.add("issue", "1", "shaun", otherClaim(x))
				admit = true
				if !during { // not due to be read again: the check right before the start
					x.reconcile()
					wantUntouched(t, x, ct)
				}
				x.c.add(6 * time.Minute)
				for range 3 {
					x.reconcile()
				}
				if len(x.e.St.Agents) != 0 || x.e.St.Items["pr-10"] != nil {
					t.Fatalf("still ours to review: agents %v", x.e.St.Agents)
				}
				if ours && x.e.St.Items["issue-1"].Foreign == nil {
					t.Fatal("the issue is not left to the other sup")
				}
				if cs := ct.claims("pr", "10"); during && (len(cs) != 1 || cs[0].State != "released") {
					t.Fatalf("PR claim: %+v", cs)
				}
			})
		}
	}
}

// The issue becomes ours to dispatch while its PR is reviewed as external:
// the reviewer is not handed over to an issue another sup claimed.
func TestExternalReviewNotHandedToAClaimedIssue(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.ReviewExternalPRs = true })
	ct := withClaims(x)
	openIssue(x, "1", "backlog")
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", Author: "shaun"}
	x.reconcile()
	if it := x.e.St.Items["pr-10"]; it == nil || it.Reviewer == "" {
		t.Fatalf("setup: %+v", it)
	}
	ct.add("issue", "1", "shaun", otherClaim(x))
	x.tr.issues["1"].Labels = nil
	x.c.add(6 * time.Minute)
	x.reconcile()
	if it := x.e.St.Items["issue-1"]; it == nil || it.Foreign == nil || len(x.e.St.Agents) != 0 {
		t.Fatalf("issue %+v, agents %v", it, x.e.St.Agents)
	}
}

// Issues whose claims never arrive in time do not starve the others.
func TestSlowClaimsDoNotStarveOthers(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	oldRead, oldBudget := claimReadLimit, trackerBudget
	claimReadLimit, trackerBudget = 20*time.Millisecond, 30*time.Millisecond
	defer func() { claimReadLimit, trackerBudget = oldRead, oldBudget }()
	x.e.login = "shaun"
	slow := map[string]bool{"1": true, "2": true}
	x.e.Tracker = &slowClaims{claimTracker: ct, slow: slow}
	var prs []tracker.PR
	for i, key := range []string{"1", "2", "3", "4"} {
		openIssue(x, key)
		prs = append(prs, tracker.PR{Number: 10 + i, State: "open", HeadRef: "sup/issue-" + key, Author: "shaun"})
	}
	for range claimReadTries - 1 { // before the slow ones are tried less often
		x.e.readOwners(context.Background(), prs)
	}
	if who, _ := x.e.ownerOf("4"); who != ownerNone {
		t.Fatalf("the quick one was never read: %v", who)
	}
}

type slowClaims struct {
	*claimTracker
	slow map[string]bool
}

func (s *slowClaims) Comments(ctx context.Context, kind, key string) ([]tracker.Comment, error) {
	if s.slow[key] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.claimTracker.Comments(ctx, kind, key)
}

func TestOlderClaimReadDoesNotOverwrite(t *testing.T) {
	x := newHarness(t, nil)
	withClaims(x)
	x.e.login = "shaun"
	us := []tracker.Claim{{Instance: x.e.St.Instance, Role: "coder", State: "active", CommentID: 2}}
	other := []tracker.Claim{{Instance: "other", Role: "coder", State: "active", CommentID: 1}}
	first, gen := x.e.startOwnerRead("1")
	second, _ := x.e.startOwnerRead("1")
	x.e.recordOwner("1", second, gen, us, nil)
	x.e.recordOwner("1", first, gen, other, nil)
	if who, _ := x.e.ownerOf("1"); who != ownerUs {
		t.Fatalf("a read from before our claim won: %v", who)
	}
}

func TestOfflineDuringPRClaimSettling(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.e.St.PRClaims = map[string]state.PRClaim{"tm-rev-7": {PR: 10, Session: "s7", At: x.e.Now().Add(-time.Hour)}}
	ct.onComments = func(string, string) { x.e.GoOffline() }
	x.e.settlePRClaims(context.Background())
	if len(x.e.St.PRClaims) != 1 {
		t.Fatal("dropped on a read that ended offline")
	}
}

func TestReviewerStartedByHandStays(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	theirPR(x, ct, "alice")
	x.reconcile()
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "reviewer", PR: 10}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		x.reconcile()
		x.c.add(6 * time.Minute)
	}
	if it := x.e.St.Items["pr-10"]; it == nil || it.Reviewer == "" {
		t.Fatalf("the reviewer asked for by hand is gone: %+v", it)
	}
}

// The reviewer is released while its PR claim is still on the way.
func TestPRClaimLandingAfterReleaseIsReleased(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, "tm-dev-1", EvPR, 10, "")
	posting, land := make(chan struct{}), make(chan struct{})
	ct.beforeComment = func(kind, _, _ string) {
		if kind == "pr" {
			ct.beforeComment = nil
			close(posting)
			<-land
		}
	}
	ctx := context.Background()
	x.e.Reconcile(ctx)
	<-posting
	x.e.mu.Lock()
	it := x.e.St.Items["issue-1"]
	it.Held = true
	x.e.release(ctx, x.e.St.Agents[it.Reviewer], "test")
	x.e.mu.Unlock()
	x.c.add(prClaimLanding + time.Minute)
	x.e.Reconcile(ctx)
	if len(x.e.St.PRClaims) != 1 {
		t.Fatal("forgot a claim that is still being posted")
	}
	close(land)
	x.e.Wait()
	x.reconcile()
	x.reconcile()
	if cs := ct.claims("pr", "10"); len(cs) != 1 || cs[0].State != "released" || len(x.e.St.PRClaims) != 0 {
		t.Fatalf("claims %+v, to settle %v", cs, x.e.St.PRClaims)
	}
}

// Recorded by a process that ended before it saw the comment.
func TestPRClaimLandingAfterRestartIsReleased(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.e.St.PRClaims = map[string]state.PRClaim{"tm-rev-7": {PR: 10, Session: "s7", At: x.e.Now()}}
	x.reconcile()
	ct.add("pr", "10", "shaun", tracker.FormatClaim(tracker.Claim{Instance: x.e.St.Instance, Role: "reviewer", Session: "s7", State: "active"}))
	x.reconcile()
	if cs := ct.claims("pr", "10"); cs[0].State != "released" {
		t.Fatalf("late claim not released: %+v", cs)
	}
	x.e.St.PRClaims = map[string]state.PRClaim{"tm-rev-8": {PR: 11, Session: "never posted", At: x.e.Now()}}
	x.c.add(prClaimLanding + time.Minute)
	x.reconcile()
	if len(x.e.St.PRClaims) != 0 {
		t.Fatal("a claim that never landed is looked for forever")
	}
}

func TestOnlyTheReviewersOwnClaimIsEdited(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	it := toReview(t, x)
	session := x.e.St.Agents[it.Reviewer].Session
	claim := ct.comments["pr/10"][0].Body
	const note = "\n\nReviewed by hand too: looks fine."
	ct.comments["pr/10"][0].Body = strings.ReplaceAll(claim, "\n", "\r\n") + note
	old := tracker.FormatClaim(tracker.Claim{Instance: x.e.St.Instance, Role: "reviewer", Session: "earlier", State: "active"})
	quote := "Why is this still active?\n\n" + claim
	ours := ct.comments["pr/10"][0]
	ct.comments["pr/10"] = nil
	ct.add("pr", "10", "shaun", old)
	ct.add("pr", "10", "shaun", quote)
	ct.comments["pr/10"] = append(ct.comments["pr/10"], ours)
	x.tr.prs[10].State = "merged"
	x.report(t, it.Reviewer, EvMerged, 10, "ok")
	x.reconcile()
	x.reconcile()
	cs := ct.comments["pr/10"]
	if c := tracker.ParseClaims(cs[2:]); c[0].State != "released" || c[0].Session != session || !strings.HasSuffix(cs[2].Body, note) {
		t.Errorf("our claim: %q", cs[2].Body)
	}
	if cs[0].Body != old || cs[1].Body != quote {
		t.Errorf("edited comments that are not this review's claim:\n%q\n%q", cs[0].Body, cs[1].Body)
	}
	if len(x.e.St.PRClaims) != 0 {
		t.Errorf("still settling: %v", x.e.St.PRClaims)
	}
}

func TestOfflineStopsReadingClaims(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.e.login = "shaun"
	var prs []tracker.PR
	for i, key := range []string{"1", "2", "3"} {
		openIssue(x, key)
		prs = append(prs, tracker.PR{Number: 10 + i, State: "open", HeadRef: "sup/issue-" + key, Author: "shaun"})
	}
	ct.onComments = func(string, string) {
		x.e.mu.Lock()
		x.e.St.Offline = true
		x.e.offlineGen++
		x.e.mu.Unlock()
	}
	x.e.readOwners(context.Background(), prs)
	if who, _ := x.e.ownerOf("1"); ct.reads != 1 || who != ownerUnknown {
		t.Fatalf("%d reads after going offline, kept %v", ct.reads, who)
	}
}

// The tracker can be slow: `sup status` must not wait for it.
func TestSettlingPRClaimsDoesNotHoldTheLock(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.e.St.PRClaims = map[string]state.PRClaim{"tm-rev-7": {PR: 10, Session: "s7", At: x.e.Now()}}
	free := false
	ct.onComments = func(kind, _ string) {
		if kind == "pr" && x.e.mu.TryLock() {
			free = true
			x.e.mu.Unlock()
		}
	}
	x.e.settlePRClaims(context.Background())
	if !free {
		t.Fatal("the engine is locked while the tracker is read")
	}
}

// Sup goes offline while the claims are being read: what comes back does not
// count, not even for the check that asked.
func TestOfflineDuringClaimCheckKeepsTheWorker(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	openIssue(x, "1")
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	worker := it.Worker
	if worker == "" {
		t.Fatal("setup: no worker")
	}
	ct.add("issue", "1", "shaun", strings.Replace(otherClaim(x), `"state":"active"`, `"state":"active","supersedes":"`+x.e.St.Instance+`"`, 1))
	x.c.add(6 * time.Minute)
	x.e.St.OwnerWait = map[string]bool{"issue-1": true}
	ct.onComments = func(string, string) { x.e.GoOffline() }
	x.e.claimChecks(context.Background())
	if it.Worker != worker || x.e.St.Agents[worker] == nil || it.Foreign != nil || !x.e.St.OwnerWait["issue-1"] {
		t.Fatalf("acted on a read that ended offline: %+v", it)
	}
}

// While claimChecks still reads other issues, a later read of the first one
// finishes: the check goes by that one.
func TestClaimCheckUsesTheLatestRead(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	openIssue(x, "1")
	openIssue(x, "2")
	x.reconcile()
	one := x.e.St.Items["issue-1"]
	worker := one.Worker
	ours := ct.comments["issue/1"]
	ct.comments["issue/1"] = nil
	ct.add("issue", "1", "shaun", otherClaim(x))
	x.c.add(6 * time.Minute)
	ct.onComments = func(_, key string) {
		if key == "2" {
			ct.onComments = nil
			ct.comments["issue/1"] = ours
			if _, _, err := x.e.issueClaims(context.Background(), ct, "1"); err != nil {
				t.Error(err)
			}
		}
	}
	x.e.claimChecks(context.Background())
	if one.Worker != worker || one.Foreign != nil {
		t.Fatalf("acted on an outdated read: %+v", one)
	}
}

// The claims could be read when the PR was linked, and no more when its
// reviewer is to start.
func TestLinkedPRWhoseClaimsStopBeingReadable(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, "tm-dev-1", EvPR, 10, "")
	ct.readErr = errors.New("comments: 500")
	for range claimReadTries {
		x.reconcile()
	}
	reads := ct.reads
	for range 5 {
		x.reconcile()
	}
	if ct.reads != reads {
		t.Fatalf("tried on every pass: %d more reads", ct.reads-reads)
	}
	q := msgsWith(x, state.MsgQuestion, "cannot be read")
	if len(q) != 1 || !q[0].Closed.IsZero() {
		t.Fatalf("want one open question: %+v", q)
	}
	ct.readErr = nil
	x.c.add(6 * time.Minute)
	x.reconcile()
	x.reconcile()
	if x.e.St.Items["issue-1"].Reviewer == "" || q[0].Closed.IsZero() {
		t.Fatalf("not resumed: %+v, question %+v", x.e.St.Items["issue-1"], q[0])
	}
}

func TestUnreadableQuestionClosesAfterRestart(t *testing.T) {
	for _, end := range []string{"readable", "PR closed"} {
		x := newHarness(t, nil)
		ct := withClaims(x)
		theirPR(x, ct, "alice")
		ct.readErr = errors.New("tracker down")
		for range claimReadTries {
			x.reconcile()
		}
		saved, err := json.Marshal(x.e.St)
		if err != nil {
			t.Fatal(err)
		}
		x.e.St.UnreadableMsgs, x.e.owners = nil, nil // only what was saved survives
		var kept struct {
			UnreadableMsgs map[string]state.UnreadableMsg `json:"unreadable_msgs"`
		}
		if err := json.Unmarshal(saved, &kept); err != nil {
			t.Fatal(err)
		}
		x.e.St.UnreadableMsgs = kept.UnreadableMsgs
		if end == "readable" {
			ct.readErr = nil
		} else {
			x.tr.prs[10].State = "closed"
		}
		x.reconcile()
		q := msgsWith(x, state.MsgQuestion, "cannot be read")
		if len(q) != 1 || q[0].Closed.IsZero() {
			t.Fatalf("%s: want the one question closed: %+v", end, q)
		}
	}
}

func externalInReview(t *testing.T) (*harness, *claimTracker, string) {
	t.Helper()
	x := newHarness(t, func(c *config.Config) { c.Policy.ReviewExternalPRs = true })
	ct := withClaims(x)
	openIssue(x, "1", "backlog")
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", Author: "shaun"}
	x.reconcile()
	it := x.e.St.Items["pr-10"]
	if it == nil || it.Reviewer == "" {
		t.Fatalf("setup: %+v", it)
	}
	return x, ct, it.Reviewer
}

func TestOnlineChecksExternalReviews(t *testing.T) {
	for _, state := range []string{"claimed", "unreadable"} {
		x, ct, reviewer := externalInReview(t)
		x.h.setStatus(reviewer, "idle")
		x.poll()
		prompts := x.h.promptCount(reviewer)
		x.e.GoOffline()
		if state == "claimed" {
			ct.add("issue", "1", "shaun", otherClaim(x))
		} else {
			ct.readErr = errors.New("comments: 500")
		}
		x.c.add(time.Minute) // shorter than owner_check
		if _, err := x.e.GoOnline(context.Background(), false); err != nil {
			t.Fatal(err)
		}
		if x.h.promptCount(reviewer) != prompts {
			t.Fatalf("%s: told to go on: %s", state, x.h.lastPrompt(reviewer))
		}
		if gone := x.e.St.Agents[reviewer] == nil; gone != (state == "claimed") {
			t.Fatalf("%s: reviewer released: %v", state, gone)
		}
		if state == "unreadable" && !x.e.St.OwnerWait["pr-10"] {
			t.Fatal("not held while its owner is unknown")
		}
	}
}

// An external item from a version that did not note the issue.
func TestExternalItemFromOlderVersion(t *testing.T) {
	x, ct, reviewer := externalInReview(t)
	x.e.St.Items["pr-10"].ForIssue = ""
	x.e.owners = nil
	ct.add("issue", "1", "shaun", otherClaim(x))
	x.tr.issues["1"].Labels = nil
	x.e.Reconcile(context.Background())
	x.e.Wait()
	if it := x.e.St.Items["issue-1"]; it == nil || it.Foreign == nil || it.Reviewer != "" || x.e.St.Agents[reviewer] != nil {
		t.Fatalf("issue %+v, agents %v", it, x.e.St.Agents)
	}
}

// Going offline ends the whole batch, not only the read it interrupts.
func TestOfflineEndsTheClaimCheckBatch(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	openIssue(x, "1")
	openIssue(x, "2")
	x.reconcile()
	x.c.add(6 * time.Minute)
	reads := 0
	ct.onComments = func(string, string) {
		if reads++; reads == 1 {
			x.e.GoOffline()
		}
	}
	x.e.claimChecks(context.Background())
	if _, _, err := x.e.issueClaims(context.Background(), ct, "2"); !errors.Is(err, errSpawnCancelled) || reads != 1 {
		t.Fatalf("%d reads though offline, err %v", reads, err)
	}
}

func TestOfflineWhileConfirmingAClaimWritesNothing(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	openIssue(x, "1")
	posted, reads := false, 0
	ct.afterComment = func(string, string) { posted = true }
	ct.onComments = func(string, string) {
		if posted {
			if reads++; reads == 1 {
				x.e.GoOffline()
				ct.mu.Lock()
				ct.comments["issue/1"] = append([]tracker.Comment{{ID: 0, Author: "shaun", Body: otherClaim(x)}}, ct.comments["issue/1"]...)
				ct.mu.Unlock()
			}
		}
	}
	x.e.Reconcile(context.Background())
	x.e.Wait()
	ct.onComments = nil
	if cs := ct.claims("issue", "1"); reads != 1 || len(cs) != 2 {
		t.Fatalf("%d reads and claims %+v after going offline", reads, cs)
	}
	if _, ok := x.e.St.ClaimSettle["1"]; !ok || len(x.e.St.Agents) != 0 {
		t.Fatalf("claim not kept to settle, or an agent started: %v", x.e.St.Agents)
	}
}

// Back online with the claims unreadable, the issue becomes ours to dispatch:
// the unconfirmed review is not handed over to it.
func TestUnconfirmedExternalReviewIsNotHandedOver(t *testing.T) {
	x, ct, reviewer := externalInReview(t)
	x.e.GoOffline()
	ct.readErr = errors.New("comments: 500")
	x.c.add(time.Minute)
	if _, err := x.e.GoOnline(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	x.tr.issues["1"].Labels = nil
	for range 2 {
		x.e.Reconcile(context.Background())
		x.e.Wait()
		a := x.e.St.Agents[reviewer]
		if a == nil || a.ItemID != "pr-10" || !x.e.St.OwnerWait["pr-10"] || len(x.e.St.Agents) != 1 {
			t.Fatalf("reviewer %+v, waits %v, agents %v", a, x.e.St.OwnerWait, x.e.St.Agents)
		}
	}
	ct.readErr = nil
	x.c.add(6 * time.Minute)
	x.reconcile()
	x.reconcile()
	if it := x.e.St.Items["issue-1"]; it == nil || it.Reviewer != reviewer || len(x.e.St.OwnerWait) != 0 {
		t.Fatalf("not handed over once confirmed: %+v, waits %v", it, x.e.St.OwnerWait)
	}
}

func TestUnreadableQuestionFollowsItsPR(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.AutoDispatch = false })
	ct := withClaims(x)
	openIssue(x, "1")
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", Author: "shaun"}
	ct.readErr = errors.New("tracker down")
	for range claimReadTries {
		x.reconcile()
	}
	x.tr.prs[10].State = "closed"
	x.reconcile()
	q := msgsWith(x, state.MsgQuestion, "cannot be read")
	if len(q) != 1 || q[0].Closed.IsZero() || x.e.St.Items["issue-1"] == nil {
		t.Fatalf("PR closed, question: %+v", q)
	}
	x.tr.prs[11] = &tracker.PR{Number: 11, State: "open", HeadRef: "sup/issue-1", Author: "shaun"}
	x.reconcile()
	if q = msgsWith(x, state.MsgQuestion, "PR #11"); len(q) != 1 || !q[0].Closed.IsZero() {
		t.Fatalf("the next PR is not asked about: %+v", q)
	}
}

// State saved offline by a version that did not note the issue.
func TestOnlineWithExternalItemFromOlderVersion(t *testing.T) {
	for _, tc := range []struct {
		name         string
		hidden, fail bool
		state        string // of the PR once sup is online
		branch       string
		kept         bool // the review goes on
	}{
		{name: "claimed", state: "open", branch: "sup/issue-1"},
		{name: "claimed, past the list limit", hidden: true, state: "open", branch: "sup/issue-1"},
		{name: "claimed, looked up later", fail: true, state: "open", branch: "sup/issue-1"},
		{name: "closed", state: "closed", branch: "sup/issue-1"},
		{name: "merged", state: "merged", branch: "sup/issue-1"},
		{name: "closed before it could be looked up", fail: true, state: "closed", branch: "sup/issue-1"},
		{name: "merged before it could be looked up", fail: true, state: "merged", branch: "sup/issue-1"},
		{name: "names no issue", state: "open", branch: "feature", kept: true},
		{name: "names no issue, looked up later", fail: true, hidden: true, state: "open", branch: "feature", kept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x, ct, reviewer := externalInReview(t)
			x.h.setStatus(reviewer, "idle")
			x.poll()
			prompts := x.h.promptCount(reviewer)
			x.e.GoOffline()
			x.e.St.Items["pr-10"].ForIssue, x.e.owners = "", nil
			ct.add("issue", "1", "shaun", otherClaim(x))
			x.tr.prs[10].HeadRef = tc.branch
			x.tr.prHidden = map[int]bool{10: tc.hidden}
			if tc.fail {
				x.tr.prErr = map[int]error{10: errors.New("PR: 500")}
			} else {
				x.tr.prs[10].State = tc.state
			}
			x.c.add(time.Minute)
			if _, err := x.e.GoOnline(context.Background(), false); err != nil {
				t.Fatal(err)
			}
			if told := x.h.promptCount(reviewer) != prompts; told != (tc.kept && !tc.fail) {
				t.Fatalf("told to go on: %v", told)
			}
			x.tr.prErr, x.tr.prs[10].State = nil, tc.state
			for range 2 {
				x.reconcile()
				x.c.add(mergeReportWait + time.Minute)
			}
			x.reconcile()
			if kept := x.e.St.Agents[reviewer] != nil; kept != tc.kept || len(x.e.St.OwnerWait) != 0 {
				t.Fatalf("reviewer kept: %v, waits %v", kept, x.e.St.OwnerWait)
			}
			if !tc.kept {
				x.reconcile()
				x.reconcile()
				if cs := ct.claims("pr", "10"); cs[0].State != "released" {
					t.Fatalf("PR claim: %+v", cs)
				}
			}
		})
	}
}

func TestUnreadableQuestionStaysWhileThePRIsOnlyUnlisted(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	theirPR(x, ct, "alice")
	ct.readErr = errors.New("tracker down")
	for range claimReadTries {
		x.reconcile()
	}
	x.tr.prHidden = map[int]bool{10: true}
	x.reconcile()
	x.tr.prHidden = nil
	x.reconcile()
	if q := msgsWith(x, state.MsgQuestion, "cannot be read"); len(q) != 1 || !q[0].Closed.IsZero() {
		t.Fatalf("want the one question, still open: %+v", q)
	}
}

func TestClaimConfirmationEndsAcrossAnOutage(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	openIssue(x, "1")
	old := claimRetryDelay
	claimRetryDelay = 0
	defer func() { claimRetryDelay = old }()
	reads := 0
	ct.afterComment = func(string, string) {
		ct.onComments = func(string, string) {
			if reads++; reads == 1 {
				ct.readErr = errors.New("comments: 500")
				x.e.mu.Lock()
				x.e.offlineGen++ // offline and online again
				x.e.mu.Unlock()
			}
		}
	}
	x.e.Reconcile(context.Background())
	x.e.Wait()
	if reads != 1 || len(x.e.St.Agents) != 0 {
		t.Fatalf("%d reads, agents %v", reads, x.e.St.Agents)
	}
}

func TestExternalPROnAnyOtherBranchIsReviewed(t *testing.T) {
	for _, branch := range []string{"feature", "sup/adhoc-1", "sup/issue-"} {
		x := newHarness(t, func(c *config.Config) { c.Policy.ReviewExternalPRs = true })
		withClaims(x)
		x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: branch, Author: "alice"}
		x.reconcile()
		if it := x.e.St.Items["pr-10"]; it == nil || it.Reviewer == "" || it.ForIssue != "" {
			t.Fatalf("%s: %+v", branch, it)
		}
	}
}

func TestOutageBetweenConfirmationReadsEndsTheClaim(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	openIssue(x, "1")
	old := claimRetryDelay
	claimRetryDelay = 100 * time.Millisecond
	defer func() { claimRetryDelay = old }()
	reads := 0
	ct.afterComment = func(string, string) {
		ct.readErr = errors.New("comments: 500")
		ct.onComments = func(string, string) {
			if reads++; reads == 1 {
				go func() { // offline and online again during the wait
					for failed := false; !failed; time.Sleep(time.Millisecond) {
						x.e.mu.Lock()
						failed = x.e.owners["1"].fails > 0
						x.e.mu.Unlock()
					}
					time.Sleep(20 * time.Millisecond) // past the check after the read
					x.e.mu.Lock()
					x.e.offlineGen++
					x.e.mu.Unlock()
				}()
			}
		}
	}
	x.e.Reconcile(context.Background())
	x.e.Wait()
	if reads != 1 {
		t.Fatalf("%d reads: read again after the outage", reads)
	}
}

// Our issue waits for its PR's claims; then the PR drops off the list.
func TestUnlistedPRStillKeepsTheCoderAway(t *testing.T) {
	for _, tries := range []int{1, claimReadTries} { // before and after the question
		for _, lookup := range []error{nil, errors.New("PR: 500")} {
			x := newHarness(t, nil)
			ct := withClaims(x)
			openIssue(x, "1")
			x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", Author: "shaun"}
			ct.readErr = errors.New("comments: 500")
			for range tries {
				x.reconcile()
			}
			x.tr.prHidden, x.tr.prErr = map[int]bool{10: true}, map[int]error{10: lookup}
			restart(t, x)
			for range 3 {
				x.reconcile()
			}
			if len(x.h.startArgs) != 0 {
				t.Fatalf("tries %d, lookup %v: started %v", tries, lookup, x.h.startArgs)
			}
			ct.readErr, x.tr.prErr = nil, nil
			x.c.add(6 * time.Minute)
			x.reconcile()
			x.reconcile()
			it := x.e.St.Items["issue-1"]
			if it.PR != 10 || it.Reviewer == "" || it.Worker != "" || len(x.e.St.UnreadableMsgs) != 0 {
				t.Fatalf("PR not taken up once the claims can be read: %+v", it)
			}
		}
	}
}

func TestHeldExternalReviewEndsWithItsPR(t *testing.T) {
	for _, end := range []string{"closed", "merged"} {
		x, ct, reviewer := externalInReview(t)
		x.e.GoOffline()
		ct.onComments = func(kind, _ string) {
			ct.mu.Lock()
			defer ct.mu.Unlock()
			ct.readErr = nil
			if kind == "issue" { // for good: the issue is gone
				ct.readErr = errors.New("issue: 404")
			}
		}
		if _, err := x.e.GoOnline(context.Background(), false); err != nil {
			t.Fatal(err)
		}
		if !x.e.St.OwnerWait["pr-10"] {
			t.Fatal("setup: not held")
		}
		x.tr.prs[10].State = end
		for range 3 {
			x.reconcile()
			x.c.add(mergeReportWait + time.Minute)
		}
		x.reconcile()
		x.reconcile()
		if x.e.St.Agents[reviewer] != nil || len(x.e.St.OwnerWait) != 0 {
			t.Fatalf("%s: agents %v, waits %v", end, x.e.St.Agents, x.e.St.OwnerWait)
		}
		if cs := tracker.ParseClaims(ct.comments["pr/10"]); cs[0].State != "released" {
			t.Fatalf("%s: PR claim: %+v", end, cs)
		}
	}
}

type slowPRs struct {
	*claimTracker
	slow  map[int]bool
	calls []int
	onGet func()
}

func (s *slowPRs) GetPR(ctx context.Context, n int) (tracker.PR, error) {
	s.calls = append(s.calls, n)
	if s.onGet != nil {
		s.onGet()
	}
	if s.slow[n] {
		<-ctx.Done()
		return tracker.PR{}, ctx.Err()
	}
	return tracker.PR{Number: n, State: "open"}, nil
}

func TestPRLookupsTakeTurnsAndStopOffline(t *testing.T) {
	x := newHarness(t, nil)
	st := &slowPRs{claimTracker: withClaims(x), slow: map[int]bool{10: true, 11: true}}
	x.e.Tracker = st
	oldRead, oldBudget := claimReadLimit, trackerBudget
	claimReadLimit, trackerBudget = 20*time.Millisecond, 30*time.Millisecond
	defer func() { claimReadLimit, trackerBudget = oldRead, oldBudget }()
	got := false
	for range 2 {
		_, ok := x.e.lookUpPRs(context.Background(), []int{10, 11, 12}, 0)[12]
		got = got || ok
	}
	if !got {
		t.Fatalf("the quick PR never had its turn: %v", st.calls)
	}
	st.slow, st.calls, st.onGet = nil, nil, func() { x.e.GoOffline() }
	x.e.lookUpPRs(context.Background(), []int{10, 11, 12}, 0)
	if len(st.calls) != 1 {
		t.Fatalf("went on offline: %v", st.calls)
	}
}

// restart leaves the engine only what its state file holds.
func restart(t *testing.T, x *harness) {
	t.Helper()
	saved, err := json.Marshal(x.e.St)
	if err != nil {
		t.Fatal(err)
	}
	var kept struct {
		AdoptWait      map[string]int                 `json:"adopt_wait"`
		UnreadableMsgs map[string]state.UnreadableMsg `json:"unreadable_msgs"`
	}
	if err := json.Unmarshal(saved, &kept); err != nil {
		t.Fatal(err)
	}
	x.e.St.AdoptWait, x.e.St.UnreadableMsgs = kept.AdoptWait, kept.UnreadableMsgs
	x.e.owners, x.e.prTried = nil, nil
}

// The issue becomes ours to dispatch in the pass in which the PR we review as
// external drops off the list.
func TestUnlistedExternalReviewKeepsTheCoderAway(t *testing.T) {
	for _, held := range []bool{false, true} {
		for _, lookup := range []error{nil, errors.New("PR: 500")} {
			x, ct, reviewer := externalInReview(t)
			if held {
				x.e.GoOffline()
				ct.readErr = errors.New("comments: 500")
				if _, err := x.e.GoOnline(context.Background(), false); err != nil {
					t.Fatal(err)
				}
			}
			x.tr.issues["1"].Labels = nil
			x.tr.prHidden, x.tr.prErr = map[int]bool{10: true}, map[int]error{10: lookup}
			for range 3 {
				x.e.Reconcile(context.Background())
				x.e.Wait()
			}
			if len(x.e.St.Agents) != 1 || x.e.St.Agents[reviewer] == nil {
				t.Fatalf("held %v, lookup %v: agents %v", held, lookup, x.e.St.Agents)
			}
			ct.readErr, x.tr.prErr = nil, nil
			x.c.add(6 * time.Minute)
			x.reconcile()
			x.reconcile()
			if it := x.e.St.Items["issue-1"]; it == nil || it.Reviewer != reviewer || it.PR != 10 {
				t.Fatalf("held %v, lookup %v: review not handed over: %+v", held, lookup, it)
			}
		}
	}
}

// Sup goes offline and online again while a pass looks up a PR: the pass acts
// on nothing it read, and another one follows.
func TestPassAcrossAnOutageIsDropped(t *testing.T) {
	x, _, reviewer := externalInReview(t)
	x.e.St.OwnerWait = map[string]bool{"pr-10": true}
	st := &endedPR{claimTracker: x.e.Tracker.(*claimTracker)}
	st.onGet = func() {
		x.e.mu.Lock()
		x.e.offlineGen++
		x.e.mu.Unlock()
	}
	x.tr.prHidden = map[int]bool{10: true}
	x.e.Tracker = st
	select {
	case <-x.e.kick:
	default:
	}
	x.e.Reconcile(context.Background())
	if !x.e.St.OwnerWait["pr-10"] || x.e.St.Agents[reviewer] == nil || x.e.St.Items["pr-10"] == nil {
		t.Fatalf("acted on a pass from before the outage: %v", x.e.St.OwnerWait)
	}
	select {
	case <-x.e.kick:
	default:
		t.Fatal("no pass follows")
	}
}

type endedPR struct {
	*claimTracker
	onGet func()
	calls int
	err   error
}

func (s *endedPR) GetPR(context.Context, int) (tracker.PR, error) {
	s.calls++
	if s.onGet != nil {
		s.onGet()
	}
	return tracker.PR{Number: 10, State: "closed"}, s.err
}

// A PR that cannot be looked up is not tried a second time under the lock.
func TestUnknownPRIsLookedUpOncePerPass(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.ReviewExternalPRs = true })
	ct := withClaims(x)
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "feature", Author: "alice"}
	x.reconcile()
	st := &endedPR{claimTracker: ct, err: errors.New("PR: 500")}
	x.tr.prHidden = map[int]bool{10: true}
	x.e.Tracker = st
	x.e.Reconcile(context.Background())
	if st.calls != 1 {
		t.Fatalf("%d lookups in one pass", st.calls)
	}
}

// Asked about while the issue was filtered out; it becomes ours to dispatch
// in the pass in which its PR cannot be found.
func TestAskedAboutPRKeepsTheCoderAwayLater(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	openIssue(x, "1", "backlog")
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", Author: "shaun"}
	ct.readErr = errors.New("comments: 500")
	for range claimReadTries {
		x.reconcile()
	}
	if len(x.e.St.UnreadableMsgs) != 1 {
		t.Fatal("setup: not asked")
	}
	x.tr.issues["1"].Labels = nil
	x.tr.prHidden, x.tr.prErr = map[int]bool{10: true}, map[int]error{10: errors.New("PR: 500")}
	x.reconcile()
	x.reconcile()
	if x.e.St.Items["issue-1"] == nil || len(x.h.startArgs) != 0 {
		t.Fatalf("started %v", x.h.startArgs)
	}
}
