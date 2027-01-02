package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

func sweepTasks(x *harness) []*state.Item {
	x.e.mu.Lock()
	defer x.e.mu.Unlock()
	var out []*state.Item
	for _, it := range x.e.St.SortedItems() {
		if it.SweepOf != "" {
			out = append(out, it)
		}
	}
	return out
}

func wantOneSweep(t *testing.T, x *harness) *state.Item {
	t.Helper()
	got := sweepTasks(x)
	if len(got) != 1 {
		t.Fatalf("%d cleanup tasks, want 1", len(got))
	}
	return got[0]
}

// loseExternalReview has another sup claim the issue of the PR under review.
func loseExternalReview(x *harness, ct *claimTracker) {
	ct.add("issue", "1", "shaun", otherClaim(x))
	x.c.add(x.e.Cfg.Timing.OwnerCheck.Duration * 2)
	x.reconcile()
	x.reconcile()
}

func TestReviewerStoppedForAnotherSupIsCleanedUpAfter(t *testing.T) {
	x, ct, reviewer := externalInReview(t)
	rec := writeRecord(t, x, reviewer)
	loseExternalReview(x, ct)
	if x.e.St.Items["pr-10"] != nil || x.e.St.Agents[reviewer] != nil {
		t.Fatal("setup: the review was not left to the other sup")
	}
	it := wantOneSweep(t, x)
	if it.Worker == "" {
		t.Fatalf("no agent cleans up: %+v", it)
	}
	p := x.h.lastPrompt(it.Worker)
	mustContain(t, p, "PR #10")
	mustContain(t, p, "leave its issue, PR and branch alone")
	mustContain(t, p, "recorded in "+rec+":")
	if _, err := x.e.Report(context.Background(), it.Worker, EvCleaned, 0, "nothing"); err == nil {
		t.Fatal("cleaned accepted while the record is open")
	}
	writeFile(t, rec, "- [removed] 4242 node server.js\n")
	x.report(t, it.Worker, EvCleaned, 0, "stopped 4242")
	x.reconcile()
	if it.Phase != state.PhaseDone || exists(rec) || len(sweepTasks(x)) != 1 {
		t.Fatalf("phase %s, record kept %v", it.Phase, exists(rec))
	}
}

func TestNothingLeftBehindStartsNoCleanup(t *testing.T) {
	x, ct, reviewer := externalInReview(t)
	rec := writeRecord(t, x, reviewer)
	writeFile(t, rec, "- [removed] 4242 node server.js\n")
	loseExternalReview(x, ct)
	if n := len(sweepTasks(x)); n != 0 || exists(rec) || len(x.e.St.LeftBehind) != 0 {
		t.Fatalf("%d cleanup tasks, record kept %v, still noted %v", n, exists(rec), x.e.St.LeftBehind)
	}
}

// While the pane cannot be closed its agent may still record more.
func TestCleanupWaitsForThePane(t *testing.T) {
	x, ct, reviewer := externalInReview(t)
	writeRecord(t, x, reviewer)
	x.h.mu.Lock()
	x.h.closeErr = errors.New("herdr busy")
	x.h.mu.Unlock()
	loseExternalReview(x, ct)
	if n := len(sweepTasks(x)); n != 0 {
		t.Fatalf("%d cleanup tasks while the pane is open", n)
	}
	saved, err := json.Marshal(x.e.St)
	if err != nil {
		t.Fatal(err)
	}
	var kept state.State
	if err := json.Unmarshal(saved, &kept); err != nil {
		t.Fatal(err)
	}
	x.e.mu.Lock()
	x.e.St.LeftBehind = kept.LeftBehind // a restart in between
	x.e.mu.Unlock()
	x.h.mu.Lock()
	x.h.closeErr = nil
	x.h.mu.Unlock()
	x.reconcile()
	x.reconcile()
	wantOneSweep(t, x)
}

func TestSupersededIssueIsCleanedUpAfter(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.Claims = true })
	ct := withClaims(x)
	openIssue(x, "1")
	x.reconcile()
	issue := x.e.St.Items["issue-1"]
	if issue == nil || issue.Worker == "" {
		t.Fatalf("setup: %+v", issue)
	}
	rec := writeRecord(t, x, issue.Worker)
	x.e.mu.Lock()
	x.e.supersededBy(context.Background(), issue, tracker.ParseClaims([]tracker.Comment{{Body: otherClaim(x)}})[0])
	x.e.mu.Unlock()
	ct.add("issue", "1", "shaun", otherClaim(x))
	x.reconcile()
	it := wantOneSweep(t, x)
	if !strings.Contains(x.h.lastPrompt(it.Worker), rec) || issue.Worker != "" {
		t.Fatalf("sweep worker %q, issue worker %q", it.Worker, issue.Worker)
	}
	if len(issue.WorkerNames) != 0 {
		t.Fatalf("the issue still hands on records the task takes care of: %q", issue.WorkerNames)
	}
}

func TestDroppedIssueIsCleanedUpAfter(t *testing.T) {
	x := newHarness(t, nil)
	writeRecord(t, x, "tm-dev-7")
	x.e.mu.Lock()
	x.e.St.Items["issue-12"] = &state.Item{ID: "issue-12", Kind: state.KindIssue, Key: "12", Role: "coder", Phase: state.PhaseQueued, WorkerNames: []string{"tm-dev-7"}}
	x.e.mu.Unlock()
	x.reconcile()
	if x.e.St.Items["issue-12"] != nil {
		t.Fatal("setup: the item was kept")
	}
	wantOneSweep(t, x)
}

// The cleanup is tried once, then the human is told.
func TestFailedCleanupTaskIsReported(t *testing.T) {
	x, ct, reviewer := externalInReview(t)
	rec := writeRecord(t, x, reviewer)
	loseExternalReview(x, ct)
	it := wantOneSweep(t, x)
	x.h.mu.Lock()
	delete(x.h.agents, it.Worker)
	x.h.mu.Unlock()
	x.poll()
	x.reconcile()
	x.e.mu.Lock()
	told := hasMsg(x, state.MsgFYI, rec+" (1 not removed, 0 left on purpose)")
	x.e.mu.Unlock()
	if it.Phase != state.PhaseDone || !told || !exists(rec) || len(sweepTasks(x)) != 1 {
		t.Fatalf("phase %s, told %v, record kept %v", it.Phase, told, exists(rec))
	}
}

// An agent whose start is cancelled after its first prompt is on no item's
// list, and may have created something already.
func TestAgentCancelledWhileStartingIsCleanedUpAfter(t *testing.T) {
	x := newHarness(t, nil)
	openIssue(x, "1")
	starting := ""
	x.h.onPrompt = func(_, _ string) {
		x.h.onPrompt = nil
		x.e.mu.Lock()
		it := x.e.St.Items["issue-1"]
		starting, it.Phase = it.Worker, state.PhaseDone
		x.e.mu.Unlock()
		writeRecord(t, x, starting)
	}
	x.reconcile()
	if starting == "" || x.e.St.Agents[starting] != nil {
		t.Fatalf("setup: the start of %q was not cancelled", starting)
	}
	x.reconcile()
	if it := wantOneSweep(t, x); len(it.WorkerNames) == 0 || it.WorkerNames[0] != starting {
		t.Fatalf("cleans up after %q, want %q", it.WorkerNames, starting)
	}
}

// Stopped while starting, an agent is noted by the item that lost it and by
// its cancelled start: still one cleanup.
func TestAgentTakenOverWhileStartingIsCleanedUpOnce(t *testing.T) {
	x := newHarness(t, nil)
	openIssue(x, "1")
	x.h.onPrompt = func(_, _ string) {
		x.h.onPrompt = nil
		x.e.mu.Lock()
		defer x.e.mu.Unlock()
		it := x.e.St.Items["issue-1"]
		writeRecord(t, x, it.Worker)
		x.e.supersededBy(context.Background(), it, tracker.ParseClaims([]tracker.Comment{{Body: otherClaim(x)}})[0])
		x.e.sweepLeftBehind()
	}
	x.reconcile()
	x.reconcile()
	x.reconcile()
	wantOneSweep(t, x)
}

// The reviewer of a PR that turns out to be our coder's hands its record on
// to the coder's item.
func TestReviewerReleasedForOurCoderHandsOnItsRecord(t *testing.T) {
	x := newHarness(t, nil)
	openIssue(x, "1")
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	rec := writeRecord(t, x, "tm-rev-7")
	pr := &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", BaseRef: "main", Author: "shaun"}
	x.tr.prs[10] = pr
	x.e.mu.Lock()
	x.e.codeLogin = "shaun"
	ext := &state.Item{ID: "pr-10", Kind: state.KindPR, Key: "10", PR: 10, Role: "coder", Phase: state.PhaseReviewing, Reviewer: "tm-rev-7", ReviewerNames: []string{"tm-rev-7"}}
	x.e.St.Items["pr-10"] = ext
	x.e.St.Agents["tm-rev-7"] = &state.Agent{Name: "tm-rev-7", Role: "reviewer", ItemID: "pr-10", Ready: true}
	x.e.adoptExternal(context.Background(), ext, *pr)
	gone := x.e.St.Items["pr-10"] == nil && x.e.St.Agents["tm-rev-7"] == nil
	refused := x.e.unhandledRecord(it.Worker, it, EvCleaned)
	x.e.mu.Unlock()
	if !gone {
		t.Fatal("setup: the PR was not handed to the issue")
	}
	if refused == nil || !strings.Contains(refused.Error(), rec) {
		t.Fatalf("the reviewer's record is lost: %v", refused)
	}
}

// The daemon stops after an agent got its first prompt and before the agent
// was noted as started: the restart discards it, and cleans up after it.
func TestHalfStartedAgentIsCleanedUpAfterARestart(t *testing.T) {
	for _, closeFails := range []bool{false, true} {
		x := newHarness(t, nil)
		openIssue(x, "1")
		var saved []byte
		starting := ""
		x.h.onPrompt = func(_, _ string) {
			x.h.onPrompt = nil
			x.e.mu.Lock()
			defer x.e.mu.Unlock()
			starting = x.e.St.Items["issue-1"].Worker
			saved, _ = json.Marshal(x.e.St)
		}
		x.reconcile()
		var st state.State
		if err := json.Unmarshal(saved, &st); err != nil || st.Agents[starting] == nil || st.Agents[starting].Ready {
			t.Fatalf("setup: %q not half-started: %v", starting, err)
		}
		writeRecord(t, x, starting)
		x.e.mu.Lock()
		x.e.St.Agents, x.e.St.Items, x.e.St.LeftBehind, x.e.St.Leftovers = st.Agents, st.Items, st.LeftBehind, st.Leftovers
		x.e.mu.Unlock()
		if closeFails {
			x.h.mu.Lock()
			x.h.closeErr = errors.New("herdr busy")
			x.h.mu.Unlock()
		}
		x.e.Recover(context.Background())
		if closeFails {
			x.reconcile()
			if n := len(sweepTasks(x)); n != 0 {
				t.Fatalf("%d cleanup tasks while the pane is open", n)
			}
			x.h.mu.Lock()
			x.h.closeErr = nil
			x.h.mu.Unlock()
		}
		x.reconcile()
		x.reconcile()
		if it := wantOneSweep(t, x); len(it.WorkerNames) == 0 || it.WorkerNames[0] != starting {
			t.Fatalf("cleans up after %q, want %q", it.WorkerNames, starting)
		}
	}
}

// A record that cannot be read is not an empty one.
func TestUnreadableRecordIsKeptAndTriedAgain(t *testing.T) {
	x, ct, reviewer := externalInReview(t)
	rec := writeRecord(t, x, reviewer)
	if err := os.Chmod(rec, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(rec); err == nil {
		t.Skip("running as a user who can read everything")
	}
	loseExternalReview(x, ct)
	if !exists(rec) || len(sweepTasks(x)) != 0 {
		t.Fatalf("record kept %v, %d cleanup tasks", exists(rec), len(sweepTasks(x)))
	}
	if n := len(msgsWith(x, state.MsgFailed, rec)); n != 1 {
		t.Fatalf("told %d times about the unreadable record, want once", n)
	}
	x.c.add(2 * x.e.Cfg.Timing.StaleClaim.Duration)
	x.reconcile()
	asked := msgsWith(x, state.MsgFailed, rec)
	if len(asked) != 1 || !asked[0].Closed.IsZero() {
		t.Fatalf("%d messages about one record that stays unreadable, want 1 open", len(asked))
	}
	if err := os.Chmod(rec, 0o644); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	wantOneSweep(t, x)
	if asked[0].Closed.IsZero() {
		t.Fatal("the message stays open though the record can be read again")
	}
}

func TestItemWithAnUnreadableRecordKeepsIt(t *testing.T) {
	x := newHarness(t, nil)
	rec := writeRecord(t, x, "tm-dev-7")
	if err := os.Chmod(rec, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(rec); err == nil {
		t.Skip("running as a user who can read everything")
	}
	it := &state.Item{ID: "task-9", Kind: state.KindTask, Key: "9", Role: "coder", Phase: state.PhaseCleanup, WorkerNames: []string{"tm-dev-7"}}
	x.e.mu.Lock()
	defer x.e.mu.Unlock()
	x.e.St.Items[it.ID] = it
	if err := x.e.unhandledRecord("tm-dev-8", it, EvCleaned); err == nil {
		t.Fatal("cleaned accepted with a record nobody could read")
	}
	x.e.finish(context.Background(), it)
	if !exists(rec) || !hasMsg(x, state.MsgFYI, rec+" (cannot be read") {
		t.Fatalf("record kept %v, or nobody was told", exists(rec))
	}
}

// One agent whose pane stays open does not have the others cleaned up after twice.
func TestEachStoppedAgentIsCleanedUpOnce(t *testing.T) {
	x := newHarness(t, nil)
	recA := writeRecord(t, x, "tm-dev-7")
	writeRecord(t, x, "tm-rev-7")
	x.e.mu.Lock()
	defer x.e.mu.Unlock()
	x.e.St.Leftovers = []state.Leftover{{Agent: "tm-rev-7", Pane: "w1:p77"}}
	x.e.leaveBehind("issue #1", "tm-dev-7", "tm-rev-7")
	x.e.leaveBehind("issue #1", "tm-dev-7")
	x.e.sweepLeftBehind()
	var first *state.Item
	for _, it := range x.e.St.Items {
		first = it
	}
	if len(x.e.St.Items) != 1 || len(first.WorkerNames) != 1 || first.WorkerNames[0] != "tm-dev-7" {
		t.Fatalf("first cleanup: %+v", first)
	}
	x.e.finishAsIs(context.Background(), first) // it failed: the record stays open
	if !exists(recA) {
		t.Fatal("setup: the record went")
	}
	x.e.St.Leftovers = nil
	x.e.sweepLeftBehind()
	for _, it := range x.e.St.Items {
		if it != first && strings.Join(it.WorkerNames, " ") != "tm-rev-7" {
			t.Fatalf("second cleanup goes after %q", it.WorkerNames)
		}
	}
	if len(x.e.St.Items) != 2 {
		t.Fatalf("%d cleanups, want 2", len(x.e.St.Items))
	}
}

// What the first read found decides: a record that fails to be read right
// after it is not taken for a handled one.
func TestCleanupIsDecidedOnOneRead(t *testing.T) {
	x := newHarness(t, nil)
	rec := writeRecord(t, x, "tm-dev-7")
	x.e.mu.Lock()
	defer x.e.mu.Unlock()
	x.e.leaveBehind("issue #1", "tm-dev-7")
	read := readRecord
	t.Cleanup(func() { readRecord = read })
	reads := 0
	readRecord = func(path string) ([]byte, error) {
		if reads++; reads > 1 {
			return nil, errors.New("input/output error")
		}
		return read(path)
	}
	x.e.sweepLeftBehind()
	if len(x.e.St.Items) != 1 || !exists(rec) {
		t.Fatalf("%d cleanup tasks after %d reads, want 1", len(x.e.St.Items), reads)
	}
}
