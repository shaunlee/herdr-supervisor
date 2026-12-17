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

// failWorker makes the worker report it cannot continue and sit idle.
func failWorker(t *testing.T, x *harness, agent string) *state.Message {
	t.Helper()
	x.report(t, agent, EvFailed, 0, "has to wait for another issue")
	x.h.setStatus(agent, "idle")
	x.poll()
	ms := msgsWith(x, state.MsgFailed, agent+" (")
	if len(ms) == 0 {
		t.Fatal("no FAILED message")
	}
	return ms[len(ms)-1]
}

func stalledAbout(x *harness, itemID string) []*state.Message {
	var out []*state.Message
	for _, m := range x.e.St.Messages {
		if m.Kind == state.MsgStalled && m.ItemID == itemID {
			out = append(out, m)
		}
	}
	return out
}

// Acking a FAILED message gives the worker nothing to do: the coordinator
// is told so, and a held item whose worker waits like that is reported
// stalled. Any item kind, not just issues.
func TestFailedWorkerIsNotLeftWaiting(t *testing.T) {
	x := newHarness(t, nil)
	out, err := x.e.Spawn(context.Background(), SpawnReq{Role: "coder", Task: "try the new renderer"})
	if err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	id := strings.Fields(out)[0]
	it := x.e.St.Items[id]
	if it == nil || it.Worker == "" {
		t.Fatalf("task not dispatched: %s %+v", out, it)
	}
	w := it.Worker
	if _, err := x.e.Hold(context.Background(), id, true, "the human looks at it"); err != nil {
		t.Fatal(err)
	}
	m := failWorker(t, x, w)
	ack, err := x.e.Ack(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, ack, w+" still waits for instructions")
	for range 3 {
		x.reconcile()
		x.c.add(5 * time.Minute)
	}
	st := stalledAbout(x, id)
	if len(st) != 1 || !strings.Contains(st[0].Text, w+" reported it cannot continue") {
		t.Fatalf("held item with a worker left waiting is not reported: %+v", st)
	}
	// told what to do: it is no longer left waiting
	st[0].Closed = x.c.now()
	if _, err := x.e.Tell(context.Background(), w, "go on with the old renderer"); err != nil {
		t.Fatal(err)
	}
	x.h.setStatus(w, "idle")
	x.poll()
	x.e.St.Agents[w].Expecting = false // it ended its turn without reporting
	x.c.add(time.Hour)
	x.reconcile()
	x.c.add(time.Hour)
	x.reconcile()
	if len(stalledAbout(x, id)) != 1 {
		t.Fatal("reported again after the coordinator told the worker what to do")
	}
}

// Holding an item whose worker reported it cannot continue lets that worker
// go: holding gives it nothing to do. A worker still at work stays.
func TestHoldReleasesFailedWorker(t *testing.T) {
	x := newHarness(t, nil)
	openIssue(x, "1")
	openIssue(x, "2")
	x.reconcile()
	one, two := x.e.St.Items["issue-1"], x.e.St.Items["issue-2"]
	failWorker(t, x, one.Worker)
	w := one.Worker
	out, err := x.e.Hold(context.Background(), "issue-1", true, "waits for the design")
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, out, w+", which reported it cannot continue")
	if x.e.St.Agents[w] != nil || one.Worker != "" || !one.Held {
		t.Fatalf("failed worker kept: %+v", one)
	}
	busy := two.Worker
	x.h.setStatus(busy, "working")
	x.poll()
	if _, err := x.e.Hold(context.Background(), "issue-2", true, "later"); err != nil {
		t.Fatal(err)
	}
	if x.e.St.Agents[busy] == nil {
		t.Fatal("a worker at work was released by hold")
	}
}

// A rejected report changes nothing, the failure mark included.
func TestRejectedReportKeepsFailed(t *testing.T) {
	x := newHarness(t, nil)
	openIssue(x, "1")
	x.reconcile()
	w := x.e.St.Items["issue-1"].Worker
	failWorker(t, x, w)
	if _, err := x.e.Report(context.Background(), w, EvPR, 0, "no number"); err == nil {
		t.Fatal("pr without a number accepted")
	}
	if x.e.St.Agents[w].Failed.IsZero() {
		t.Fatal("a rejected report cleared the failure mark")
	}
}

// A worker that finds its issue has to wait for another one is released
// by the coordinator; the issue then waits for that one (not held), and a
// new worker goes on from the branch once it is closed.
func TestReleaseWaitsForDependencies(t *testing.T) {
	x := newHarness(t, nil)
	dt := withDeps(x)
	openIssue(x, "2")
	x.reconcile()
	two := x.e.St.Items["issue-2"]
	w := two.Worker
	openIssue(x, "1", "backlog") // filed meanwhile, for later
	dt.deps["2"] = []tracker.Dep{{Ref: "#1", Key: "1"}}
	if _, err := x.e.Ack(failWorker(t, x, w).ID); err != nil {
		t.Fatal(err)
	}
	out, err := x.e.Release(context.Background(), w)
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, out, "issue-2 waits for #1")
	if two.Held || two.Worker != "" {
		t.Fatalf("after release: %+v", two)
	}
	for range 3 {
		x.reconcile()
		x.c.add(5 * time.Minute)
	}
	if two.Worker != "" {
		t.Fatalf("a new worker started while #1 is open: %+v", two)
	}
	if o := unworked(x, "2"); o.Class != openPending || !strings.Contains(o.Why, "waits for #1, which is parked") {
		t.Fatalf("sup status: %+v", o) // depChain sees it waits, not that someone works on it
	}
	if len(stalledAbout(x, "issue-2")) != 0 {
		t.Fatal("an issue waiting for its dependencies reported stalled")
	}
	closeIssue(x, "1")
	x.reconcile()
	if two.Worker == "" {
		t.Fatalf("no new worker after #1 closed: %+v", two)
	}
	p := x.h.lastPrompt(two.Worker)
	mustContain(t, p, "stopped before opening a PR, to wait for #1; that is closed now")
	mustContain(t, p, "merge origin/main in")
}

// Releasing a worker whose issue does not wait (no dependencies, or the
// coordinator's own request, or already held) holds the issue as before.
func TestReleaseHoldsWithoutDependencies(t *testing.T) {
	x := newHarness(t, nil)
	dt := withDeps(x)
	openIssue(x, "1")
	openIssue(x, "3")
	openIssue(x, "4")
	x.reconcile()
	for _, k := range []string{"3", "4"} {
		dt.deps[k] = []tracker.Dep{{Ref: "#1", Key: "1"}}
	}
	x.e.St.Items["issue-3"].Priority = true // started by `sup spawn --issue`: does not wait
	if _, err := x.e.Hold(context.Background(), "issue-4", true, "the human decides"); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"1", "3", "4"} {
		it := x.e.St.Items["issue-"+k]
		out, err := x.e.Release(context.Background(), it.Worker)
		if err != nil {
			t.Fatal(err)
		}
		if !it.Held || !strings.Contains(out, "is now held") {
			t.Errorf("#%s: %s %+v", k, out, it)
		}
	}
}

// A worker gone before its PR is replaced only once the issue's
// dependencies are read: one marked since means "not yet". Replacements
// read them even with every slot for new issues taken.
func TestReplacementWaitsForDependencies(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Limits.MaxAgents = 2 })
	dt := withDeps(x)
	openIssue(x, "2")
	openIssue(x, "3")
	x.reconcile()
	two := x.e.St.Items["issue-2"]
	x.e.Cfg.Limits.MaxAgents = 1 // #3's worker takes the only slot for new issues
	openIssue(x, "1", "backlog")
	dt.deps["2"] = []tracker.Dep{{Ref: "#1", Key: "1"}}
	delete(x.h.agents, two.Worker) // it exited
	x.poll()
	x.reconcile()
	if two.Worker != "" {
		t.Fatalf("replaced while it waits for #1: %+v", two)
	}
	dt.deps["2"] = nil
	x.c.add(depRecheck)
	x.reconcile()
	if two.Worker == "" {
		t.Fatalf("not replaced once the dependency was removed: %+v", two)
	}
}

// A replacement whose dependencies cannot be read is the coordinator's
// call after a few tries, with the command that fits its step.
func TestReplacementWithUnreadableDependencies(t *testing.T) {
	x := newHarness(t, nil)
	dt := withDeps(x)
	openIssue(x, "6")
	openIssue(x, "7")
	x.reconcile()
	seven := x.e.St.Items["issue-7"]
	seven.Role = "writer"
	x.e.Tracker = &failingDeps{depTracker: dt, fail: map[string]bool{"7": true}, err: context.DeadlineExceeded}
	delete(x.h.agents, seven.Worker)
	x.poll()
	for range depFailAsk {
		x.reconcile()
	}
	x.c.add(pendingGrace)
	x.reconcile()
	if seven.Worker != "" {
		t.Fatalf("replaced without its dependencies read: %+v", seven)
	}
	if len(msgsWith(x, state.MsgQuestion, "#7 \"issue 7\": its dependencies cannot be read: context deadline exceeded. To go on: `sup spawn writer --issue 7`")) != 1 {
		t.Fatalf("not asked: %+v", x.e.lastOpen)
	}
}

// A worker gone before its PR is replaced as before when no new issues are
// dispatched (auto_dispatch off, paused) and while the tracker cannot be
// listed: the dependencies are read, or what was read holds.
func TestReplacementWithoutNewDispatch(t *testing.T) {
	for _, c := range []struct {
		name string
		stop func(x *harness)
	}{
		{"auto_dispatch off", func(x *harness) { x.e.Cfg.Policy.AutoDispatch = false }},
		{"paused", func(x *harness) { x.e.Pause(true) }},
		{"tracker down", func(x *harness) {
			x.tr.mu.Lock()
			x.tr.listErr = errors.New("network down")
			x.tr.mu.Unlock()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newHarness(t, nil)
			withDeps(x)
			openIssue(x, "2")
			x.reconcile()
			two := x.e.St.Items["issue-2"]
			c.stop(x)
			delete(x.h.agents, two.Worker)
			x.poll()
			for range 3 {
				x.reconcile()
			}
			if two.Worker == "" {
				t.Fatalf("not replaced: %+v", two)
			}
		})
	}
}

// The coordinator's `sup spawn --issue` goes on without waiting: the new
// worker is not told that what the issue waited for is closed.
func TestForcedTakeoverIsNotToldDependencyClosed(t *testing.T) {
	x := newHarness(t, nil)
	dt := withDeps(x)
	openIssue(x, "2")
	x.reconcile()
	two := x.e.St.Items["issue-2"]
	w := two.Worker
	openIssue(x, "1", "backlog")
	dt.deps["2"] = []tracker.Dep{{Ref: "#1", Key: "1"}}
	failWorker(t, x, w)
	if _, err := x.e.Release(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "coder", Issue: "2"}); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	if two.Worker == "" {
		t.Fatalf("not started: %+v", two)
	}
	p := x.h.lastPrompt(two.Worker)
	mustContain(t, p, "to wait for #1")
	if strings.Contains(p, "closed now") {
		t.Fatalf("told #1 is closed while it is open:\n%s", p)
	}
}

// Releasing a worker closes the failure it reported once the coordinator
// has seen it: nothing about that worker is left to decide. One not yet
// delivered stays, so its reason is still read.
func TestReleaseClosesSeenFailure(t *testing.T) {
	x := newHarness(t, nil)
	openIssue(x, "1")
	openIssue(x, "2")
	x.reconcile()
	one, two := x.e.St.Items["issue-1"], x.e.St.Items["issue-2"]
	seen, unseen := failWorker(t, x, one.Worker), failWorker(t, x, two.Worker)
	seen.Delivered, unseen.Delivered = x.c.now(), time.Time{}
	for _, w := range []string{one.Worker, two.Worker} {
		if _, err := x.e.Release(context.Background(), w); err != nil {
			t.Fatal(err)
		}
	}
	if seen.Closed.IsZero() || !unseen.Closed.IsZero() {
		t.Fatalf("seen %+v\nunseen %+v", seen, unseen)
	}
}
