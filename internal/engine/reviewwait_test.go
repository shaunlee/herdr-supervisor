package engine

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// prOpened dispatches issue 1 and registers its PR #10.
func prOpened(t *testing.T, x *harness) *state.Item {
	t.Helper()
	openIssue(x, "1")
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", HeadSHA: "abc123"}
	x.report(t, it.Worker, EvPR, 10, "opened")
	return it
}

func questionFrom(x *harness, agent string) *state.Message {
	for _, m := range x.e.St.OpenMessages() {
		if m.From == agent && m.Kind == state.MsgQuestion && m.NeedsReply {
			return m
		}
	}
	return nil
}

func itemView(x *harness, id string) ItemView {
	for _, v := range x.e.Status().Items {
		if v.ID == id {
			return v
		}
	}
	return ItemView{}
}

// A worker that asks before it reports its PR (the owner confirms first) has
// no reviewer on the PR until the answer is in.
func TestQuestionBeforePRHoldsTheReview(t *testing.T) {
	x := newHarness(t, nil)
	openIssue(x, "1")
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	dev := it.Worker
	if _, err := x.e.Ask(ctx0, dev, "the owner's page is at shots/index.html: may it be merged like this?"); err != nil {
		t.Fatal(err)
	}
	q := questionFrom(x, dev)
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", HeadSHA: "abc123"}
	out := x.report(t, dev, EvPR, 10, "opened")
	mustContain(t, out, "question #")
	x.reconcile()
	if it.Reviewer != "" {
		t.Fatalf("PR reviewed while the worker's question waits: reviewer %s", it.Reviewer)
	}
	mustContain(t, itemView(x, it.ID).Held, "question #")

	x.h.setStatus(dev, "done")
	x.poll()
	if _, err := x.e.Answer(ctx0, q.ID, "the owner confirms"); err != nil {
		t.Fatal(err)
	}
	mustContain(t, x.h.lastPrompt(dev), "end your turn")
	x.reconcile()
	if it.Reviewer != "" {
		t.Fatalf("reviewed while the worker acts on the answer: %s", it.Reviewer)
	}
	mustContain(t, itemView(x, it.ID).Held, "acting on the answer")
	x.poll() // its status still from before the answer: not the end of its turn
	x.reconcile()
	if it.Reviewer != "" {
		t.Fatalf("reviewed before the worker took up the answer: %s", it.Reviewer)
	}
	sent := x.h.promptCount(dev)
	drainKicks(x)
	turnEnds(x, dev)
	mustKick(t, x)
	x.reconcile()
	if it.Reviewer == "" {
		t.Fatal("no reviewer once the worker ended its turn after the answer")
	}
	x.c.add(5 * time.Minute)
	x.poll()
	if n := x.h.promptCount(dev) - sent; n != 0 {
		t.Fatalf("the worker with nothing to change was nudged %d times", n)
	}
	if v := itemView(x, it.ID).Held; v != "" {
		t.Fatalf("status still says the review waits: %q", v)
	}
}

// A question that comes while a reviewer is on the PR sends the reviewer
// away (it could merge before the answer), and a new one starts once the
// question is closed, whether by `sup ask` or by progress the supervisor
// did not expect.
func TestQuestionDuringReviewReleasesTheReviewer(t *testing.T) {
	for _, how := range []string{"ask", "progress"} {
		t.Run(how, func(t *testing.T) {
			x := newHarness(t, nil)
			it := prOpened(t, x)
			dev := it.Worker
			x.reconcile()
			rv := it.Reviewer
			if rv == "" {
				t.Fatal("no reviewer")
			}
			if how == "ask" {
				if _, err := x.e.Ask(ctx0, dev, "the owner's page is ready: shots/index.html"); err != nil {
					t.Fatal(err)
				}
			} else {
				x.report(t, dev, EvProgress, 0, "the owner's page is ready: shots/index.html")
			}
			q := questionFrom(x, dev)
			if q == nil {
				t.Fatal("no question")
			}
			mustContain(t, q.Text, "was released")
			if it.Reviewer != "" || x.e.St.Agents[rv] != nil {
				t.Fatalf("reviewer %s still on the PR (item reviewer %q)", rv, it.Reviewer)
			}
			x.reconcile()
			if it.Reviewer != "" {
				t.Fatalf("a reviewer started while the question waits: %s", it.Reviewer)
			}
			drainKicks(x)
			if _, err := x.e.Ack(q.ID); err != nil {
				t.Fatal(err)
			}
			mustKick(t, x)
			x.reconcile()
			if it.Reviewer == "" {
				t.Fatal("no reviewer once the question was closed")
			}
		})
	}
}

// A reviewer starting when the question comes is not wanted either.
func TestQuestionCancelsAReviewerBeingStarted(t *testing.T) {
	x := newHarness(t, nil)
	it := prOpened(t, x)
	dev := it.Worker
	x.reconcile()
	rv := x.e.St.Agents[it.Reviewer]
	rv.Ready = false
	if _, err := x.e.Ask(ctx0, dev, "may the owner look first?"); err != nil {
		t.Fatal(err)
	}
	if it.Reviewer != "" {
		t.Fatalf("the reviewer being started is still wanted: %s", it.Reviewer)
	}
}

// The question holds the review even when its worker is gone meanwhile.
func TestQuestionHoldsTheReviewAfterItsWorkerWent(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.AutoReview = false })
	it := prOpened(t, x)
	dev := it.Worker
	if _, err := x.e.Ask(ctx0, dev, "may the owner look first?"); err != nil {
		t.Fatal(err)
	}
	x.e.mu.Lock()
	x.e.release(ctx0, x.e.St.Agents[dev], "test")
	x.e.mu.Unlock()
	x.e.Cfg.Policy.AutoReview = true
	x.reconcile()
	if it.Reviewer != "" {
		t.Fatalf("reviewed while the question of its gone worker waits: %s", it.Reviewer)
	}
}

// With auto_review off, the coordinator cannot start a reviewer by hand
// while the question waits, and is told which one to answer.
func TestSpawnReviewerWaitsForTheQuestion(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.AutoReview = false })
	it := prOpened(t, x)
	if _, err := x.e.Ask(ctx0, it.Worker, "may the owner look first?"); err != nil {
		t.Fatal(err)
	}
	q := questionFrom(x, it.Worker)
	refused := func(req SpawnReq) {
		t.Helper()
		_, err := x.e.Spawn(ctx0, req)
		if err == nil || !strings.Contains(err.Error(), "question #") {
			t.Fatalf("spawn %+v: %v", req, err)
		}
	}
	refused(SpawnReq{Role: "reviewer", PR: 10})
	x.e.mu.Lock()
	x.e.release(ctx0, x.e.St.Agents[it.Worker], "test") // --issue needs an item without workers
	x.e.mu.Unlock()
	refused(SpawnReq{Role: "reviewer", Issue: "1"})
	if _, err := x.e.Answer(ctx0, q.ID, "yes"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.e.Spawn(ctx0, SpawnReq{Role: "reviewer", PR: 10}); err != nil {
		t.Fatal(err)
	}
}

// A reviewer's own question does not stop its review.
func TestReviewerQuestionKeepsTheReview(t *testing.T) {
	x := newHarness(t, nil)
	it := prOpened(t, x)
	x.reconcile()
	rv := it.Reviewer
	if _, err := x.e.Ask(ctx0, rv, "is the flaky test known?"); err != nil {
		t.Fatal(err)
	}
	if it.Reviewer != rv || x.e.St.Agents[rv] == nil {
		t.Fatalf("the reviewer's own question sent it away: %q", it.Reviewer)
	}
	if q := questionFrom(x, rv); q == nil || q.HoldsReview {
		t.Fatalf("reviewer's question holds the review: %+v", q)
	}
}

func drainKicks(x *harness) {
	for len(x.e.kick) > 0 {
		<-x.e.kick
	}
}

// mustKick: the daemon reconciles now, not at its next tick.
func mustKick(t *testing.T, x *harness) {
	t.Helper()
	if len(x.e.kick) == 0 {
		t.Fatal("closing the question did not kick dispatch")
	}
}

func reviewAsk(x *harness) *state.Message {
	for _, m := range x.e.St.OpenMessages() {
		if m.ItemID == "issue-1" && strings.Contains(m.Text, "is ready for review") {
			return m
		}
	}
	return nil
}

// With auto_review off, the coordinator is asked to start the reviewer once
// the question is closed, however it is closed.
func TestAutoReviewOffAsksForTheReviewAfterTheQuestion(t *testing.T) {
	for _, how := range []string{"answer", "ack", "escalate+unhold"} {
		t.Run(how, func(t *testing.T) {
			x := newHarness(t, func(c *config.Config) { c.Policy.AutoReview = false })
			openIssue(x, "1")
			x.reconcile()
			it := x.e.St.Items["issue-1"]
			dev := it.Worker
			if _, err := x.e.Ask(ctx0, dev, "may the owner look first?"); err != nil {
				t.Fatal(err)
			}
			q := questionFrom(x, dev)
			x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", HeadSHA: "abc123"}
			x.report(t, dev, EvPR, 10, "opened")
			x.reconcile()
			if m := reviewAsk(x); m != nil {
				t.Fatalf("asked for a review while the question waits: %s", m.Text)
			}
			var err error
			switch how {
			case "answer":
				_, err = x.e.Answer(ctx0, q.ID, "yes")
			case "ack":
				_, err = x.e.Ack(q.ID)
			default:
				// the coordinator's order: escalate, pass on the answer, unhold
				if _, err = x.e.Escalate(ctx0, fmt.Sprint(q.ID), "the owner has to look"); err != nil {
					t.Fatal(err)
				}
				if _, err = x.e.Answer(ctx0, q.ID, "yes"); err == nil {
					turnEnds(x, dev)
					x.reconcile()
					if m := reviewAsk(x); m != nil {
						t.Fatalf("asked for a review of a held item: %s", m.Text)
					}
					_, err = x.e.Hold(ctx0, it.ID, false, "")
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if how == "answer" {
				x.reconcile()
				if m := reviewAsk(x); m != nil {
					t.Fatalf("asked for a review while the worker acts on the answer: %s", m.Text)
				}
				turnEnds(x, dev)
			}
			x.reconcile()
			if reviewAsk(x) == nil {
				t.Fatal("the coordinator was not asked to start a reviewer")
			}
			x.reconcile()
			n := 0
			for _, m := range x.e.St.Messages {
				if strings.Contains(m.Text, "is ready for review") {
					n++
				}
			}
			if n != 1 {
				t.Fatalf("asked %d times", n)
			}
		})
	}
}

// A reviewer that only waits for fixes merges nothing: a question then
// keeps it. Answered before the push, the same reviewer re-reviews; a push
// while the question waits is not reviewed until it is answered.
func TestQuestionWhileFixingKeepsTheReviewer(t *testing.T) {
	for _, pushFirst := range []bool{false, true} {
		t.Run(fmt.Sprint("pushFirst=", pushFirst), func(t *testing.T) {
			x := newHarness(t, nil)
			it := prOpened(t, x)
			dev := it.Worker
			x.reconcile()
			rv := it.Reviewer
			x.report(t, rv, EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad")
			if _, err := x.e.Ask(ctx0, dev, "should the owner see the fix first?"); err != nil {
				t.Fatal(err)
			}
			q := questionFrom(x, dev)
			if it.Reviewer != rv || x.e.St.Agents[rv] == nil {
				t.Fatalf("the reviewer waiting for fixes was sent away: %q", it.Reviewer)
			}
			x.tr.prs[10].HeadSHA = "def456"
			if !pushFirst {
				if _, err := x.e.Answer(ctx0, q.ID, "no"); err != nil {
					t.Fatal(err)
				}
				x.report(t, dev, EvPushed, 10, "fixed")
				if it.Reviewer != rv {
					t.Fatalf("re-review went to %q, not %s", it.Reviewer, rv)
				}
				mustContain(t, x.h.lastPrompt(rv), "pushed fixes")
				return
			}
			out := x.report(t, dev, EvPushed, 10, "fixed")
			mustContain(t, out, "question #")
			if it.Reviewer != "" || x.e.St.Agents[rv] != nil {
				t.Fatalf("a push while the question waits went to review: reviewer %q", it.Reviewer)
			}
			x.reconcile()
			if it.Reviewer != "" {
				t.Fatalf("reviewed while the question waits: %s", it.Reviewer)
			}
			if _, err := x.e.Answer(ctx0, q.ID, "no"); err != nil {
				t.Fatal(err)
			}
			turnEnds(x, dev)
			x.reconcile()
			if it.Reviewer == "" {
				t.Fatal("no reviewer once the question was settled")
			}
		})
	}
}

// Before its PR there is no review to hold: asking for a reviewer then gets
// the usual answer about the next step.
func TestSpawnReviewerBeforeThePRIsNoReviewWait(t *testing.T) {
	x := newHarness(t, nil)
	openIssue(x, "1")
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if _, err := x.e.Ask(ctx0, it.Worker, "which library?"); err != nil {
		t.Fatal(err)
	}
	x.e.mu.Lock()
	x.e.release(ctx0, x.e.St.Agents[it.Worker], "test")
	x.e.mu.Unlock()
	_, err := x.e.Spawn(ctx0, SpawnReq{Role: "reviewer", Issue: "1"})
	if err == nil || !strings.Contains(err.Error(), "next step needs") {
		t.Fatalf("spawn: %v", err)
	}
}

// turnEnds: the worker goes idle and stays so past the grace.
func turnEnds(x *harness, agent string) {
	x.h.setStatus(agent, "working")
	x.poll()
	x.h.setStatus(agent, "done")
	x.poll()
	x.c.add(2 * time.Minute)
	x.poll()
}

// answered sets up a PR whose reviewer went for the worker's question, and
// answers it; the worker is at work on the answer.
func answered(t *testing.T, x *harness, answer string) (*state.Item, string) {
	t.Helper()
	it := prOpened(t, x)
	dev := it.Worker
	x.reconcile()
	if _, err := x.e.Ask(ctx0, dev, "the owner's page is ready: shots/index.html"); err != nil {
		t.Fatal(err)
	}
	q := questionFrom(x, dev)
	if _, err := x.e.Answer(ctx0, q.ID, answer); err != nil {
		t.Fatal(err)
	}
	x.h.setStatus(dev, "working")
	x.poll()
	return it, dev
}

// An answer that asks for changes: the PR is reviewed only once they are
// pushed, at the pushed head.
func TestAnswerWithChangesIsReviewedAfterThePush(t *testing.T) {
	x := newHarness(t, nil)
	it, dev := answered(t, x, "needs changes: also show mul(-2, -3)")
	mustContain(t, x.h.lastPrompt(dev), "sup report pushed")
	x.c.add(2 * time.Minute)
	x.poll()
	x.reconcile()
	if it.Reviewer != "" {
		t.Fatalf("reviewed before the changes were pushed: %s", it.Reviewer)
	}
	if _, err := x.e.Spawn(ctx0, SpawnReq{Role: "reviewer", PR: 10}); err == nil || !strings.Contains(err.Error(), "acting on the answer") {
		t.Fatalf("spawn while the worker acts on the answer: %v", err)
	}
	// a rejected report (nothing new pushed) leaves it waiting
	if _, err := x.e.Report(ctx0, dev, EvPushed, 10, "changed"); err == nil {
		t.Fatal("a push of the reviewed head was accepted")
	}
	x.reconcile()
	if it.Reviewer != "" {
		t.Fatalf("reviewed after a rejected report: %s", it.Reviewer)
	}
	x.tr.prs[10].HeadSHA = "def456"
	x.report(t, dev, EvPushed, 10, "added mul(-2, -3)")
	x.reconcile()
	if it.Reviewer == "" || it.ReviewSHA != "def456" {
		t.Fatalf("reviewer %q at %q, want one at the pushed head", it.Reviewer, it.ReviewSHA)
	}
}

// Asking again after the answer: the new question holds the PR.
func TestAskingAgainAfterTheAnswerHoldsTheReview(t *testing.T) {
	x := newHarness(t, nil)
	it, dev := answered(t, x, "needs changes")
	if _, err := x.e.Ask(ctx0, dev, "changed: please confirm again"); err != nil {
		t.Fatal(err)
	}
	turnEnds(x, dev)
	x.reconcile()
	if it.Reviewer != "" {
		t.Fatalf("reviewed while the second question waits: %s", it.Reviewer)
	}
}

// A worker that goes while acting on the answer holds nothing.
func TestAnswerTurnEndsWithItsWorker(t *testing.T) {
	x := newHarness(t, nil)
	it, dev := answered(t, x, "confirmed")
	x.e.mu.Lock()
	x.e.release(ctx0, x.e.St.Agents[dev], "test")
	x.e.mu.Unlock()
	x.reconcile()
	if it.Reviewer == "" {
		t.Fatal("no reviewer after the worker acting on the answer went")
	}
}

// Unholding an item whose worker's question was escalated settles nothing:
// only the answer (or an ack) does, and the coordinator is reminded of it.
func TestUnholdLeavesTheWorkersQuestion(t *testing.T) {
	x := newHarness(t, nil)
	it := prOpened(t, x)
	dev := it.Worker
	if _, err := x.e.Ask(ctx0, dev, "may the owner look first?"); err != nil {
		t.Fatal(err)
	}
	q := questionFrom(x, dev)
	if _, err := x.e.Escalate(ctx0, fmt.Sprint(q.ID), "the owner has to look"); err != nil {
		t.Fatal(err)
	}
	out, err := x.e.Hold(ctx0, it.ID, false, "")
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, out, fmt.Sprintf("sup answer %d", q.ID))
	if !q.Closed.IsZero() || q.Escalated {
		t.Fatalf("unhold settled the question: closed %v, escalated %v", q.Closed, q.Escalated)
	}
	x.reconcile()
	if it.Reviewer != "" {
		t.Fatalf("reviewed with no answer passed on: %s", it.Reviewer)
	}
	if _, err := x.e.Answer(ctx0, q.ID, "the owner confirms"); err != nil {
		t.Fatal(err)
	}
	turnEnds(x, dev)
	x.reconcile()
	if it.Reviewer == "" {
		t.Fatal("no reviewer once the answer was passed on and acted on")
	}
}

// Once the PR is merged, a worker's question holds no review, and nobody is
// told one waits.
func TestQuestionAfterTheMergeHoldsNoReview(t *testing.T) {
	x := newHarness(t, nil)
	it := prOpened(t, x)
	dev := it.Worker
	x.reconcile()
	x.tr.prs[10].State = "merged"
	x.report(t, it.Reviewer, EvMerged, 10, "merged")
	if _, err := x.e.Ask(ctx0, dev, "the owner never saw the page: what now?"); err != nil {
		t.Fatal(err)
	}
	q := questionFrom(x, dev)
	if strings.Contains(q.Text, "not reviewed") {
		t.Fatalf("a merged PR is said to wait for review:\n%s", q.Text)
	}
	if v := itemView(x, it.ID).Held; v != "" {
		t.Fatalf("status of a merged PR: %q", v)
	}
	if _, err := x.e.Answer(ctx0, q.ID, "revert if the owner objects"); err != nil {
		t.Fatal(err)
	}
	if p := x.h.lastPrompt(dev); strings.Contains(p, "the PR is reviewed then") || it.AnswerTurn != "" {
		t.Fatalf("the answer treats a merged PR as reviewable (turn %q):\n%s", it.AnswerTurn, p)
	}
}
