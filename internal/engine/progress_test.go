package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// A worker the supervisor expects nothing from (its PR waits for review)
// that reports progress has something for someone to see: it reaches the
// coordinator as a question whose answer goes back to the worker, and the
// worker is not nudged while it waits.
func TestProgressWhileWaitingReachesTheCoordinator(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.AutoReview = false })
	openIssue(x, "1")
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	dev := it.Worker
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, dev, EvPR, 10, "opened")

	out := x.report(t, dev, EvProgress, 0, "screenshot page for the owner ready: shots/index.html")
	mustContain(t, out, "went to the coordinator as question #")
	var q *state.Message
	for _, m := range x.e.St.OpenMessages() {
		if m.From == dev && m.NeedsReply && strings.Contains(m.Text, "shots/index.html") {
			q = m
		}
	}
	if q == nil || q.Kind != state.MsgQuestion {
		t.Fatalf("no question for the coordinator: %+v", x.e.St.OpenMessages())
	}

	x.h.setStatus(dev, "done")
	x.poll()
	base := x.h.promptCount(dev)
	for range 3 {
		x.c.add(2 * time.Minute)
		x.poll()
	}
	if n := x.h.promptCount(dev) - base; n != 0 {
		t.Fatalf("the waiting worker was nudged %d times", n)
	}

	if _, err := x.e.Answer(ctx0, q.ID, "the owner approves the screenshots"); err != nil {
		t.Fatal(err)
	}
	mustContain(t, x.h.lastPrompt(dev), "the owner approves the screenshots")
}

// Progress in the middle of the work is only logged: no message, and a
// worker that then stops is still nudged, told that progress tells nobody.
func TestProgressMidWorkIsOnlyLogged(t *testing.T) {
	x := newHarness(t, nil)
	openIssue(x, "1")
	x.reconcile()
	dev := x.e.St.Items["issue-1"].Worker
	before := len(x.e.St.Messages)
	out := x.report(t, dev, EvProgress, 0, "step 1 of 3 done")
	mustContain(t, out, "nobody is told")
	if len(x.e.St.Messages) != before {
		t.Fatalf("mid-work progress made a message: %+v", x.e.St.Messages[before:])
	}
	x.h.setStatus(dev, "done")
	x.poll()
	base := x.h.promptCount(dev)
	x.c.add(2 * time.Minute)
	x.poll()
	if x.h.promptCount(dev) == base {
		t.Fatal("an idle worker that only reported progress was not nudged")
	}
	mustContain(t, x.h.lastPrompt(dev), "wait for someone to look at or confirm something")
}
