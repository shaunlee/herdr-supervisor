package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// A worker cleaning up after one that exited is pointed at what the earlier
// workers recorded, instead of being left to find their resources by name or
// port (which also finds other agents' work on the same machine).
func TestCleanupWorkerGetsTheResourceRecords(t *testing.T) {
	x := newHarness(t, nil)
	run := x.e.Cfg.RunDir()
	if err := os.MkdirAll(run, 0o755); err != nil {
		t.Fatal(err)
	}
	rec := filepath.Join(run, "tm-dev-7-resources.md")
	if err := os.WriteFile(rec, []byte("- container tm-dev-7-db: docker rm -f tm-dev-7-db\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	x.tr.prs[4] = &tracker.PR{Number: 4, State: "merged", HeadRef: "sup/issue-12", BaseRef: "main"}
	x.e.mu.Lock()
	x.e.St.Items["issue-12"] = &state.Item{ID: "issue-12", Kind: state.KindIssue, Key: "12", Role: "coder", Phase: state.PhaseCleanup, PR: 4,
		WorkerNames: []string{"tm-dev-7", "tm-dev-8"}}
	x.e.mu.Unlock()
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "coder", Issue: "12"}); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	it := x.e.St.Items["issue-12"]
	p := x.h.lastPrompt(it.Worker)
	mustContain(t, p, "exited before cleaning up")
	mustContain(t, p, "recorded in "+rec+": remove what is listed there and not marked")
	if strings.Contains(p, "tm-dev-8-resources.md") {
		t.Fatalf("a record that does not exist is named:\n%s", p)
	}
	mustContain(t, p, "never by a pattern or a port")
	mustContain(t, p, "run `ps -p <pid> -o pid=,lstart=,command=` and compare with the record")
	mustContain(t, p, "Screenshots under .supervisor/run/*-shots/ stay.")
	if got := it.WorkerNames; len(got) != 3 || got[2] != it.Worker {
		t.Fatalf("the cleanup worker is not recorded among the item's workers: %q", got)
	}
}

func TestCleanupWorkerWithoutRecords(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.prs[4] = &tracker.PR{Number: 4, State: "merged", HeadRef: "sup/issue-12", BaseRef: "main"}
	x.e.mu.Lock()
	x.e.St.Items["issue-12"] = &state.Item{ID: "issue-12", Kind: state.KindIssue, Key: "12", Role: "coder", Phase: state.PhaseCleanup, PR: 4}
	x.e.mu.Unlock()
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "coder", Issue: "12"}); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	p := x.h.lastPrompt(x.e.St.Items["issue-12"].Worker)
	mustContain(t, p, "There is no record of what the earlier agents created.")
	mustContain(t, p, "name everything you were unsure of in your report instead of removing it")
}

func writeRecord(t *testing.T, x *harness, agent string) string {
	t.Helper()
	if err := os.MkdirAll(x.e.Cfg.RunDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	rec := filepath.Join(x.e.Cfg.RunDir(), agent+"-resources.md")
	if err := os.WriteFile(rec, []byte("- 4242 Mon Jan  1 00:00:00 2026 node server.js\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return rec
}

// A worker taking over an item mid-work (the builder after an options run,
// a replacement) is told what the earlier ones recorded: nobody else
// cleans that up.
func TestTakeoverGetsTheEarlierRecords(t *testing.T) {
	x := newHarness(t, nil)
	rec := writeRecord(t, x, "tm-dev-7")
	running := writeRecord(t, x, "tm-dev-8") // still running (on other work): what it recorded is in use
	x.e.mu.Lock()
	x.e.St.Items["issue-12"] = &state.Item{ID: "issue-12", Kind: state.KindIssue, Key: "12", Role: "coder", Phase: state.PhaseQueued,
		WorkerSessions: []string{"s7", "s8"}, WorkerNames: []string{"tm-dev-7", "tm-dev-8"}}
	x.e.St.Agents["tm-dev-8"] = &state.Agent{Name: "tm-dev-8", Role: "coder", ItemID: "issue-99"}
	x.e.mu.Unlock()
	x.tr.issues["12"] = &tracker.Issue{Key: "12", State: "open"}
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "coder", Issue: "12"}); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	p := x.h.lastPrompt(x.e.St.Items["issue-12"].Worker)
	mustContain(t, p, "Earlier workers on this item recorded what they created in "+rec+": what is not marked there is yours to clean up too")
	mustContain(t, p, "run `ps -p <pid> -o pid=,lstart=,command=` and compare with the record")
	if strings.Contains(p, running) {
		t.Fatalf("a running agent's record is handed over:\n%s", p)
	}
}

// The merged-PR handoff to the item's worker names the earlier workers'
// records too, but not its own (it knows what it made).
func TestCleanupHandoffNamesEarlierRecords(t *testing.T) {
	x := newHarness(t, nil)
	rec := writeRecord(t, x, "tm-dev-7")
	own := writeRecord(t, x, "tm-dev-9")
	x.h.agents["tm-dev-9"] = &herdr.Agent{Name: "tm-dev-9", Status: "idle", PaneID: "w1:p9", TerminalID: "term-9"}
	x.e.mu.Lock()
	x.e.St.Items["issue-12"] = &state.Item{ID: "issue-12", Kind: state.KindIssue, Key: "12", Role: "coder", Phase: state.PhaseCleanup, PR: 4,
		Worker: "tm-dev-9", WorkerNames: []string{"tm-dev-7", "tm-dev-9"}}
	a := &state.Agent{Name: "tm-dev-9", Role: "coder", ItemID: "issue-12", Ready: true, PaneID: "w1:p9", Terminal: "term-9"}
	x.e.St.Agents["tm-dev-9"] = a
	x.e.cleanupHandoff(context.Background(), a, "[supervisor] PR #4 was merged. Clean up.")
	x.e.mu.Unlock()
	p := x.h.lastPrompt("tm-dev-9")
	mustContain(t, p, "Earlier workers on this item recorded what they created in "+rec+":")
	if strings.Contains(p, own) {
		t.Fatalf("the worker is pointed at its own record:\n%s", p)
	}
}

// A replacement reviewer is pointed at what the reviewers before it
// recorded, never at a worker's: a coder parked for capacity is gone from the
// agents, but its environment waits for the coder that respawns.
func TestReviewerGetsOnlyReviewersRecords(t *testing.T) {
	x := newHarness(t, nil)
	gone := writeRecord(t, x, "tm-rev-3")
	parked := writeRecord(t, x, "tm-dev-7")
	x.tr.prs[7] = &tracker.PR{Number: 7, State: "open", HeadRef: "feature", HeadSHA: "abc", BaseRef: "main"}
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "reviewer", PR: 7}); err != nil {
		t.Fatal(err)
	}
	x.e.mu.Lock()
	it := x.e.St.Items["pr-7"]
	it.WorkerNames, it.ReviewerNames, it.WorkerParked = []string{"tm-dev-7"}, []string{"tm-rev-3"}, true
	x.e.mu.Unlock()
	x.reconcile()
	if it.Reviewer == "" {
		t.Fatal("no reviewer started")
	}
	p := x.h.lastPrompt(it.Reviewer)
	mustContain(t, p, "Earlier workers on this item recorded what they created in "+gone+":")
	if strings.Contains(p, parked) {
		t.Fatalf("a parked worker's record is handed to the reviewer:\n%s", p)
	}
	if got := it.ReviewerNames; len(got) != 2 || got[1] != it.Reviewer {
		t.Fatalf("the reviewer is not recorded among the item's agents: %q", got)
	}
}

func (f *fakeTracker) Attachments(ctx context.Context, kind, key string) ([]tracker.Attachment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.attachErr[kind+" "+key]; err != nil {
		return nil, err
	}
	return f.attach[kind+" "+key], nil
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// An agent cannot report the end of its work while its own record lists
// something it has not handled: it still knows what that is.
func TestEndOfWorkRefusedWhileOwnRecordIsOpen(t *testing.T) {
	x := newHarness(t, nil)
	toReview(t, x)
	rec := x.e.resourceRecord("tm-rev-1")
	writeFile(t, rec, "# tm-rev-1\n- [removed] container tm-rev-1-pg\n- 4242 Mon Jan  1 00:00:00 2026 node server.js\n")
	x.tr.prs[10].State = "merged"
	_, err := x.e.Report(context.Background(), "tm-rev-1", EvMerged, 10, "merged")
	if err == nil || !strings.Contains(err.Error(), "1 line(s) of "+rec+" are not marked handled") || !strings.Contains(err.Error(), "`[removed]`") {
		t.Fatalf("merged accepted with an open record: %v", err)
	}
	if it := x.e.St.Items["issue-1"]; it.Phase != state.PhaseReviewing || it.Reviewer != "tm-rev-1" {
		t.Fatalf("a refused report moved the item: %+v", it)
	}
	writeFile(t, rec, "- [removed] container tm-rev-1-pg\n- [left: owned by root, needs sudo] 4242 node server.js\n")
	x.report(t, "tm-rev-1", EvMerged, 10, "merged")
}

// Resources an agent that exited left unmarked are removed before the item
// is done: one agent, on a detached checkout (the branch may be gone), works
// from the records; then the fully removed records are deleted.
func TestExitedAgentsLeftoversAreSwept(t *testing.T) {
	x := newHarness(t, nil)
	it := toReview(t, x)
	coder := x.e.resourceRecord("tm-dev-1")
	writeFile(t, coder, "- 4242 Mon Jan  1 00:00:00 2026 node server.js\n")
	x.h.mu.Lock()
	delete(x.h.agents, "tm-dev-1")
	x.h.mu.Unlock()
	x.poll() // the coder exited, its server still running
	x.tr.prs[10].State = "merged"
	x.report(t, "tm-rev-1", EvMerged, 10, "merged")
	x.reconcile()
	if it.Phase != state.PhaseCleanup || !it.LeftoverSweep || it.Worker == "" {
		t.Fatalf("no sweep: phase %s sweep %v worker %q", it.Phase, it.LeftoverSweep, it.Worker)
	}
	p := x.h.lastPrompt(it.Worker)
	mustContain(t, p, "agents that worked on it exited without removing what they created")
	mustContain(t, p, "recorded in "+coder+":")
	x.wt.mu.Lock()
	detached := strings.Join(x.wt.detached, " ")
	x.wt.mu.Unlock()
	if !strings.Contains(detached, it.Worker) {
		t.Fatalf("the sweep did not get a detached checkout: %q", detached)
	}
	_, err := x.e.Report(context.Background(), it.Worker, EvCleaned, 0, "nothing")
	if err == nil {
		t.Fatal("cleaned accepted while the record is open")
	}
	writeFile(t, coder, "- [removed] 4242 Mon Jan  1 00:00:00 2026 node server.js\n")
	x.report(t, it.Worker, EvCleaned, 0, "stopped 4242")
	if it.Phase != state.PhaseDone {
		t.Fatalf("phase %s after the sweep", it.Phase)
	}
	if exists(coder) {
		t.Fatal("a fully removed record was kept")
	}
}

// The sweep is tried once: if its agent dies, the item is done anyway and
// what is left is named to the coordinator.
func TestSweepAgentDyingEndsTheItem(t *testing.T) {
	x := newHarness(t, nil)
	rec := writeRecord(t, x, "tm-dev-7")
	x.tr.prs[4] = &tracker.PR{Number: 4, State: "merged", HeadRef: "sup/issue-12", BaseRef: "main"}
	x.e.mu.Lock()
	it := &state.Item{ID: "issue-12", Kind: state.KindIssue, Key: "12", Role: "coder", Phase: state.PhaseCleanup, PR: 4, Respawns: 1,
		WorkerNames: []string{"tm-dev-7"}}
	x.e.St.Items["issue-12"] = it
	x.e.finish(context.Background(), it)
	x.e.mu.Unlock()
	x.reconcile()
	if it.Worker == "" || !it.LeftoverSweep {
		t.Fatalf("no sweep agent: %+v", it)
	}
	x.h.mu.Lock()
	delete(x.h.agents, it.Worker)
	x.h.mu.Unlock()
	x.poll()
	if it.Phase != state.PhaseDone || it.Held {
		t.Fatalf("phase %s held %v after the sweep died", it.Phase, it.Held)
	}
	x.e.mu.Lock()
	defer x.e.mu.Unlock()
	if !hasMsg(x, state.MsgFYI, rec+" (1 not removed, 0 left on purpose)") || !exists(rec) {
		t.Fatal("what is left was not named, or its record went")
	}
}

// When the sweep agent cannot start, the item is done rather than held.
func TestSweepSpawnFailureEndsTheItem(t *testing.T) {
	x := newHarness(t, nil)
	writeRecord(t, x, "tm-dev-7")
	x.wt.mu.Lock()
	x.wt.detachErr = errors.New("disk full")
	x.wt.mu.Unlock()
	x.e.mu.Lock()
	it := &state.Item{ID: "pr-4", Kind: state.KindPR, Key: "4", Role: "coder", Phase: state.PhaseCleanup, PR: 4, WorkerNames: []string{"tm-dev-7"}}
	x.e.St.Items["pr-4"] = it
	x.e.finish(context.Background(), it)
	x.e.mu.Unlock()
	x.reconcile()
	if it.Phase != state.PhaseDone || it.Held {
		t.Fatalf("phase %s held %v after the sweep could not start", it.Phase, it.Held)
	}
}

// A reopened item may be swept again.
func TestReopenResetsTheSweep(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["12"] = &tracker.Issue{Key: "12", State: "open"}
	x.e.mu.Lock()
	x.e.St.Items["issue-12"] = &state.Item{ID: "issue-12", Kind: state.KindIssue, Key: "12", Role: "coder", Phase: state.PhaseDone,
		LeftoverSweep: true, Closed: x.c.now().Add(-time.Hour)}
	x.e.mu.Unlock()
	x.reconcile()
	if it := x.e.St.Items["issue-12"]; it.Phase == state.PhaseDone || it.LeftoverSweep {
		t.Fatalf("reopened item keeps its sweep: %+v", it)
	}
}

// Once an item is done, a local screenshot goes only when the tracker holds
// a file of the same name and size (checked then): the rest stays, and so
// does everything when the tracker cannot be asked.
func TestDoneItemDeletesOnlyHostedScreenshots(t *testing.T) {
	for _, failing := range []bool{false, true} {
		x := newHarness(t, nil)
		shots := x.e.shotsDir("tm-des-1")
		hosted := filepath.Join(shots, "after", "home-390.png")
		local := filepath.Join(shots, "before", "home-390.png")
		other := filepath.Join(shots, "options", "a.png")
		writeFile(t, hosted, "12345")
		writeFile(t, local, "1234")   // same name, other size: another image
		writeFile(t, other, "abcdef") // on an issue the report names
		link := filepath.Join(shots, "link.png")
		if err := os.Symlink(other, link); err != nil {
			t.Fatal(err)
		}
		lfi, err := os.Lstat(link)
		if err != nil {
			t.Fatal(err)
		}
		x.tr.mu.Lock()
		// the symlink's own name and size are held too: still not deleted
		x.tr.attach = map[string][]tracker.Attachment{"pr 10": {{Name: "home-390.png", Size: 5}}, "issue 33": {{Name: "a.png", Size: 6}, {Name: "link.png", Size: lfi.Size()}}}
		if failing {
			x.tr.attachErr = map[string]error{"issue 33": errors.New("502")} // one of the places cannot be asked
		}
		x.tr.mu.Unlock()
		x.e.mu.Lock()
		it := &state.Item{ID: "issue-5", Kind: state.KindIssue, Key: "5", Role: "designer", Phase: state.PhasePROpen, PR: 10,
			WorkerNames: []string{"tm-des-1"}, Summary: "UX: filed #33"}
		x.e.St.Items["issue-5"] = it
		x.e.finish(context.Background(), it)
		x.e.mu.Unlock()
		x.e.Wait()
		if failing {
			if !exists(hosted) || !exists(local) || !exists(other) {
				t.Fatal("screenshots deleted although the tracker could not be asked")
			}
			continue
		}
		if exists(hosted) || exists(other) || exists(filepath.Join(shots, "after")) {
			t.Fatal("hosted screenshots (or their empty directory) kept")
		}
		if !exists(local) || !exists(link) {
			t.Fatal("a screenshot the tracker does not hold, or a symlink, was deleted")
		}
	}
}

// An item no agent would be started for (held, claimed elsewhere, owner
// being confirmed) is not swept: it is done, and the notice names what is
// left. Otherwise it would stay in cleanup for ever.
func TestNoSweepWhereNoAgentWouldStart(t *testing.T) {
	for _, c := range []string{"held", "foreign", "owner-wait"} {
		x := newHarness(t, nil)
		rec := writeRecord(t, x, "tm-dev-7")
		x.e.mu.Lock()
		it := &state.Item{ID: "issue-12", Kind: state.KindIssue, Key: "12", Role: "coder", Phase: state.PhaseFixing, PR: 4, WorkerNames: []string{"tm-dev-7"}}
		switch c {
		case "held":
			it.Held, it.HeldWhy = true, "worker died; decide via sup unhold/spawn"
		case "foreign":
			it.Foreign = &state.ForeignClaim{Instance: "other"}
		case "owner-wait":
			x.e.St.OwnerWait = map[string]bool{"issue-12": true}
		}
		x.e.St.Items["issue-12"] = it
		x.e.finish(context.Background(), it)
		ok := it.Phase == state.PhaseDone && !it.LeftoverSweep && hasMsg(x, state.MsgFYI, rec+" (1 not removed")
		x.e.mu.Unlock()
		if !ok {
			t.Errorf("%s: phase %s sweep %v", c, it.Phase, it.LeftoverSweep)
		}
	}
}

// The sweep runs on a closed issue (the work is over): it starts without
// claiming it. A claim refuses a closed issue, and the spawn would be
// cancelled and retried for ever.
func TestSweepStartsOnAClosedIssue(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.Claims = true })
	withClaims(x)
	writeRecord(t, x, "tm-dev-7")
	x.tr.issues["12"] = &tracker.Issue{Key: "12", State: "closed"}
	x.tr.prs[4] = &tracker.PR{Number: 4, State: "merged", HeadRef: "sup/issue-12", BaseRef: "main"}
	x.e.mu.Lock()
	it := &state.Item{ID: "issue-12", Kind: state.KindIssue, Key: "12", Role: "coder", Phase: state.PhaseCleanup, PR: 4, WorkerNames: []string{"tm-dev-7"}}
	x.e.St.Items["issue-12"] = it
	x.e.finish(context.Background(), it)
	x.e.mu.Unlock()
	x.reconcile()
	x.reconcile()
	if it.Worker == "" || x.e.St.Agents[it.Worker] == nil {
		t.Fatalf("the sweep agent did not start on the closed issue: phase %s worker %q", it.Phase, it.Worker)
	}
	mustContain(t, x.h.lastPrompt(it.Worker), "agents that worked on it exited without removing what they created")
}

// A PR item (no issue behind it) gets its sweep agent too.
func TestSweepStartsOnAPRItem(t *testing.T) {
	x := newHarness(t, nil)
	writeRecord(t, x, "tm-rev-7")
	x.tr.prs[5] = &tracker.PR{Number: 5, State: "merged", HeadRef: "feature/x", BaseRef: "main"}
	x.e.mu.Lock()
	it := &state.Item{ID: "pr-5", Kind: state.KindPR, Key: "5", Phase: state.PhaseCleanup, PR: 5, ReviewerNames: []string{"tm-rev-7"}}
	x.e.St.Items["pr-5"] = it
	x.e.finish(context.Background(), it)
	x.e.mu.Unlock()
	x.reconcile()
	x.reconcile()
	if it.Worker == "" || x.e.St.Agents[it.Worker] == nil {
		t.Fatalf("the sweep agent did not start on the PR item: phase %s worker %q", it.Phase, it.Worker)
	}
	mustContain(t, x.h.lastPrompt(it.Worker), "agents that worked on it exited without removing what they created")
}

// A record written as a bulleted or numbered list is read by its markers.
func TestRecordLinesReadListMarkers(t *testing.T) {
	p := filepath.Join(t.TempDir(), "r.md")
	body := "# what I made\n- [removed] a\n* [left: shared] b\n1. [removed] c\n2) [removed] d\n+ e\n10. f\n\n"
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	open, left, _ := recordLines(p)
	if strings.Join(open, "|") != "e|f" || strings.Join(left, "|") != "[left: shared] b" {
		t.Fatalf("open %q left %q", open, left)
	}
}
