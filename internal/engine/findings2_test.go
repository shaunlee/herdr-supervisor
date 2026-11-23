package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaun/supervisor/internal/config"
	"github.com/shaun/supervisor/internal/state"
	"github.com/shaun/supervisor/internal/tracker"
)

// Second review (FINDINGS.md, 12 items): G<n> is item n.

// G02: a pane that could not be closed keeps its worktree until it is gone:
// the agent may still run in it, and git removes with --force.
func TestG02WorktreeWaitsForPaneClose(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["3"] = &tracker.Issue{Key: "3", State: "open", Labels: []string{"research"}}
	x.reconcile()
	a := *x.e.St.Agents[x.e.St.Items["issue-3"].Worker]
	x.h.closeErr = errFake
	x.report(t, a.Name, EvDone, 0, "answer")
	x.e.Wait()
	x.wt.mu.Lock()
	calls := x.wt.calls
	x.wt.mu.Unlock()
	if calls != 0 {
		t.Fatalf("worktree of a pane that did not close was removed (%d call(s))", calls)
	}
	x.h.closeErr = nil
	x.reconcile() // pane closes now, then the worktree goes
	x.reconcile()
	if !contains(x.wt.removed, a.Worktree) || len(x.e.St.Leftovers) != 0 {
		t.Fatalf("removed %v leftovers %+v", x.wt.removed, x.e.St.Leftovers)
	}
}

// G03a: the first prompt is retried while the agent is not ready; a merge in
// between turns the retry into the cleanup task, not the stale fix task.
func TestG03FirstPromptRetryRebuilt(t *testing.T) {
	old := firstPromptRetry
	firstPromptRetry = 5 * time.Millisecond
	defer func() { firstPromptRetry = old }()
	x, it, _ := parkedThenFindings(t)
	x.h.setStatus(it.Reviewer, "idle")
	x.poll()
	x.h.onStart = func(name string) {
		if strings.Contains(name, "-dev-") {
			x.h.mu.Lock()
			x.h.notReady = map[string]int{name: 1}
			x.h.mu.Unlock()
		}
	}
	x.h.onNotReady = func(string) {
		x.h.onNotReady = nil
		x.tr.mu.Lock()
		x.tr.prs[10].State = "merged"
		x.tr.mu.Unlock()
		x.e.Reconcile(context.Background())
	}
	x.reconcile() // reviewer parked
	x.reconcile() // coder respawns; merged while its first prompt is refused
	ps := x.h.allPrompts(it.Worker)
	if it.Worker == "" || len(ps) != 1 || !strings.Contains(ps[0], "is merged") {
		t.Fatalf("worker %q prompts %q", it.Worker, ps)
	}
}

// G03b: findings queued for a blocked worker are dropped when the PR merges:
// it gets only the cleanup prompt once it can take prompts again.
func TestG03QueuedFindingsDroppedOnMerge(t *testing.T) {
	x := newHarness(t, nil)
	it := toReview(t, x)
	x.h.setStatus("tm-dev-1", "blocked")
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad")
	x.h.setStatus("tm-rev-1", "idle")
	x.tr.mu.Lock()
	x.tr.prs[10].State = "merged"
	x.tr.mu.Unlock()
	x.reconcile() // merged outside the flow
	x.h.setStatus("tm-dev-1", "idle")
	x.poll()
	for _, p := range x.h.allPrompts("tm-dev-1") {
		if strings.Contains(p, "found issues to fix") {
			t.Fatalf("stale findings delivered after the merge: %q", x.h.allPrompts("tm-dev-1"))
		}
	}
	if it.Phase != state.PhaseCleanup || !strings.Contains(x.h.lastPrompt("tm-dev-1"), "merged") {
		t.Fatalf("phase %s last %q", it.Phase, x.h.lastPrompt("tm-dev-1"))
	}
}

// G04: taken over by another instance while the coder is parked and the
// reviewer works: the reviewer is released too.
func TestG04TakeoverSeenWithParkedCoder(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.e.Admit = func() (bool, string, error) {
		n := 0
		for _, a := range x.e.St.Agents {
			if a.Admitted {
				n++
			}
		}
		if n >= 1 {
			return false, "machine-wide max_agents_total=1 reached (1 running or starting)", nil
		}
		return true, "", nil
	}
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", Author: "shaun"}
	x.report(t, "tm-dev-1", EvPR, 10, "")
	x.h.setStatus("tm-dev-1", "idle")
	x.poll()
	x.reconcile()
	x.reconcile()
	if !it.WorkerParked || it.Reviewer == "" {
		t.Fatalf("setup: parked %v reviewer %q", it.WorkerParked, it.Reviewer)
	}
	rv := it.Reviewer
	tk := tracker.Claim{Instance: "other", Host: "mac-b", Team: "tm", Agent: "tm-dev-7", Role: "coder", Session: "s7", State: "active", Supersedes: x.e.St.Instance}
	ct.add("issue", "1", "shaun", tracker.FormatClaim(tk))
	x.c.add(10 * time.Minute)
	x.reconcile()
	if x.e.St.Agents[rv] != nil || it.Foreign == nil {
		t.Fatalf("reviewer kept working on a taken-over item: reviewer alive %v foreign %+v", x.e.St.Agents[rv] != nil, it.Foreign)
	}
}

// G06a: a `sup up` coordinator (a pane id) is not some other terminal that got
// the same pane id later; its record is not overwritten either.
func TestG06PaneIDCoordinatorNeedsSameTerminal(t *testing.T) {
	x := newHarness(t, nil)
	x.e.Cfg.Coordinator = "w1:p0"
	x.e.St.Coord = state.CoordRecord{Name: "w1:p0", Pane: "w1:p0", Terminal: "term-0", Kind: "claude"}
	x.h.mu.Lock()
	x.h.agents["tm-coord"].TerminalID = "term-9" // a new terminal in a reused pane id
	x.h.mu.Unlock()
	x.poll()
	if x.e.coordSeen || x.e.St.Coord.Terminal != "term-0" {
		t.Fatalf("seen %v record %+v", x.e.coordSeen, x.e.St.Coord)
	}
}

// G06b: the restart checks the terminal before typing into the pane: a
// different terminal under the recorded pane id stops it.
func TestG06RestartChecksTerminal(t *testing.T) {
	x := coordHarness(t)
	x.h.onPrompt = func(target, text string) {
		if text == "/exit" {
			x.h.mu.Lock()
			p := x.h.panes["w1:p0"]
			p.TerminalID = "term-9"
			x.h.panes["w1:p0"] = p
			x.h.mu.Unlock()
		}
	}
	if _, err := x.e.RestartCoordinator(true); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	if len(x.h.runs["w1:p0"]) != 0 || x.h.startArgs["tm-coord"] != nil {
		t.Fatalf("typed into another terminal: runs %q start %q", x.h.runs["w1:p0"], x.h.startArgs["tm-coord"])
	}
	if !hasMsg(x, state.MsgFailed, "terminal") {
		t.Fatal("stop not reported")
	}
}

// G08a: with claims off, the code-host login is still known, so our own PR
// on sup/<item> is re-linked.
func TestG08AdoptWithClaimsOff(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.Claims = false; c.Policy.AutoDispatch = false })
	withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", Author: "shaun"}
	x.reconcile()
	x.reconcile()
	if it := x.e.St.Items["issue-1"]; it == nil || it.PR != 10 {
		t.Fatalf("own PR not re-linked with claims off: %+v", it)
	}
}

// flakyCode: a Jira-like tracker whose code-host whoami fails at first.
type flakyCode struct {
	*claimTracker
	fail bool
}

func (f *flakyCode) CodeWhoami(context.Context) (string, error) {
	if f.fail {
		return "", errors.New("code host: 502")
	}
	return "shaun", nil
}

// G08b: a failed code-host whoami is retried.
func TestG08CodeWhoamiRetried(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.AutoDispatch = false })
	fc := &flakyCode{claimTracker: withClaims(x), fail: true}
	x.e.Tracker = fc
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", Author: "shaun"}
	x.reconcile()
	fc.fail = false
	x.c.add(10 * time.Minute)
	x.reconcile()
	x.reconcile()
	if it := x.e.St.Items["issue-1"]; it == nil || it.PR != 10 {
		t.Fatalf("code-host login never retried: codeLogin %q item %+v", x.e.codeLogin, it)
	}
}

// G09: the old PR cannot be looked up: `report pr` with another PR is refused
// (it may still be open), the item keeps its PR.
func TestG09ReplacePRNeedsOldPRChecked(t *testing.T) {
	x := newHarness(t, nil)
	it := toReview(t, x)
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:1 bad")
	x.tr.mu.Lock()
	x.tr.prErr = map[int]error{10: errors.New("api: 502")}
	x.tr.prs[11] = &tracker.PR{Number: 11, State: "open", HeadRef: "sup/issue-1"}
	x.tr.mu.Unlock()
	if _, err := x.e.Report(context.Background(), "tm-dev-1", EvPR, 11, "new pr"); err == nil {
		t.Fatal("replaced a PR that could not be checked")
	}
	if it.PR != 10 {
		t.Fatalf("PR link overwritten: %d", it.PR)
	}
}

// G10: two findings cannot share one inline thread.
func TestG10FindingsNeedDistinctThreads(t *testing.T) {
	x := newHarness(t, nil)
	it2 := &inlineTracker{fakeTracker: x.tr}
	x.e.Tracker = it2
	toReview(t, x)
	it2.post(7, "a.go", 3)
	_, err := x.e.Report(context.Background(), "tm-rev-1", EvFindings, 10, "P1x1 P2x1\n1. [P1] a.go:3, null deref (comment:7)\n2. [P2] b.go:9, leaks a file (comment:7)")
	if err == nil || !strings.Contains(err.Error(), "finding 2") {
		t.Fatalf("shared thread accepted: %v", err)
	}
}

// G12: a slow fetch for the base-branch sync does not hold up reconcile (and
// with it polling, claims and heartbeats).
func TestG12SlowSyncDoesNotBlockLoop(t *testing.T) {
	x := newHarness(t, nil)
	x.wt.syncBlock = make(chan struct{})
	done := make(chan struct{})
	go func() {
		x.e.Reconcile(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		close(x.wt.syncBlock)
		t.Fatal("reconcile waited for the base-branch fetch")
	}
	close(x.wt.syncBlock)
	x.e.Wait()
}

// G05: the save before a re-exec reports its failure, so the daemon does not
// exec away state that lives only in memory.
func TestG05QuiesceReportsSaveFailure(t *testing.T) {
	x := newHarness(t, nil)
	dir := filepath.Join(t.TempDir(), "state")
	x.e.St = state.New("tm", filepath.Join(dir, "state.json"))
	x.e.mu.Lock()
	x.e.save()
	x.e.mu.Unlock()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	if err := x.e.Quiesce(); err == nil {
		t.Fatal("Quiesce hid a failed save")
	}
	x.e.Resume()
	os.Chmod(dir, 0o700)
	if err := x.e.Quiesce(); err != nil {
		t.Fatalf("good save: %v", err)
	}
}

// G06 (recheck): the terminal is checked before /exit too: an agent with the
// coordinator's name in another terminal is not quit.
func TestG06NoExitIntoOtherTerminal(t *testing.T) {
	x := coordHarness(t)
	x.h.mu.Lock()
	x.h.agents["tm-coord"].TerminalID = "term-9"
	x.h.mu.Unlock()
	if _, err := x.e.RestartCoordinator(false); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	for _, p := range x.h.allPrompts("tm-coord") {
		if p == "/exit" {
			t.Fatal("/exit sent to another terminal")
		}
	}
	if !hasMsg(x, state.MsgFailed, "terminal") {
		t.Fatal("stop not reported")
	}
}

// G08 (recheck): while our login is unknown, an issue whose branch already has
// an open PR is not dispatched (it may be ours); once known, the PR is
// adopted and goes to review, no coder.
func TestG08NoCoderWhileOwnPRUnverified(t *testing.T) {
	x := newHarness(t, nil)
	fc := &flakyCode{claimTracker: withClaims(x), fail: true}
	x.e.Tracker = fc
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", Author: "shaun"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.Worker != "" {
		t.Fatalf("coder %s dispatched while PR #10 may be ours", it.Worker)
	}
	fc.fail = false
	x.c.add(2 * time.Minute)
	x.reconcile()
	x.reconcile()
	if it.PR != 10 || it.Phase == state.PhaseWorking || it.Phase == state.PhaseQueued {
		t.Fatalf("PR not adopted into review: %+v", it)
	}
	for name := range x.h.startArgs {
		if strings.Contains(name, "-dev-") {
			t.Fatalf("a coder (%s) was started for an issue whose PR exists", name)
		}
	}
}

// G08 (recheck): a coder already working when our PR is adopted (dispatched
// before the PR appeared) is told about it; its report of that PR moves on.
func TestG08RunningCoderToldOfAdoptedPR(t *testing.T) {
	x := newHarness(t, nil)
	fc := &flakyCode{claimTracker: withClaims(x), fail: true}
	x.e.Tracker = fc
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.Worker == "" {
		t.Fatal("setup: no coder")
	}
	w := it.Worker
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", Author: "shaun"}
	fc.fail = false
	x.c.add(2 * time.Minute)
	x.reconcile()
	if it.PR != 10 || !strings.Contains(x.h.lastPrompt(w), "PR #10") {
		t.Fatalf("pr %d, coder not told: %q", it.PR, x.h.lastPrompt(w))
	}
	x.report(t, w, EvPR, 10, "that one")
	if it.Phase != state.PhasePROpen {
		t.Fatalf("phase %s", it.Phase)
	}
}

// G06 (third recheck): agent.get may leave out the terminal id. The terminal
// is then confirmed through the pane; with no terminal id anywhere, nothing
// is sent.
func TestG06TerminalConfirmedWhenAgentGetOmitsIt(t *testing.T) {
	for _, tc := range []struct {
		name, paneTerm string
		exit           bool
	}{
		{"pane holds another terminal", "term-9", false},
		{"no terminal id anywhere", "", false},
		{"pane still the coordinator's", "term-0", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := coordHarness(t)
			x.h.mu.Lock()
			x.h.agents["tm-coord"].TerminalID = ""
			p := x.h.panes["w1:p0"]
			p.TerminalID = tc.paneTerm
			x.h.panes["w1:p0"] = p
			x.h.mu.Unlock()
			if _, err := x.e.RestartCoordinator(false); err != nil {
				t.Fatal(err)
			}
			x.e.Wait()
			sent := false
			for _, p := range x.h.allPrompts("tm-coord") {
				if p == "/exit" {
					sent = true
				}
			}
			if sent != tc.exit {
				t.Fatalf("/exit sent %v, want %v", sent, tc.exit)
			}
			if !tc.exit && !hasMsg(x, state.MsgFailed, "terminal") {
				t.Fatal("stop not reported")
			}
		})
	}
}

// G08 (third recheck): the coder exits after opening a PR it never reported,
// while the code-host login is unknown. No replacement coder starts on the
// working item until the PR's author is checked; then the PR is adopted.
func TestG08NoReplacementCoderWhileOwnPRUnverified(t *testing.T) {
	x := newHarness(t, nil)
	fc := &flakyCode{claimTracker: withClaims(x), fail: true}
	x.e.Tracker = fc
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.Worker != "tm-dev-1" {
		t.Fatalf("setup: %+v", it)
	}
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", Author: "shaun"}
	x.h.mu.Lock()
	delete(x.h.agents, "tm-dev-1") // exited without `sup report pr`
	x.h.mu.Unlock()
	x.poll()
	if it.Worker != "" || it.Phase != state.PhaseWorking {
		t.Fatalf("setup: worker %q phase %s", it.Worker, it.Phase)
	}
	for i := 0; i < 3; i++ {
		x.c.add(30 * time.Second)
		x.reconcile()
	}
	if it.Worker != "" {
		t.Fatalf("replacement coder %s started while PR #10 may be ours", it.Worker)
	}
	fc.fail = false
	x.c.add(2 * time.Minute)
	x.reconcile()
	x.reconcile()
	if it.PR != 10 || it.Phase == state.PhaseWorking {
		t.Fatalf("PR not adopted: %+v", it)
	}
	for name := range x.h.startArgs {
		if name != "tm-dev-1" && strings.Contains(name, "-dev-") {
			t.Fatalf("a replacement coder (%s) was started", name)
		}
	}
}
