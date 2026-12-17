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

func qaItems(e *Engine, target string) []*state.Item {
	var out []*state.Item
	for _, it := range e.St.SortedItems() {
		if it.QATarget == target {
			out = append(out, it)
		}
	}
	return out
}

// noDispatch keeps issue items queued (no agents), so a test can finish
// them by closing their issues.
func noDispatch(c *config.Config) { c.Policy.AutoDispatch = false }

func noFullQA(c *config.Config) { c.Policy.QAFull = false }

func setDispatch(x *harness, on bool) {
	x.e.mu.Lock()
	x.e.Cfg.Policy.AutoDispatch = on
	x.e.mu.Unlock()
}

func closeAll(x *harness, keys ...string) {
	x.tr.mu.Lock()
	for _, k := range keys {
		x.tr.issues[k].State = "closed"
	}
	x.tr.mu.Unlock()
}

func reconcileN(x *harness, n int) {
	for i := 0; i < n; i++ {
		x.c.add(time.Minute)
		x.reconcile()
	}
}

// A milestone that was already done when sup first saw it gets no acceptance;
// one that had open issues gets exactly one when they are all done.
func TestQAMilestoneTrigger(t *testing.T) {
	x := newHarness(t, noDispatch)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "closed", Milestone: "v0"}
	x.tr.issues["2"] = &tracker.Issue{Key: "2", State: "open", Milestone: "v1"}
	x.tr.issues["3"] = &tracker.Issue{Key: "3", State: "open", Milestone: "v1"}
	reconcileN(x, 2)
	if len(qaItems(x.e, "milestone:v0")) != 0 || len(qaItems(x.e, "milestone:v1")) != 0 {
		t.Fatal("acceptance before the milestone is done")
	}
	closeAll(x, "2")
	reconcileN(x, 3)
	if len(qaItems(x.e, "milestone:v1")) != 0 {
		t.Fatal("acceptance with an issue of the milestone still open")
	}
	closeAll(x, "3")
	setDispatch(x, true) // with auto_dispatch off it would only tell the coordinator
	reconcileN(x, 3)
	got := qaItems(x.e, "milestone:v1")
	if len(got) != 1 {
		t.Fatalf("want one acceptance of v1, got %d", len(got))
	}
	it := got[0]
	if it.Role != "qa" || it.QARound != 1 || it.FullTests == "" || !it.Active() {
		t.Fatalf("acceptance item: %+v", it)
	}
	if len(qaItems(x.e, "milestone:v0")) != 0 || len(qaItems(x.e, qaAll)) != 0 {
		t.Fatal("v0 (never seen open) or full acceptance started; the full one waits for the milestone's")
	}
	mustContain(t, x.e.qaPrompt(it, state.QATrack{}, "/wt"), `Scope: every issue in milestone "v1"`)
}

// Not started while the open list hides an issue of the milestone (checked
// per milestone), while that check fails, or while an item of it is busy.
func TestQAMilestoneTriggerNeedsConfirmation(t *testing.T) {
	x := newHarness(t, noDispatch)
	x.tr.issues["2"] = &tracker.Issue{Key: "2", State: "open", Milestone: "v1"}
	x.reconcile()
	closeAll(x, "2")
	setDispatch(x, true)
	x.tr.msHidden = map[string]int{"v1": 1}
	reconcileN(x, 3)
	if len(qaItems(x.e, "milestone:v1")) != 0 {
		t.Fatal("started while the milestone still has an open issue")
	}
	x.tr.msHidden = nil
	x.tr.msErr = context.DeadlineExceeded
	reconcileN(x, 3)
	if len(qaItems(x.e, "milestone:v1")) != 0 {
		t.Fatal("started although the milestone check failed")
	}
	x.tr.msErr = nil
	x.c.add(qaConfirmEvery) // an unconfirmed milestone is asked again only after a while
	x.e.mu.Lock()
	x.e.St.Items["issue-9"] = &state.Item{ID: "issue-9", Kind: state.KindIssue, Key: "9", Milestone: "v1", Phase: state.PhaseCleanup} // merged, cleanup still running
	x.e.mu.Unlock()
	x.reconcile()
	if len(qaItems(x.e, "milestone:v1")) != 0 {
		t.Fatal("started while an item of the milestone is in cleanup")
	}
	x.e.mu.Lock()
	x.e.St.Items["issue-9"].Phase = state.PhaseDone
	x.e.mu.Unlock()
	x.reconcile()
	if len(qaItems(x.e, "milestone:v1")) != 1 {
		t.Fatal("not started once confirmed")
	}
}

// The report is checked: a result line, and for FAIL at least one open,
// in-scope issue in the milestone.
func TestQAReportChecks(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Tracker.ExcludeLabels = []string{"wontfix"} })
	x.tr.issues["5"] = &tracker.Issue{Key: "5", State: "open", Milestone: "v1"}
	x.tr.issues["6"] = &tracker.Issue{Key: "6", State: "closed", Milestone: "v1"}
	x.tr.issues["7"] = &tracker.Issue{Key: "7", State: "open", Milestone: "v2"}
	x.tr.issues["8"] = &tracker.Issue{Key: "8", State: "open", Milestone: "v1", Labels: []string{"wontfix"}}
	setDispatch(x, false)
	out, err := x.e.Spawn(context.Background(), SpawnReq{Role: "qa", QA: "milestone:v1"})
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, out, "acceptance of milestone \"v1\"")
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "qa", QA: "milestone:v1"}); err == nil {
		t.Fatal("second acceptance of the same milestone accepted")
	}
	x.reconcile()
	it := qaItems(x.e, "milestone:v1")[0]
	if it.Worker == "" {
		t.Fatalf("qa not dispatched: %+v", it)
	}
	p := x.h.lastPrompt(it.Worker)
	mustContain(t, p, "acceptance of milestone \"v1\", round 1")
	mustContain(t, p, "run the FULL test suite")
	for _, tc := range []struct{ text, want string }{
		{"all good", "Result: PASS"},
		{"Result: FAIL\nbroken", "lists no issue"},
		{"Result: FAIL\nIssues:\n- #6 QA: x", "is closed"},
		{"Result: FAIL\nIssues:\n- #7 QA: x", "not in milestone"},
		{"Result: FAIL\nIssues:\n- #8 QA: x", "tracker filters"},
		{"Result: PASS\nIssues:\n- #5 QA: x", "Report FAIL"},
	} {
		if _, err := x.e.Report(context.Background(), it.Worker, EvDone, 0, tc.text); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("report %q: got %v, want %q", tc.text, err, tc.want)
		}
	}
	x.report(t, it.Worker, EvDone, 0, "Result: FAIL\nIssues:\n- #5 QA: login rejects valid users\nReport: /r.md\n\nChecked:\n- flow A")
	tr := x.e.St.QA["milestone:v1"]
	if it.Phase != state.PhaseDone || tr.LastResult != "FAIL" || tr.Rounds != 1 || it.QASHA != "base0001" {
		t.Fatalf("after FAIL: phase %s track %+v sha %q", it.Phase, tr, it.QASHA)
	}
	if !hasMsg(x, state.MsgFYI, "Acceptance of milestone \"v1\" (round 1) at base0001: FAIL") {
		t.Fatal("coordinator not told")
	}
	if !immediateMsg(x, "Acceptance of milestone \"v1\" (round 1)") {
		t.Fatal("an acceptance result must not wait for the FYI batch")
	}
}

// FAIL → the filed issue is done → round 2 re-checks with the previous report;
// past qa_max_rounds the next round waits for the coordinator; a clean PASS
// ends it, also across later reconciles.
func TestQARounds(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.QAMaxRounds = 2 })
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open", Milestone: "v1"}
	setDispatch(x, false)
	x.reconcile()
	round := func(n int, result string, issue string) *state.Item {
		t.Helper()
		reconcileN(x, 2)
		got := qaItems(x.e, "milestone:v1")
		if len(got) != n {
			t.Fatalf("round %d: %d acceptance items", n, len(got))
		}
		it := got[n-1]
		if it.QARound != n {
			t.Fatalf("round %d numbered %d", n, it.QARound)
		}
		if it.Held {
			return it
		}
		if it.Worker == "" {
			reconcileN(x, 1)
		}
		if n > 1 {
			mustContain(t, x.h.lastPrompt(it.Worker), "The previous round (FAIL")
		}
		text := "Result: " + result
		if issue != "" {
			x.tr.mu.Lock()
			x.tr.issues[issue] = &tracker.Issue{Key: issue, State: "open", Milestone: "v1"}
			x.tr.mu.Unlock()
			text += "\nIssues:\n- #" + issue + " QA: broken"
		}
		x.report(t, it.Worker, EvDone, 0, text)
		if issue != "" { // the team fixes it
			x.reconcile()
			x.e.mu.Lock()
			x.e.St.Items["issue-"+issue].Phase = state.PhaseDone
			x.e.mu.Unlock()
			closeAll(x, issue)
		}
		return it
	}
	closeAll(x, "1")
	x.e.mu.Lock()
	x.e.St.Items["issue-1"].Phase = state.PhaseDone
	x.e.mu.Unlock()
	setDispatch(x, true)
	round(1, "FAIL", "11")
	round(2, "FAIL", "12")
	held := round(3, "", "")
	if !held.Held || !hasMsg(x, state.MsgFailed, "2 rounds in a row") {
		t.Fatalf("round 3 not held for the coordinator: %+v", held)
	}
	if _, err := x.e.Hold(context.Background(), held.ID, false, ""); err != nil {
		t.Fatal(err)
	}
	reconcileN(x, 1)
	x.report(t, held.Worker, EvDone, 0, "Result: PASS")
	if tr := x.e.St.QA["milestone:v1"]; tr.Rounds != 0 || tr.Armed {
		t.Fatalf("after a clean PASS: %+v", tr)
	}
	reconcileN(x, 5)
	if n := len(qaItems(x.e, "milestone:v1")); n != 3 {
		t.Fatalf("acceptance after a clean PASS: %d items", n)
	}
}

// Full acceptance: once every in-scope issue is done and nothing is active;
// not on a first start with nothing open, and not again after it.
func TestQAFullTrigger(t *testing.T) {
	x := newHarness(t, noDispatch)
	reconcileN(x, 3)
	if len(qaItems(x.e, qaAll)) != 0 {
		t.Fatal("full acceptance with nothing ever open")
	}
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	closeAll(x, "1")
	x.e.mu.Lock()
	x.e.St.Items["issue-1"].Phase = state.PhaseDone
	x.e.mu.Unlock()
	setDispatch(x, true)
	reconcileN(x, 3)
	got := qaItems(x.e, qaAll)
	if len(got) != 1 {
		t.Fatalf("want one full acceptance, got %d", len(got))
	}
	mustContain(t, x.e.qaPrompt(got[0], state.QATrack{}, "/wt"), "every issue of the repository, open and closed")
}

// Team mode (or another supervisor's claims): the coordinator is told, no
// acceptance starts by itself. Paused: it waits.
func TestQAAutoOnlyWhenAlone(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.AutoDispatch = false; c.Policy.Mode = "team" })
	defer func() {
		// auto_dispatch off alone: told, not started (it would never be dispatched)
		z := newHarness(t, noDispatch)
		z.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open", Milestone: "v1"}
		z.reconcile()
		closeAll(z, "1")
		reconcileN(z, 2)
		if len(qaItems(z.e, "milestone:v1")) != 0 || !hasMsg(z, state.MsgFYI, "auto_dispatch is off") {
			t.Fatal("auto_dispatch off: acceptance queued where it would never start, or coordinator not told")
		}
	}()
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open", Milestone: "v1"}
	x.reconcile()
	closeAll(x, "1")
	x.e.mu.Lock()
	x.e.St.Items["issue-1"].Phase = state.PhaseDone
	x.e.mu.Unlock()
	reconcileN(x, 2)
	if len(qaItems(x.e, "milestone:v1")) != 0 || !hasMsg(x, state.MsgFYI, "sup spawn qa --milestone v1") {
		t.Fatal("team mode: acceptance started by itself, or coordinator not told")
	}

	y := newHarness(t, noDispatch)
	y.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open", Milestone: "v1"}
	y.reconcile()
	setDispatch(y, true)
	y.e.Pause(true)
	closeAll(y, "1")
	y.e.mu.Lock()
	y.e.St.Items["issue-1"].Phase = state.PhaseDone
	y.e.mu.Unlock()
	reconcileN(y, 2)
	if len(qaItems(y.e, "milestone:v1")) != 0 {
		t.Fatal("started while paused")
	}
	y.e.Pause(false)
	reconcileN(y, 1)
	if len(qaItems(y.e, "milestone:v1")) != 1 {
		t.Fatal("not started after resume")
	}
}

// With full acceptance on, "all done" is said once it has passed.
func TestQAThenAllDone(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	setDispatch(x, false)
	x.reconcile()
	closeAll(x, "1")
	x.e.mu.Lock()
	x.e.St.Items["issue-1"].Phase = state.PhaseDone
	x.e.mu.Unlock()
	setDispatch(x, true)
	reconcileN(x, 2)
	qa := qaItems(x.e, qaAll)
	if len(qa) != 1 || qa[0].Worker == "" || hasMsg(x, state.MsgFYI, "All issues and PRs are closed") {
		t.Fatalf("full acceptance not running first: %+v", qa)
	}
	x.report(t, qa[0].Worker, EvDone, 0, "Result: PASS")
	reconcileN(x, 2)
	if !hasMsg(x, state.MsgFYI, "All issues and PRs are closed") || len(qaItems(x.e, qaAll)) != 1 {
		t.Fatal("no all-done notice after the passed acceptance, or another acceptance")
	}
}

// An issue filed in the milestone and moved out of it before a PASS does not
// leave the milestone armed (no extra round). A coder cannot be the acceptor.
// A summary list after `Report:` is not read as issue entries.
func TestQAPassAfterMovingIssueOut(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["5"] = &tracker.Issue{Key: "5", State: "open", Milestone: "v1"}
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "coder", QA: "milestone:v1"}); err == nil {
		t.Fatal("a coder accepted as acceptor")
	}
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "qa", QA: "milestone:v1"}); err != nil {
		t.Fatal(err)
	}
	x.e.mu.Lock()
	delete(x.e.St.Items, "issue-5") // filed by the qa: not dispatched in this test
	x.e.mu.Unlock()
	x.tr.mu.Lock()
	delete(x.tr.issues, "5")
	x.tr.mu.Unlock()
	x.reconcile()
	it := qaItems(x.e, "milestone:v1")[0]
	x.tr.mu.Lock()
	x.tr.issues["5"] = &tracker.Issue{Key: "5", State: "open", Milestone: "v1"} // the qa files it in the milestone
	x.tr.mu.Unlock()
	x.e.mu.Lock()
	x.e.Cfg.Policy.AutoDispatch = false // keep #5 undispatched while the round runs
	x.e.mu.Unlock()
	x.reconcile() // sees #5 open in v1 while the round runs
	text := "Result: PASS\nIssues:\n- #5 QA: nicer error text\nReport: /r.md\n\n- login: met\n- export: met"
	if _, err := x.e.Report(context.Background(), it.Worker, EvDone, 0, text); err == nil || !strings.Contains(err.Error(), "Report FAIL") {
		t.Fatalf("PASS with an issue in the milestone: %v", err)
	}
	x.tr.mu.Lock()
	x.tr.issues["5"].Milestone = "" // moved out: a non-blocking follow-up
	x.tr.mu.Unlock()
	x.report(t, it.Worker, EvDone, 0, text)
	setDispatch(x, true)
	reconcileN(x, 3)
	if n := len(qaItems(x.e, "milestone:v1")); n != 1 {
		t.Fatalf("extra acceptance round after a PASS: %d items", n)
	}
}

// `sup spawn qa` starts a round that waits (round cap) instead of refusing.
func TestQASpawnStartsWaitingRound(t *testing.T) {
	x := newHarness(t, nil)
	x.e.mu.Lock()
	x.e.qaTrack("milestone:v1").Rounds = 5
	it := x.e.newQA("milestone:v1", "", false)
	x.e.mu.Unlock()
	if !it.Held {
		t.Fatal("setup: round over the cap not held")
	}
	out, err := x.e.Spawn(context.Background(), SpawnReq{Role: "qa", QA: "milestone:v1", Task: "focus on export"})
	if err != nil || it.Held || !it.Priority || !strings.Contains(it.Task, "focus on export") {
		t.Fatalf("waiting round not started: %v %q %+v", err, out, it)
	}
}
