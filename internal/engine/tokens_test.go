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

// settle polls long enough for an idle coordinator to pass the settle and
// screen-stillness checks, so whatever is deliverable gets delivered.
func settle(x *harness) {
	for i := 0; i < 4; i++ {
		x.c.add(10 * time.Second)
		x.poll()
	}
}

func fyi(x *harness, text string) {
	x.e.mu.Lock()
	x.e.msg(state.MsgFYI, "supervisor", "", text, false)
	x.e.mu.Unlock()
}

// A plain FYI does not wake the coordinator: it waits for the next message
// that needs a decision and goes out with it, in one digest.
func TestFYIWaitsForNextDecision(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", Title: "x", State: "open"}
	x.reconcile()
	fyi(x, "PR #4 opened")
	settle(x)
	if n := x.h.promptCount("tm-coord"); n != 0 {
		t.Fatalf("a lone FYI woke the coordinator (%d prompts)", n)
	}
	if _, err := x.e.Ask(context.Background(), "tm-dev-1", "Postgres or SQLite?"); err != nil {
		t.Fatal(err)
	}
	settle(x)
	if n := x.h.promptCount("tm-coord"); n != 1 {
		t.Fatalf("want one digest, got %d prompts", n)
	}
	p := x.h.lastPrompt("tm-coord")
	mustContain(t, p, "PR #4 opened")
	mustContain(t, p, "Postgres or SQLite?")
	mustContain(t, p, "sup answer 2")
}

// Held-back FYIs go out on their own once the oldest has waited
// timing.fyi_batch, in a digest that does not invite a status check.
func TestFYIBatchFlushesAfterInterval(t *testing.T) {
	x := newHarness(t, nil)
	fyi(x, "PR #4 opened")
	x.c.add(20 * time.Minute)
	fyi(x, "PR #4 merged")
	settle(x)
	if n := x.h.promptCount("tm-coord"); n != 0 {
		t.Fatalf("delivered before fyi_batch (%d prompts)", n)
	}
	x.c.add(10 * time.Minute)
	settle(x)
	if n := x.h.promptCount("tm-coord"); n != 1 {
		t.Fatalf("want one digest after fyi_batch, got %d", n)
	}
	p := x.h.lastPrompt("tm-coord")
	mustContain(t, p, "PR #4 opened")
	mustContain(t, p, "PR #4 merged")
	mustContain(t, p, "no reply, `sup ack` or status check needed")
	if strings.Contains(p, "sup status") || strings.Contains(p, "sup inbox") {
		t.Fatalf("FYI-only digest invites a status check:\n%s", p)
	}
	for _, m := range x.e.St.Messages {
		if m.Closed.IsZero() {
			t.Fatalf("FYI #%d left open after delivery", m.ID)
		}
	}
}

// fyi_batch = 0 keeps the old behaviour: every FYI is delivered at once.
func TestFYIBatchZeroDeliversAtOnce(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Timing.FYIBatch.Duration = 0 })
	fyi(x, "PR #4 opened")
	settle(x)
	if n := x.h.promptCount("tm-coord"); n != 1 {
		t.Fatalf("want immediate delivery with fyi_batch 0, got %d prompts", n)
	}
}

// FYIs the coordinator has to act on are not held back.
func TestImmediateFYIWakesCoordinator(t *testing.T) {
	x := newHarness(t, nil)
	fyi(x, "PR #4 opened")
	x.e.mu.Lock()
	x.e.msgNow("supervisor", "", "All issues and PRs are closed.")
	x.e.mu.Unlock()
	settle(x)
	if n := x.h.promptCount("tm-coord"); n != 1 {
		t.Fatalf("immediate FYI not delivered at once (%d prompts)", n)
	}
	mustContain(t, x.h.lastPrompt("tm-coord"), "PR #4 opened") // the held-back one rides along
}

// A blocked coordinator with only held-back FYIs pending is no reason to
// bother the human.
func TestBlockedNoticeIgnoresHeldFYIs(t *testing.T) {
	x := newHarness(t, nil)
	fyi(x, "PR #4 opened")
	x.h.setStatus("tm-coord", "blocked")
	x.poll()
	x.c.add(20 * time.Minute)
	x.e.mu.Lock()
	x.e.channelWatchdog(context.Background(), x.c.now())
	x.e.mu.Unlock()
	if n := len(x.h.notes); n != 0 {
		t.Fatalf("human notified about held-back FYIs: %v", x.h.notes)
	}
}

// The reviewer that did the last round re-reviews only what changed since
// the commit it reviewed.
func TestReReviewIsIncremental(t *testing.T) {
	x := newHarness(t, nil)
	reviewWithHead(t, x, "aaaa1111")
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad")
	x.tr.prs[10].HeadSHA = "cccc3333"
	x.report(t, "tm-dev-1", EvPushed, 10, "fixed")
	p := x.h.lastPrompt("tm-rev-1")
	mustContain(t, p, "Re-review incrementally")
	mustContain(t, p, "git diff aaaa1111 cccc3333")
	mustContain(t, p, "git merge-base --is-ancestor aaaa1111 cccc3333")
	if strings.Contains(p, "Run a full review round again") {
		t.Fatalf("incremental round also asks for a full one:\n%s", p)
	}
}

// Without the previous commit there is nothing to diff against: full round.
func TestReReviewFullWithoutPreviousCommit(t *testing.T) {
	x := newHarness(t, nil)
	reviewWithHead(t, x, "")
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad")
	x.tr.prs[10].HeadSHA = "cccc3333"
	x.report(t, "tm-dev-1", EvPushed, 10, "fixed")
	p := x.h.lastPrompt("tm-rev-1")
	mustContain(t, p, "Run a full review round again")
	if strings.Contains(p, "incrementally") {
		t.Fatalf("incremental re-review without a previous commit:\n%s", p)
	}
}

// [roles.*] args reach the worker's command line; [roles.default] args are
// inherited by roles on the same agent.
func TestRoleArgsReachWorker(t *testing.T) {
	x := newHarness(t, func(c *config.Config) {
		c.Roles["default"] = config.RoleConf{Args: []string{"--disable-slash-commands"}}
		c.Roles["reviewer"] = config.RoleConf{Args: []string{"--strict-mcp-config"}}
	})
	reviewWithHead(t, x, "aaaa1111")
	dev := strings.Join(x.h.startArgs["tm-dev-1"], " ")
	rev := strings.Join(x.h.startArgs["tm-rev-1"], " ")
	mustContain(t, dev, "--dangerously-skip-permissions")
	mustContain(t, dev, "--disable-slash-commands")
	mustContain(t, rev, "--strict-mcp-config")
	if strings.Contains(rev, "--disable-slash-commands") {
		t.Fatalf("reviewer's own args should replace the default ones: %s", rev)
	}
}

// Role args go through the same fresh-session check as role-file args.
func TestRoleArgsCannotResume(t *testing.T) {
	x := newHarness(t, func(c *config.Config) {
		c.Roles["coder"] = config.RoleConf{Args: []string{"--resume", "abc"}}
	})
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	if _, ok := x.h.startArgs["tm-dev-1"]; ok {
		t.Fatalf("worker started with a resume arg: %v", x.h.startArgs["tm-dev-1"])
	}
}

func immediateMsg(x *harness, sub string) bool {
	for _, m := range x.e.St.Messages {
		if strings.Contains(m.Text, sub) {
			return m.Immediate
		}
	}
	return false
}

// An FYI the coordinator has to act on keeps the status hint; only a digest
// of plain FYIs says no action is needed.
func TestActionableFYIDigestKeepsHint(t *testing.T) {
	x := newHarness(t, nil)
	fyi(x, "PR #4 opened")
	x.e.mu.Lock()
	x.e.msgNow("supervisor", "", "Acceptance was not started automatically. Start it with `sup spawn qa --all`.")
	x.e.mu.Unlock()
	settle(x)
	p := x.h.lastPrompt("tm-coord")
	mustContain(t, p, "sup spawn qa --all")
	mustContain(t, p, "Details: `sup status`")
	if strings.Contains(p, "no reply, `sup ack` or status check needed") {
		t.Fatalf("a digest with an FYI to act on says nothing is needed:\n%s", p)
	}
}
