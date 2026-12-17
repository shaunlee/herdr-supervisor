package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// depTracker adds tracker.DepReader to fakeTracker.
type depTracker struct {
	*fakeTracker
	deps  map[string][]tracker.Dep
	err   error
	reads int
}

func (d *depTracker) BlockedBy(_ context.Context, key string) ([]tracker.Dep, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reads++
	return d.deps[key], d.err
}

func withDeps(x *harness) *depTracker {
	dt := &depTracker{fakeTracker: x.tr, deps: map[string][]tracker.Dep{}}
	x.e.Tracker = dt
	return dt
}

func openIssue(x *harness, key string, labels ...string) {
	x.tr.mu.Lock()
	defer x.tr.mu.Unlock()
	x.tr.issues[key] = &tracker.Issue{Key: key, Title: "issue " + key, State: "open", Labels: labels}
}

func closeIssue(x *harness, key string) {
	x.tr.mu.Lock()
	defer x.tr.mu.Unlock()
	x.tr.issues[key].State = "closed"
}

func setLabels(x *harness, key string, labels ...string) {
	x.tr.mu.Lock()
	defer x.tr.mu.Unlock()
	x.tr.issues[key].Labels = labels
}

func msgsWith(x *harness, kind, sub string) []*state.Message {
	var out []*state.Message
	for _, m := range x.e.St.Messages {
		if m.Kind == kind && strings.Contains(m.Text, sub) {
			out = append(out, m)
		}
	}
	return out
}

func unworked(x *harness, key string) OpenIssue {
	for _, o := range x.e.Status().Unworked {
		if o.Key == key {
			return o
		}
	}
	return OpenIssue{}
}

// An issue the filters keep out is still open: the team is not "all
// closed", and the coordinator is asked to decide about it (once, until the
// list changes). Labelling it dispatches it, which ends the question.
func TestFilteredIssueIsAskedAbout(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Tracker.IncludeLabels = []string{"ready"} })
	openIssue(x, "388", "app")
	x.reconcile()
	if hasMsg(x, "", "All issues and PRs are closed") {
		t.Fatal("said all issues are closed while #388 is open")
	}
	if len(msgsWith(x, state.MsgQuestion, "#388")) != 0 {
		t.Fatal("asked before the issue had time to get its labels")
	}
	x.c.add(pendingGrace)
	x.reconcile()
	x.reconcile()
	qs := msgsWith(x, state.MsgQuestion, "#388")
	if len(qs) != 1 || !strings.Contains(qs[0].Text, "no label `ready`") || !strings.Contains(qs[0].Text, "label it `ready`") ||
		!strings.Contains(qs[0].Text, "label it `backlog`") || !qs[0].NeedsReply {
		t.Fatalf("want one question naming #388 and what to do: %+v", qs)
	}
	if o := unworked(x, "388"); o.Class != openPending {
		t.Fatalf("sup status: %+v", o)
	}
	setLabels(x, "388", "app", "ready")
	x.reconcile()
	if it := x.e.St.Items["issue-388"]; it == nil || it.Worker == "" {
		t.Fatalf("labelled ready but not dispatched: %+v", it)
	}
	if qs[0].Closed.IsZero() {
		t.Fatal("the question stays open after the issue was dispatched")
	}
}

// Parking an issue (backlog) is a decision: no question, and once nothing
// else is left the idle notice names it instead of "all closed".
func TestParkedIssueEndsTheQuestion(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Tracker.IncludeLabels = []string{"ready"} })
	openIssue(x, "5")
	x.c.add(pendingGrace)
	x.reconcile()
	x.c.add(pendingGrace)
	x.reconcile()
	q := msgsWith(x, state.MsgQuestion, "#5")
	if len(q) != 1 {
		t.Fatalf("questions: %+v", q)
	}
	setLabels(x, "5", "backlog")
	x.reconcile()
	if q[0].Closed.IsZero() || q[0].Resolution != "every issue it listed is handled" {
		t.Fatalf("question not closed: %+v", q[0])
	}
	idle := msgsWith(x, state.MsgFYI, "No work left for the team")
	if len(idle) != 1 || !strings.Contains(idle[0].Text, "parked: #5 (label `backlog`)") {
		t.Fatalf("idle notice: %+v", idle)
	}
	x.reconcile()
	if n := len(msgsWith(x, state.MsgFYI, "No work left")); n != 1 {
		t.Fatalf("idle notice repeated: %d", n)
	}
	if hasMsg(x, "", "All issues and PRs are closed") {
		t.Fatal("said all closed while #5 is open")
	}
}

// The question is sent again only when its list changes.
func TestUnhandledQuestionFollowsTheList(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Tracker.IncludeLabels = []string{"ready"} })
	openIssue(x, "1")
	x.reconcile()
	x.c.add(pendingGrace)
	x.reconcile()
	first := msgsWith(x, state.MsgQuestion, "#1")
	openIssue(x, "2")
	x.reconcile()
	x.c.add(pendingGrace)
	x.reconcile()
	x.reconcile()
	both := msgsWith(x, state.MsgQuestion, "#2")
	if len(first) != 1 || len(both) != 1 || !strings.Contains(both[0].Text, "#1") {
		t.Fatalf("first %+v, then %+v", first, both)
	}
	if first[0].Closed.IsZero() || first[0].Resolution != "superseded" {
		t.Fatalf("old question left open: %+v", first[0])
	}
	if strings.Index(both[0].Text, "#1") > strings.Index(both[0].Text, "#2") {
		t.Fatalf("issues out of order: %s", both[0].Text)
	}
}

// With nothing open the old notice still goes out, once; state from before
// IdleSig that already sent it does not send it again.
func TestAllClosedNotice(t *testing.T) {
	x := newHarness(t, nil)
	x.reconcile()
	x.reconcile()
	if n := len(msgsWith(x, state.MsgFYI, "All issues and PRs are closed")); n != 1 {
		t.Fatalf("all-closed notices: %d", n)
	}
	y := newHarness(t, nil)
	y.e.St.AllDoneNotice = true
	y.reconcile()
	if hasMsg(y, "", "All issues and PRs are closed") {
		t.Fatal("sent again after the upgrade")
	}
}

// The question says how to make an issue wait for another: mark the
// dependency and get it going now. Done so, it starts once that one is
// closed, with nothing more asked; "later" would need the coordinator back.
func TestQuestionSaysToMarkWhatAnIssueWaitsFor(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Tracker.IncludeLabels = []string{"ready"} })
	openIssue(x, "1", "ready")
	openIssue(x, "2")
	x.reconcile()
	x.c.add(pendingGrace)
	x.reconcile()
	if q := msgsWith(x, state.MsgQuestion, "not worked on"); len(q) != 1 || strings.Contains(q[0].Text, "mark the dependency") {
		t.Fatalf("a tracker without dependencies is told to mark them: %+v", q)
	}

	x = newHarness(t, func(c *config.Config) { c.Tracker.IncludeLabels = []string{"ready"} })
	dt := withDeps(x)
	openIssue(x, "1", "ready")
	openIssue(x, "2")
	x.reconcile()
	x.c.add(pendingGrace)
	x.reconcile()
	q := msgsWith(x, state.MsgQuestion, "not worked on")
	if len(q) != 1 || !strings.Contains(q[0].Text, "mark the dependency in the tracker and still get it going now") || !strings.Contains(q[0].Text, `Don't answer "later, once X is done": nothing brings you back to it.`) {
		t.Fatalf("question: %+v", q)
	}
	dt.deps["2"] = []tracker.Dep{{Ref: "#1", Key: "1"}}
	x.tr.mu.Lock()
	x.tr.issues["2"].Labels = []string{"ready"}
	x.tr.mu.Unlock()
	x.reconcile()
	two := x.e.St.Items["issue-2"]
	if two == nil || two.Worker != "" {
		t.Fatalf("#2 started before #1 closed: %+v", two)
	}
	closeIssue(x, "1")
	x.reconcile()
	if two.Worker == "" {
		t.Fatalf("#2 did not start after #1 closed: %+v", two)
	}
	if n := len(msgsWith(x, state.MsgQuestion, "not worked on")); n != 1 {
		t.Fatalf("asked again: %d questions", n)
	}
}

// An issue waits for its open dependencies and starts once they are closed;
// while it waits they are not read again every pass.
func TestDependenciesGateDispatch(t *testing.T) {
	x := newHarness(t, nil)
	dt := withDeps(x)
	openIssue(x, "1")
	openIssue(x, "2")
	dt.deps["2"] = []tracker.Dep{{Ref: "#1", Key: "1"}}
	x.reconcile()
	one, two := x.e.St.Items["issue-1"], x.e.St.Items["issue-2"]
	if one.Worker == "" || two.Worker != "" || strings.Join(two.BlockedBy, ",") != "#1" {
		t.Fatalf("#1 %+v\n#2 %+v", one, two)
	}
	if o := unworked(x, "2"); o.Class != openDeps || o.Why != "waits for #1" {
		t.Fatalf("sup status: %+v", o)
	}
	reads := dt.reads
	x.reconcile()
	x.reconcile()
	if dt.reads != reads {
		t.Fatalf("dependencies read again while #1 is open: %d → %d", reads, dt.reads)
	}
	closeIssue(x, "1")
	x.reconcile()
	if two.Worker == "" || len(two.BlockedBy) != 0 {
		t.Fatalf("#2 did not start after #1 closed: %+v", two)
	}
}

// A dependency that nothing will finish, or a circle of them, is a decision
// for the coordinator.
func TestDependencyProblemsAreAsked(t *testing.T) {
	x := newHarness(t, nil)
	dt := withDeps(x)
	openIssue(x, "1", "backlog")
	openIssue(x, "2")
	openIssue(x, "3")
	openIssue(x, "4")
	dt.deps["2"] = []tracker.Dep{{Ref: "#1", Key: "1"}}
	dt.deps["3"] = []tracker.Dep{{Ref: "#4", Key: "4"}}
	dt.deps["4"] = []tracker.Dep{{Ref: "#3", Key: "3"}}
	x.reconcile()
	x.c.add(pendingGrace)
	x.reconcile()
	q := msgsWith(x, state.MsgQuestion, "not worked on")
	if len(q) != 1 {
		t.Fatalf("questions: %+v", q)
	}
	for _, want := range []string{"#2", "waits for #1, which is parked (label `backlog`)", "dependency cycle: #3 → #4 → #3", "dependency cycle: #4 → #3 → #4"} {
		if !strings.Contains(q[0].Text, want) {
			t.Errorf("question lacks %q:\n%s", want, q[0].Text)
		}
	}
	for _, k := range []string{"2", "3", "4"} {
		if it := x.e.St.Items["issue-"+k]; it.Worker != "" {
			t.Errorf("#%s dispatched though it waits", k)
		}
	}
	// the ways out: remove the dependency, close an issue of the cycle
	dt.deps["2"] = nil
	x.c.add(depRecheckAsk)
	x.reconcile()
	if it := x.e.St.Items["issue-2"]; it.Worker == "" {
		t.Fatalf("#2 still waits after its dependency was removed: %+v", it)
	}
	closeIssue(x, "3")
	x.reconcile()
	if it := x.e.St.Items["issue-4"]; it.Worker == "" {
		t.Fatalf("#4 still waits after #3 was closed: %+v", it)
	}
	x.c.add(pendingGrace)
	x.reconcile()
	for _, m := range msgsWith(x, state.MsgQuestion, "not worked on") {
		if m.Closed.IsZero() {
			t.Fatalf("question still open: %s", m.Text)
		}
	}
}

// Reading dependencies that keeps failing holds the issue back and, after a
// few tries, asks the coordinator; it never dispatches on a failed read.
func TestDependencyReadFailures(t *testing.T) {
	x := newHarness(t, nil)
	dt := withDeps(x)
	openIssue(x, "6")
	x.reconcile() // a read that works: the tracker can read dependencies
	fd := &failingDeps{depTracker: dt, fail: map[string]bool{"7": true}, err: errors.New("gt: connection refused")}
	x.e.Tracker = fd
	openIssue(x, "7")
	x.reconcile()
	if o := unworked(x, "7"); o.Key != "" {
		t.Fatalf("one failed read is not yet the coordinator's: %+v", o)
	}
	if o := x.e.lastOpen[1]; o.Why != "its dependencies could not be read, tried again" || o.Detail != " (1): gt: connection refused" {
		t.Fatalf("after one failure: %+v", o)
	}
	for range depFailAsk - 1 {
		x.reconcile()
	}
	if it := x.e.St.Items["issue-7"]; it.Worker != "" || it.DepFails != depFailAsk {
		t.Fatalf("%+v", it)
	}
	x.c.add(pendingGrace)
	x.reconcile()
	if len(msgsWith(x, state.MsgQuestion, "its dependencies cannot be read: gt: connection refused. To go on: `sup spawn coder --issue 7`")) != 1 {
		t.Fatalf("not asked: %+v", x.e.St.Messages)
	}
	if !x.e.depsOn() {
		t.Fatal("one issue failing while the tracker works turned dependencies off")
	}
	fd.fail = nil
	x.reconcile()
	if it := x.e.St.Items["issue-7"]; it.Worker == "" {
		t.Fatalf("not dispatched once the read works: %+v", it)
	}
}

// `sup spawn --issue` is the coordinator's call: it does not wait for the
// dependencies.
func TestSpawnSkipsDependencies(t *testing.T) {
	x := newHarness(t, noDispatch)
	dt := withDeps(x)
	openIssue(x, "1")
	openIssue(x, "2")
	dt.deps["2"] = []tracker.Dep{{Ref: "#1", Key: "1"}}
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "coder", Issue: "2"}); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	if it := x.e.St.Items["issue-2"]; it.Worker == "" {
		t.Fatalf("spawned issue waits for its dependency: %+v", it)
	}
}

// A dependency in another repository, and a waiting label, come back to the
// coordinator after wait_label; a long hold after stale_claim.
func TestLongWaitsAreAsked(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Timing.WaitLabel.Duration = 48 * time.Hour })
	dt := withDeps(x)
	openIssue(x, "1")
	dt.deps["1"] = []tracker.Dep{{Ref: "other/lib#9", State: "open"}}
	openIssue(x, "2", "question")
	openIssue(x, "3")
	x.reconcile()
	if o := unworked(x, "1"); o.Class != openWaiting || !strings.Contains(o.Why, "other/lib#9 in another repository") {
		t.Fatalf("#1: %+v", o)
	}
	if _, err := x.e.Hold(context.Background(), "issue-3", true, "waiting for the API key"); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	if o := unworked(x, "2"); o.Class != openWaiting {
		t.Fatalf("#2: %+v", o)
	}
	x.c.add(7 * time.Hour)
	x.reconcile()
	q := msgsWith(x, state.MsgQuestion, "not worked on")
	if len(q) != 1 || !strings.Contains(q[0].Text, "#3") || !strings.Contains(q[0].Text, "held: waiting for the API key for 7h") || strings.Contains(q[0].Text, "#2") {
		t.Fatalf("after 7h: %+v", q)
	}
	x.c.add(time.Minute)
	x.reconcile()
	x.reconcile()
	if q := msgsWith(x, state.MsgQuestion, "not worked on"); len(q) != 1 || !q[0].Closed.IsZero() {
		t.Fatalf("the question was sent again only because time passed: %d", len(q))
	}
	x.c.add(48 * time.Hour)
	x.reconcile()
	q = msgsWith(x, state.MsgQuestion, "not worked on")
	last := q[len(q)-1].Text
	if !strings.Contains(last, "#1") || !strings.Contains(last, "#2") || !strings.Contains(last, "label `question` for 2d") {
		t.Fatalf("after wait_label: %s", last)
	}
	if _, err := x.e.Hold(context.Background(), "issue-3", false, ""); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	q = msgsWith(x, state.MsgQuestion, "not worked on")
	if it := x.e.St.Items["issue-3"]; it.Worker == "" || strings.Contains(q[len(q)-1].Text, "#3") {
		t.Fatalf("unhold: %+v\n%s", it, q[len(q)-1].Text)
	}
}

// A blocked issue at the head of the queue does not hold up the next one,
// and issues beyond the free slots are not read yet.
func TestBlockedHeadDoesNotStarve(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Limits.MaxAgents = 1 })
	dt := withDeps(x)
	openIssue(x, "1")
	openIssue(x, "2")
	openIssue(x, "3")
	dt.deps["1"] = []tracker.Dep{{Ref: "#3", Key: "3"}}
	x.reconcile()
	if one, two := x.e.St.Items["issue-1"], x.e.St.Items["issue-2"]; one.Worker != "" || two.Worker == "" {
		t.Fatalf("#1 %+v\n#2 %+v", one, two)
	}
	if dt.reads != 2 {
		t.Fatalf("dependency reads: %d, want 2 (#1 and #2; #3 waits for a slot)", dt.reads)
	}
}

// A tracker CLI too old for dependencies does not stop the team: issues go
// out without waiting, the coordinator is told once, and it is tried again
// later.
func TestOldCLIDispatchesWithoutDependencies(t *testing.T) {
	x := newHarness(t, nil)
	dt := withDeps(x)
	dt.err = fmt.Errorf("%w (gh has no \"blockedBy\" field: upgrade gh): Unknown JSON field", tracker.ErrDepsUnsupported)
	openIssue(x, "1")
	openIssue(x, "2")
	x.reconcile()
	x.reconcile()
	for _, k := range []string{"1", "2"} {
		if it := x.e.St.Items["issue-"+k]; it.Worker == "" {
			t.Fatalf("#%s not dispatched: %+v", k, it)
		}
	}
	if dt.reads != 1 || len(msgsWith(x, state.MsgFYI, "Dependencies (\"blocked by\") cannot be read")) != 1 {
		t.Fatalf("reads %d, messages %+v", dt.reads, x.e.St.Messages)
	}
	openIssue(x, "3")
	x.c.add(depsRetry)
	x.reconcile()
	if dt.reads != 2 {
		t.Fatalf("not tried again after %s: %d reads", depsRetry, dt.reads)
	}
}

// Other people's issues are counted in the idle notice, not listed.
func TestIdleNoticeCountsOthersIssues(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Tracker.Authors = []string{"me"} })
	openIssue(x, "1")
	openIssue(x, "2")
	x.reconcile()
	idle := msgsWith(x, state.MsgFYI, "No work left")
	if len(idle) != 1 || !strings.Contains(idle[0].Text, "not ours: 2 issue(s), see `sup status`") || strings.Contains(idle[0].Text, "#1") {
		t.Fatalf("idle notice: %+v", idle)
	}
}

// When reads fail for several issues and none works, whatever the error
// says, the tracker is down for dependencies: the team goes on, issues known
// to wait keep waiting, and the coordinator is told. One issue failing alone
// stays held.
func TestDependenciesDownForTheRepo(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Limits.MaxAgents = 10 })
	dt := &failingDeps{depTracker: withDeps(x), fail: map[string]bool{}, err: errors.New("HTTP 500")}
	x.e.Tracker = dt
	openIssue(x, "1")
	openIssue(x, "2")
	openIssue(x, "3")
	openIssue(x, "4")
	openIssue(x, "9")
	dt.deps["4"] = []tracker.Dep{{Ref: "#9", Key: "9"}}
	dt.fail["1"] = true
	x.reconcile()
	x.c.add(depsDownAfter)
	x.reconcile()
	if it := x.e.St.Items["issue-1"]; it.Worker != "" || x.e.St.Items["issue-2"].Worker == "" {
		t.Fatalf("one issue failing alone: #1 %+v", it)
	}
	if hasMsg(x, state.MsgFYI, "cannot be read from the") {
		t.Fatal("one issue failing was taken for the tracker")
	}
	dt.depTracker.err = errors.New("HTTP 404: dependencies are disabled for this repository")
	openIssue(x, "5")
	openIssue(x, "6")
	openIssue(x, "7")
	x.reconcile()
	if it := x.e.St.Items["issue-5"]; it.Worker != "" {
		t.Fatalf("dispatched at the first failures: %+v", it)
	}
	x.c.add(depsDownAfter) // no hour's wait after the last read that worked
	x.reconcile()
	for _, k := range []string{"1", "5", "6", "7"} {
		if it := x.e.St.Items["issue-"+k]; it.Worker == "" {
			t.Fatalf("#%s not dispatched once the tracker is down for dependencies: %+v", k, it)
		}
	}
	if it := x.e.St.Items["issue-4"]; it.Worker != "" {
		t.Fatalf("#4 was known to wait for #9, but started: %+v", it)
	}
	if len(msgsWith(x, state.MsgFYI, "cannot be read from the fake tracker: HTTP")) != 1 {
		t.Fatalf("coordinator not told: %+v", x.e.St.Messages)
	}
}

// failingDeps fails the reads of some issues only, with err.
type failingDeps struct {
	*depTracker
	fail map[string]bool
	err  error
}

func (f *failingDeps) BlockedBy(ctx context.Context, key string) ([]tracker.Dep, error) {
	deps, err := f.depTracker.BlockedBy(ctx, key)
	if f.fail[key] {
		return nil, f.err
	}
	return deps, err
}

// A repo with one issue to read: every read failing is enough.
func TestDependenciesDownWithOneIssue(t *testing.T) {
	x := newHarness(t, nil)
	dt := withDeps(x)
	dt.err = errors.New("HTTP 404: dependencies are disabled")
	openIssue(x, "388")
	x.reconcile()
	x.reconcile()
	if it := x.e.St.Items["issue-388"]; it.Worker != "" {
		t.Fatalf("dispatched before the failures lasted %s (a short outage): %+v", depsDownAfter, it)
	}
	x.c.add(depsDownAfter)
	x.reconcile()
	if it := x.e.St.Items["issue-388"]; it.Worker == "" || !hasMsg(x, state.MsgFYI, "cannot be read from the fake tracker") {
		t.Fatalf("the only issue waits for a tracker that cannot read dependencies: %+v", it)
	}
}

// While dependencies cannot be read, an issue known to wait starts once
// what it waits for has left the open list.
func TestKnownWaitEndsWhileDepsDown(t *testing.T) {
	x := newHarness(t, nil)
	dt := withDeps(x)
	openIssue(x, "4")
	openIssue(x, "9")
	dt.deps["4"] = []tracker.Dep{{Ref: "#9", Key: "9"}, {Ref: "other/lib#2", State: "open"}}
	x.reconcile()
	dt.err = fmt.Errorf("%w: old gh", tracker.ErrDepsUnsupported)
	openIssue(x, "5")
	x.reconcile()
	if x.e.depsOn() {
		t.Fatal("dependencies still read")
	}
	closeIssue(x, "9")
	x.reconcile()
	if it := x.e.St.Items["issue-4"]; strings.Join(it.BlockedBy, ",") != "other/lib#2" {
		t.Fatalf("#9 closed, but #4 still waits for it: %+v", it.BlockedBy)
	}
	dt.deps["4"] = []tracker.Dep{{Ref: "#9", Key: "9"}}
	x.e.mu.Lock()
	x.e.St.Items["issue-4"].BlockedBy = []string{"#9"}
	x.e.mu.Unlock()
	x.reconcile()
	if it := x.e.St.Items["issue-4"]; it.Worker == "" {
		t.Fatalf("#4 did not start after #9 closed: %+v", it)
	}
}

// In a quiet repo, one issue whose own read fails does not turn dependencies
// off: an issue read before still reads, so the problem is that issue's.
func TestOneBrokenIssueKeepsDependencies(t *testing.T) {
	x := newHarness(t, nil)
	dt := &failingDeps{depTracker: withDeps(x), fail: map[string]bool{"2": true}, err: errors.New("dependency other/gone#1: HTTP 404")}
	x.e.Tracker = dt
	openIssue(x, "1")
	x.reconcile()
	x.c.add(2 * time.Hour)
	openIssue(x, "2")
	x.reconcile()
	x.c.add(3 * time.Minute)
	x.reconcile()
	if !x.e.depsOn() || x.e.St.Items["issue-2"].Worker != "" {
		t.Fatalf("one broken issue turned dependencies off: %+v", x.e.St.Items["issue-2"])
	}
	openIssue(x, "3")
	openIssue(x, "4")
	dt.deps["3"] = []tracker.Dep{{Ref: "#4", Key: "4"}}
	x.reconcile()
	if it := x.e.St.Items["issue-3"]; it.Worker != "" {
		t.Fatalf("#3 waits for open #4 but started: %+v", it)
	}
	if hasMsg(x, state.MsgFYI, "cannot be read from the") {
		t.Fatal("told the coordinator the tracker cannot read dependencies")
	}
}

// A control that is broken itself is not taken for the tracker: another one
// is tried. After an hour off, a tracker still down is off again at once.
func TestBrokenControlAndRetry(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Limits.MaxAgents = 10 })
	dt := &failingDeps{depTracker: withDeps(x), fail: map[string]bool{}, err: errors.New("dependency other/gone#1: HTTP 404")}
	x.e.Tracker = dt
	openIssue(x, "1")
	x.reconcile()
	x.c.add(time.Minute)
	openIssue(x, "2")
	x.reconcile() // #2 is the newest control
	dt.fail["2"], dt.fail["3"] = true, true
	openIssue(x, "3")
	x.reconcile()
	x.c.add(depsDownAfter)
	x.reconcile()
	if !x.e.depsOn() || x.e.St.Items["issue-3"].Worker != "" {
		t.Fatalf("a broken control was taken for the tracker: %+v", x.e.St.Items["issue-3"])
	}
	dt.depTracker.err = errors.New("HTTP 401")
	openIssue(x, "4")
	x.reconcile()
	x.c.add(depsDownAfter)
	x.reconcile()
	if x.e.depsOn() {
		t.Fatal("every read failing did not turn dependencies off")
	}
	x.c.add(depsRetry)
	openIssue(x, "5")
	x.reconcile()
	if x.e.depsOn() || x.e.St.Items["issue-5"].Worker == "" {
		t.Fatalf("after the retry the issue waited out another %s: %+v", depsDownAfter, x.e.St.Items["issue-5"])
	}
}
