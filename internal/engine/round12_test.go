package engine

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// ourBeat is the Beat of our claim comment on issue key.
func ourBeat(t *testing.T, ct *claimTracker, key string, id int64) string {
	t.Helper()
	ct.mu.Lock()
	defer ct.mu.Unlock()
	for _, c := range tracker.ParseClaims(ct.comments["issue/"+key]) {
		if c.CommentID == id {
			return c.Beat
		}
	}
	t.Fatalf("no claim comment %d on issue %s", id, key)
	return ""
}

// Round 12 #1: `sup online` renews the claims it confirmed (while it is
// still resuming), and a skipped renewal is not counted as done.
func TestR12OnlineRenewsConfirmedClaims(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.ClaimComment == 0 {
		t.Fatal("setup: not claimed")
	}
	x.e.GoOffline()
	x.c.add(2 * time.Hour)
	if _, err := x.e.GoOnline(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	want := x.c.now().UTC().Format(time.RFC3339)
	if got := ourBeat(t, ct, "1", it.ClaimComment); got != want {
		t.Fatalf("claim not renewed by `sup online`: beat %q, want %q", got, want)
	}
}

// Round 12 #1 (second half): a heartbeat not written leaves LastBeat as it
// was, so the next round renews it.
func TestR12SkippedBeatNotCounted(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	was := it.LastBeat
	x.c.add(30 * time.Minute)
	// the team goes offline while the batch is out
	x.e.mu.Lock()
	it.ClaimSynced = false // the batch reads the comment first: go offline then
	x.e.mu.Unlock()
	ct.onComments = func(string, string) {
		ct.onComments = nil
		x.e.GoOffline()
	}
	x.e.Heartbeats(context.Background())
	x.e.mu.Lock()
	defer x.e.mu.Unlock()
	if !it.LastBeat.Equal(was) {
		t.Fatalf("a beat that was not written counts as done (LastBeat %v, was %v)", it.LastBeat, was)
	}
}

// Round 12 #2: the item put on hold while the first task prompt is being
// made (git is read for it): the worker gets no task.
func TestR12HeldWhileTaskPromptIsMade(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	var started atomic.Bool
	x.h.onStart = func(string) { started.Store(true) }
	x.wt.onBase = func() {
		if !started.Load() {
			return
		}
		x.wt.mu.Lock()
		x.wt.onBase = nil
		x.wt.mu.Unlock()
		x.e.mu.Lock()
		if x.e.St.OwnerWait == nil {
			x.e.St.OwnerWait = map[string]bool{}
		}
		x.e.St.OwnerWait["issue-1"] = true
		x.e.mu.Unlock()
	}
	x.reconcile()
	x.h.onStart = nil
	x.h.mu.Lock()
	for name, ps := range x.h.prompts {
		for _, p := range ps {
			if strings.Contains(p, "issue #1") {
				x.h.mu.Unlock()
				t.Fatalf("%s got its task although the item went on hold while it was made:\n%s", name, p)
			}
		}
	}
	x.h.mu.Unlock()
	confirmOwner(x, ct)
	x.reconcile()
	if w := x.e.St.Items["issue-1"].Worker; w == "" || !strings.Contains(x.h.lastPrompt(w), "issue #1") {
		t.Fatalf("no worker with its task after the check (%q)", w)
	}
}

// Round 12 #3: herdr answers but leaves out a session it reported before:
// the round is a full review. An agent whose CLI never reports one keeps
// its incremental rounds.
func TestR12SessionOmittedMeansFullReview(t *testing.T) {
	x := newHarness(t, nil)
	reviewWithHead(t, x, "aaaa1111")
	setAgentSession(x, "tm-rev-1", "sess-1")
	x.poll()
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad")
	x.h.mu.Lock()
	x.h.agents["tm-rev-1"].AgentSession = nil
	x.h.mu.Unlock()
	x.tr.prs[10].HeadSHA = "bbbb2222"
	x.report(t, "tm-dev-1", EvPushed, 10, "fixed")
	p := x.h.lastPrompt("tm-rev-1")
	if strings.Contains(p, "incrementally") {
		t.Fatalf("incremental with the session no longer reported:\n%s", p)
	}
	mustContain(t, p, "full review")

	// never reported (claude): incremental as before
	y := newHarness(t, nil)
	reviewWithHead(t, y, "aaaa1111")
	y.poll()
	y.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad")
	y.tr.prs[10].HeadSHA = "bbbb2222"
	y.report(t, "tm-dev-1", EvPushed, 10, "fixed")
	mustContain(t, y.h.lastPrompt("tm-rev-1"), "git diff aaaa1111 bbbb2222")
}

// Round 12 #5: an item closed while its spawn was claiming keeps its new
// phase when the spawn is called off.
func TestR12CancelledSpawnKeepsClosedPhase(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	ct.onComments = func(kind, key string) {
		ct.onComments = nil
		x.e.mu.Lock()
		if it := x.e.St.Items["issue-1"]; it != nil {
			it.Phase, it.Closed = state.PhaseDone, x.c.now() // reconcile saw it closed
		}
		x.e.mu.Unlock()
	}
	x.e.Reconcile(context.Background())
	x.e.Wait()
	x.e.mu.Lock()
	defer x.e.mu.Unlock()
	it := x.e.St.Items["issue-1"]
	if it.Phase != state.PhaseDone {
		t.Fatalf("closed item put back to %q by the cancelled spawn", it.Phase)
	}
	if it.Held {
		t.Fatal("closed item held")
	}
}

// Round 12 #6: an item closed while a heartbeat batch is out is not written.
func TestR12HeartbeatBatchRechecksClosed(t *testing.T) {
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
	first := true
	ct.onEdit = func() {
		if first {
			first = false
			x.e.mu.Lock()
			i1.Phase, i2.Phase = state.PhaseDone, state.PhaseDone
			x.e.mu.Unlock()
		}
	}
	x.e.Heartbeats(context.Background())
	ct.mu.Lock()
	defer ct.mu.Unlock()
	if ct.edits != 1 {
		t.Fatalf("%d heartbeat(s) written; the second item was closed by then", ct.edits)
	}
}

// Round 12 #7: a spawn stopped early because its checkout path may still be
// in use tells the coordinator, as the later check does.
func TestR12ProtectedPathNotifies(t *testing.T) {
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
	x.e.mu.Lock()
	defer x.e.mu.Unlock()
	if !hasMsg(x, state.MsgFailed, "w1:p9") {
		t.Fatal("the coordinator was not told why the work waits")
	}
}

// Round 12 #5 (failed path): a spawn that fails after its item was closed
// frees the slot but neither holds the closed item nor reports it.
func TestR12FailedSpawnOfClosedItem(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", HeadSHA: "aaaa1111"}
	x.report(t, "tm-dev-1", EvPR, 10, "")
	x.wt.mu.Lock()
	x.wt.prHeadErr = errors.New("checkout failed")
	x.wt.mu.Unlock()
	ct.mu.Lock()
	ct.afterComment = func(kind, key string) {
		if kind != "pr" {
			return
		}
		x.e.mu.Lock()
		if it := x.e.St.Items["issue-1"]; it != nil {
			it.Phase, it.Closed = state.PhaseDone, x.c.now() // closed meanwhile
		}
		x.e.mu.Unlock()
	}
	ct.mu.Unlock()
	x.e.Reconcile(context.Background())
	x.e.Wait()
	x.e.mu.Lock()
	defer x.e.mu.Unlock()
	it := x.e.St.Items["issue-1"]
	if it.Phase != state.PhaseDone || it.Held {
		t.Fatalf("closed item changed by the failed spawn: phase %q held %v", it.Phase, it.Held)
	}
	if it.Reviewer != "" && x.e.St.Agents[it.Reviewer] == nil {
		t.Fatalf("slot left naming the deleted agent %s", it.Reviewer)
	}
	if hasMsg(x, state.MsgFailed, "Could not start") {
		t.Fatal("a failure reported for a closed item")
	}
}
