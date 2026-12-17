package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/capacity"
	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/registry"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// toReview drives issue 1 to "reviewing" with PR 10 (coder tm-dev-1, reviewer tm-rev-1).
func toReview(t *testing.T, x *harness) *state.Item {
	t.Helper()
	x.tr.issues["1"] = &tracker.Issue{Key: "1", Title: "Add login", State: "open"}
	x.reconcile()
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, "tm-dev-1", EvPR, 10, "implemented")
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.Reviewer != "tm-rev-1" || it.Phase != state.PhaseReviewing {
		t.Fatalf("setup: %+v", it)
	}
	return it
}

// #1: `report merged --pr N` must not override the item's own PR.
func TestMergedOtherPRRejected(t *testing.T) {
	x := newHarness(t, nil)
	it := toReview(t, x)
	x.tr.prs[11] = &tracker.PR{Number: 11, State: "merged"}
	_, err := x.e.Report(context.Background(), "tm-rev-1", EvMerged, 11, "lgtm")
	if err == nil || !strings.Contains(err.Error(), "#10") {
		t.Fatalf("merged report for a foreign PR accepted: %v", err)
	}
	if x.tr.issues["1"].State != "open" || it.Phase != state.PhaseReviewing {
		t.Fatalf("issue closed / item moved on a foreign PR: issue=%s phase=%s", x.tr.issues["1"].State, it.Phase)
	}
	// the right PR still works, with or without --pr
	x.tr.prs[10].State = "merged"
	x.report(t, "tm-rev-1", EvMerged, 0, "lgtm")
	if it.Phase != state.PhaseCleanup || x.tr.issues["1"].State != "closed" {
		t.Fatalf("own merge not accepted: %+v", it)
	}
}

// #2: a reviewer whose PR head cannot be checked out is not started on another tree.
func TestReviewerNotStartedWithoutPRHead(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", Title: "Add login", State: "open"}
	x.reconcile()
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", HeadSHA: "abc123"}
	x.wt.prHeadErr = errors.New("PR #10 head not available")
	x.report(t, "tm-dev-1", EvPR, 10, "implemented")
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if a := x.e.St.Agents["tm-rev-1"]; a != nil && a.Ready {
		t.Fatalf("reviewer started without the PR head: %+v", a)
	}
	if x.h.promptCount("tm-rev-1") != 0 {
		t.Fatal("reviewer was prompted")
	}
	if it.Reviewer != "" {
		t.Fatalf("reviewer slot kept: %+v", it)
	}
}

// #3: heartbeats keep Supersedes, so a takeover is not reverted.
func TestHeartbeatKeepsTakeover(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	dead := tracker.Claim{Instance: "dead-inst", Host: "mac-a", Team: "tm", Agent: "tm-dev-3", Role: "coder", Session: "s-3", State: "active"}
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	ct.add("issue", "1", "shaun", tracker.FormatClaim(dead))
	x.e.Teams = func() []registry.Team { return nil }
	x.reconcile()
	x.c.add(2 * time.Minute)
	x.reconcile()
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.Worker == "" {
		t.Fatalf("no takeover: %+v", it)
	}
	worker := it.Worker
	for i := 0; i < 3; i++ { // several heartbeats and owner checks
		x.c.add(11 * time.Minute)
		x.reconcile()
	}
	if ct.edits == 0 {
		t.Fatal("no heartbeat was written")
	}
	if o, _ := tracker.Owner(ct.claims("issue", "1"), tracker.WorkerRole); o.Instance != x.e.St.Instance {
		t.Fatalf("heartbeat reverted the takeover: owner=%+v", o)
	}
	if it.Worker != worker || it.Foreign != nil {
		t.Fatalf("we lost our own takeover: %+v", it)
	}
}

// #5: claim markers from accounts that are not trusted are ignored.
func TestUntrustedClaimsIgnored(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	fake := tracker.Claim{Instance: "evil", Host: "x", Team: "tm", Agent: "a", Role: "coder", Session: "s", State: "active"}
	ct.add("issue", "1", "mallory", tracker.FormatClaim(fake))
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.Foreign != nil || it.Worker == "" {
		t.Fatalf("drive-by claim blocked the issue: %+v", it)
	}
	// a forged takeover of our instance by an outsider
	forged := fake
	forged.Supersedes = x.e.St.Instance
	ct.add("issue", "1", "mallory", tracker.FormatClaim(forged))
	// a marker pretending to be our instance, written by someone else
	mine := tracker.Claim{Instance: x.e.St.Instance, Host: "mac-a", Team: "tm", Agent: "x", Role: "coder", Session: "s", State: "released"}
	ct.add("issue", "1", "mallory", tracker.FormatClaim(mine))
	x.c.add(10 * time.Minute)
	x.reconcile()
	if it.Foreign != nil || it.Worker == "" || x.e.St.Agents[it.Worker] == nil {
		t.Fatalf("forged claims released our worker: %+v", it)
	}

	// trusted: an assignee (has write access) or a configured claim author
	y := newHarness(t, func(c *config.Config) { c.Tracker.ClaimAuthors = []string{"bob"} })
	cy := withClaims(y)
	y.tr.issues["2"] = &tracker.Issue{Key: "2", State: "open"}
	bob := tracker.Claim{Instance: "bob-inst", Host: "mac-b", Team: "tm", Agent: "a", Role: "coder", Session: "s", State: "active"}
	cy.add("issue", "2", "bob", tracker.FormatClaim(bob))
	y.reconcile()
	if it := y.e.St.Items["issue-2"]; it == nil || it.Foreign == nil {
		t.Fatalf("claim by a configured claim author ignored: %+v", it)
	}
}

// #6: a manual reviewer request for an existing item is dispatched with auto_review off.
func TestManualReviewerWithAutoReviewOff(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.AutoReview = false })
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, "tm-dev-1", EvPR, 10, "implemented")
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.Reviewer != "" {
		t.Fatal("auto_review off, but a reviewer was started")
	}
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "reviewer", PR: 10}); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	if it.Reviewer == "" {
		t.Fatalf("requested reviewer never dispatched: %+v", it)
	}
}

// #7: an issue missing from the (limited) open list is not retired unless it is really closed.
func TestMissingFromListIsNotClosed(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.Phase != state.PhaseWorking {
		t.Fatalf("setup: %+v", it)
	}
	x.tr.hidden = map[string]bool{"1": true}
	x.reconcile()
	x.reconcile()
	if it.Phase != state.PhaseWorking || x.e.St.Agents["tm-dev-1"] == nil {
		t.Fatalf("open issue beyond the list limit was retired: %+v", it)
	}
	x.tr.issues["1"].State = "closed"
	x.reconcile()
	if it.Phase != state.PhaseCleanup {
		t.Fatalf("closed issue not retired: %+v", it)
	}
}

// #9: status/inbox hand out copies, not the engine's own messages.
func TestStatusInboxCopyMessages(t *testing.T) {
	x := newHarness(t, nil)
	x.e.mu.Lock()
	x.e.msg(state.MsgQuestion, "supervisor", "", "q?", true)
	x.e.mu.Unlock()
	orig := x.e.St.Messages[len(x.e.St.Messages)-1]
	for _, got := range [][]*state.Message{x.e.Inbox(), x.e.Status().Open} {
		if len(got) == 0 {
			t.Fatal("no open messages")
		}
		for _, m := range got {
			if m == orig {
				t.Fatal("engine message pointer leaked out of the lock")
			}
		}
		got[0].Text = "mutated"
	}
	if orig.Text != "q?" {
		t.Fatal("caller mutated engine state")
	}
}

// #5 follow-up: when the assignees cannot be read, a teammate's claim must not
// be mistaken for "released".
func TestClaimCheckLookupFailureKeepsForeign(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open", Assignees: []string{"alice"}}
	alice := tracker.Claim{Instance: "alice-inst", Host: "mac-c", Team: "tm", Agent: "a", Role: "coder", Session: "s", State: "active"}
	ct.add("issue", "1", "alice", tracker.FormatClaim(alice))
	x.e.St.Items["issue-1"] = &state.Item{ID: "issue-1", Kind: state.KindIssue, Key: "1", Phase: state.PhaseQueued,
		Created: x.c.now(), Updated: x.c.now(), Foreign: &state.ForeignClaim{Instance: "alice-inst", Since: x.c.now()}}
	x.e.login = "shaun"
	x.tr.getErr = errors.New("rate limited")
	x.c.add(2 * time.Minute)
	x.e.ClaimChecks(context.Background())
	it := x.e.St.Items["issue-1"]
	if it.Foreign == nil {
		t.Fatal("lookup failure turned a teammate's claim into a release")
	}
	x.tr.getErr = nil
	x.c.add(2 * time.Minute)
	x.e.ClaimChecks(context.Background())
	if it.Foreign == nil || it.Foreign.Instance != "alice-inst" {
		t.Fatalf("assignee's claim not trusted: %+v", it.Foreign)
	}
}

// #7 follow-up: failing lookups never retire a live item; the coordinator is asked.
func TestLookupFailuresDoNotRetire(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	x.tr.hidden = map[string]bool{"1": true}
	x.tr.getErr = errors.New("HTTP 502")
	for i := 0; i < 5; i++ {
		x.c.add(30 * time.Second)
		x.reconcile()
	}
	if it.Phase != state.PhaseWorking || x.e.St.Agents["tm-dev-1"] == nil {
		t.Fatalf("lookup errors retired the item: %+v", it)
	}
	asked := false
	for _, m := range x.e.St.OpenMessages() {
		if m.ItemID == "issue-1" && m.Kind == state.MsgQuestion && strings.Contains(m.Text, "deleted or transferred") {
			asked = true
		}
	}
	if !asked {
		t.Fatal("coordinator not asked about the missing issue")
	}
}

// #7 follow-up: an explicitly requested issue beyond the list limit stays
// queued only if it passes the scope filters.
func TestRequestedIssueBeyondListKeepsFilters(t *testing.T) {
	x := newHarness(t, func(c *config.Config) {
		c.Tracker.ExcludeLabels = []string{"no-bot"}
		c.Limits.MaxAgents = 0
	})
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.tr.issues["2"] = &tracker.Issue{Key: "2", State: "open", Labels: []string{"no-bot"}}
	x.tr.hidden = map[string]bool{"1": true, "2": true}
	x.e.Sample = func() (capacity.Sample, error) { // no room: items stay queued
		return capacity.Sample{NCPU: 8, Load1: 8, LoadRatio: 1, MemTotalMB: 32000, MemAvailMB: 100, MemUsed: .99}, nil
	}
	for _, k := range []string{"1", "2"} {
		if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "coder", Issue: k}); err != nil {
			t.Fatal(err)
		}
	}
	x.reconcile()
	if x.e.St.Items["issue-1"] == nil {
		t.Fatal("requested open issue beyond the list limit was dropped")
	}
	if x.e.St.Items["issue-2"] != nil {
		t.Fatal("requested issue with an excluded label bypassed the filter")
	}
}

// Team mode: my own claim from a sup that no longer runs here is taken over
// like in solo mode; another person's claim is not.
func TestTeamModeOwnClaimTakenOver(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.Mode = "team" })
	ct := withClaims(x)
	x.e.Teams = func() []registry.Team { return nil }
	mine := tracker.Claim{Instance: "old-inst", Host: "mac-a", Team: "tm", Agent: "a", Role: "coder", Session: "s1", State: "active"}
	theirs := tracker.Claim{Instance: "bob-inst", Host: "mac-a", Team: "tm", Agent: "b", Role: "coder", Session: "s2", State: "active"}
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.tr.issues["2"] = &tracker.Issue{Key: "2", State: "open", Assignees: []string{"bob"}}
	ct.add("issue", "1", "shaun", tracker.FormatClaim(mine))
	ct.add("issue", "2", "bob", tracker.FormatClaim(theirs))
	x.reconcile()
	x.c.add(2 * time.Minute)
	x.reconcile()
	x.reconcile()
	if it := x.e.St.Items["issue-1"]; it == nil || it.Worker == "" {
		t.Fatalf("own stale claim not taken over in team mode: %+v", it)
	}
	if it := x.e.St.Items["issue-2"]; it != nil && it.Worker != "" {
		t.Fatalf("another person's issue was taken: %+v", it)
	}
}

// What changes outside Poll without saving (a heartbeat's LastBeat, say)
// relies on the next poll to save it: Poll saves on every tick.
func TestPollSavesWhatHeartbeatsChanged(t *testing.T) {
	x := newHarness(t, nil)
	withClaims(x)
	path := filepath.Join(t.TempDir(), "state.json")
	x.e.St = state.New("tm", path)
	x.e.St.Coord = state.CoordRecord{Name: "tm-coord"}
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.e.Cfg.Timing.Heartbeat.Duration = time.Minute
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.ClaimComment == 0 {
		t.Fatalf("no claim posted: %+v", it)
	}
	x.h.setStatus(it.Worker, "working") // nothing for the poll itself to change
	x.poll()
	x.poll()
	x.c.add(61 * time.Second)
	x.e.Heartbeats(context.Background())
	x.e.Wait()
	beat := it.LastBeat
	if !beat.Equal(x.c.now()) {
		t.Fatalf("no heartbeat: last beat %v, now %v", beat, x.c.now())
	}
	x.poll()
	st, err := state.Load("tm", path)
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Items["issue-1"].LastBeat; !got.Equal(beat) {
		t.Fatalf("the heartbeat was not saved by the poll: on disk %v, in memory %v", got, beat)
	}
}

// The transcript is looked up anew each time: one that now lives in
// another project directory is the one read, though the old file is
// unchanged (and cached).
func TestSessionModelFollowsTheTranscript(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	write := func(project, model string) {
		p := filepath.Join(dir, "projects", project)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		line := `{"type":"assistant","message":{"model":"` + model + `","content":"ok"}}` + "\n"
		if err := os.WriteFile(filepath.Join(p, "sess-moved.jsonl"), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("b", "model-old")
	if m := sessionModel("sess-moved"); m != "model-old" {
		t.Fatalf("got %q", m)
	}
	write("a", "model-new") // found first now
	if m := sessionModel("sess-moved"); m != "model-new" {
		t.Fatalf("got %q from the old transcript, want model-new", m)
	}
}

func TestWaitLimitFallsBackOnNegativeDuration(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Timing.WaitLabel.Duration = -time.Hour })
	if got := x.e.waitLimit(); got != 7*24*time.Hour {
		t.Fatalf("waitLimit = %v, want 168h", got)
	}
}

// An agent kind with no settings, flags or role args still gets an args
// list, never nil: herdr rejects "args":null and the agent would not start.
func TestAgentArgsNeverNil(t *testing.T) {
	x := newHarness(t, nil)
	b, err := json.Marshal(x.e.agentArgs(config.Pick{Agent: "no-such-kind"}, nil))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "[]" {
		t.Fatalf("args sent as %s", b)
	}
}

// A directory that cannot be read is not known to be empty: it stays.
func TestRemoveEmptyDirsKeepsWhatItCannotRead(t *testing.T) {
	root := t.TempDir()
	locked, open := filepath.Join(root, "locked"), filepath.Join(root, "open")
	for _, d := range []string{locked, open} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(locked, 0o755)
	removeEmptyDirs(root)
	if _, err := os.Lstat(open); !os.IsNotExist(err) {
		t.Fatalf("empty directory kept: %v", err)
	}
	if _, err := os.Lstat(locked); err != nil {
		t.Fatalf("unreadable directory removed: %v", err)
	}
}
