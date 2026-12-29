package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/sessions"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// The sweep deletes from the agents' stores: no test may reach the real ones.
func TestMain(m *testing.M) {
	d, err := os.MkdirTemp("", "sup-engine-stores")
	if err != nil {
		panic(err)
	}
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "PI_CODING_AGENT_DIR", "GROK_HOME"} {
		os.Setenv(k, filepath.Join(d, k))
	}
	code := m.Run()
	os.RemoveAll(d)
	os.Exit(code)
}

const day = 24 * time.Hour

func sessionHarness(t *testing.T, keepDays int) *harness {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	x := newHarness(t, func(c *config.Config) {
		if keepDays >= 0 {
			c.Timing.SessionKeepDays = keepDays
		}
	})
	mkdir(t, x.e.Cfg.WorktreeDir())
	return x
}

const defaultDays = -1

func mkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func testID(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

func storedSession(t *testing.T, worktree, id string) string {
	t.Helper()
	dir := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", "-r--supervisor-worktrees-"+worktree)
	mkdir(t, dir)
	path := filepath.Join(dir, id+".jsonl")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func (x *harness) recorded(t *testing.T, worktree string, n int) string {
	t.Helper()
	x.e.recordSession(testID(n), "claude", filepath.Join(x.e.Cfg.WorktreeDir(), worktree))
	return storedSession(t, worktree, testID(n))
}

func (x *harness) sweepAfter(d time.Duration) {
	x.c.add(d)
	x.reconcile()
}

func TestSessionsDeletedAfterDefaultDays(t *testing.T) {
	x := sessionHarness(t, defaultDays)
	s := x.recorded(t, "tm-dev-1", 1)
	x.reconcile()
	x.sweepAfter(7*day - time.Minute)
	if !exists(s) {
		t.Fatal("deleted before 7 days")
	}
	x.sweepAfter(2 * time.Hour)
	if exists(s) || exists(filepath.Dir(s)) {
		t.Fatal("still there after 7 days")
	}
	if len(x.e.St.WorktreeSessions) != 0 {
		t.Fatalf("record left behind: %v", x.e.St.WorktreeSessions)
	}
}

func TestSessionKeepDaysConfigured(t *testing.T) {
	x := sessionHarness(t, 2)
	s := x.recorded(t, "tm-dev-1", 1)
	x.reconcile()
	x.sweepAfter(day)
	if !exists(s) {
		t.Fatal("deleted before the configured 2 days")
	}
	x.sweepAfter(day)
	if exists(s) {
		t.Fatal("still there after the configured 2 days")
	}
	x = sessionHarness(t, 0)
	s = x.recorded(t, "tm-dev-1", 1)
	x.reconcile()
	if exists(s) {
		t.Fatal("0 days did not delete at once")
	}
	x = sessionHarness(t, 106752)
	s = x.recorded(t, "tm-dev-1", 1)
	x.reconcile()
	x.sweepAfter(30 * day)
	if !exists(s) {
		t.Fatal("a very long retention deleted at once")
	}
}

func TestSessionsStayWhileInUse(t *testing.T) {
	x := sessionHarness(t, 0)
	attic := filepath.Join(x.e.Cfg.Root, config.Dir, "attic")
	mkdir(t, filepath.Join(x.e.Cfg.WorktreeDir(), "active"))
	mkdir(t, filepath.Join(attic, "tm-dev-12-20260101-000000"))
	mkdir(t, filepath.Join(attic, ".removing-staged-20260101-000000"))
	x.e.St.Agents["runs"] = &state.Agent{Name: "runs", Worktree: filepath.Join(x.e.Cfg.WorktreeDir(), "taken-over")}
	x.e.St.Leftovers = []state.Leftover{{Agent: "pane-open", Pane: "w1:p9"},
		{Agent: "orphan sweep", Worktree: filepath.Join(x.e.Cfg.WorktreeDir(), "removing")}}
	gone := x.recorded(t, "tm-dev-1", 1)
	var kept []string
	for i, n := range []string{"active", "tm-dev-12", "staged", "runs", "taken-over", "pane-open", "removing"} {
		kept = append(kept, x.recorded(t, n, 10+i))
	}
	x.e.sweepSessions()
	for _, s := range kept {
		if !exists(s) {
			t.Errorf("deleted %s", s)
		}
	}
	if exists(gone) {
		t.Error("tm-dev-1 kept because of tm-dev-12's attic entry")
	}
}

// The days count from when the attic let the worktree go, not from when it was moved there.
func TestSessionClockStartsAfterAttic(t *testing.T) {
	x := sessionHarness(t, defaultDays)
	moved := filepath.Join(x.e.Cfg.Root, config.Dir, "attic", "tm-dev-1-20260101-000000")
	mkdir(t, moved)
	s := x.recorded(t, "tm-dev-1", 1)
	x.reconcile()
	x.sweepAfter(30 * day)
	if err := os.Remove(moved); err != nil {
		t.Fatal(err)
	}
	x.sweepAfter(2 * time.Hour)
	if !exists(s) {
		t.Fatal("deleted as soon as the attic entry went")
	}
	x.sweepAfter(7 * day)
	if exists(s) {
		t.Fatal("still there 7 days after the attic entry went")
	}
}

func TestSessionsStayWhenCheckoutsUnreadable(t *testing.T) {
	x := sessionHarness(t, 0)
	if err := os.WriteFile(filepath.Join(x.e.Cfg.Root, config.Dir, "attic"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s := x.recorded(t, "tm-dev-1", 1)
	x.e.sweepSessions()
	if !exists(s) {
		t.Fatal("deleted without knowing what the attic holds")
	}
}

// Two repos may share a worktree directory, and names can repeat.
func TestUnrecordedSessionsStay(t *testing.T) {
	x := sessionHarness(t, 0)
	ours, other := x.recorded(t, "tm-dev-1", 1), storedSession(t, "tm-dev-1", testID(2))
	x.e.sweepSessions()
	if exists(ours) || !exists(other) {
		t.Fatalf("ours there %v, other there %v", exists(ours), exists(other))
	}
}

func TestEarlierSessionsAdoptedFromItems(t *testing.T) {
	x := sessionHarness(t, defaultDays)
	s := storedSession(t, "tm-dev-1", testID(1))
	x.e.St.Items["old"] = &state.Item{ID: "old", Phase: state.PhaseDone, WorkerSessions: []string{testID(1)}}
	x.e.sweepSessions()
	if got := x.e.St.WorktreeSessions[testID(1)].Worktree; got != "tm-dev-1" || !exists(s) {
		t.Fatalf("adopted as %q, there %v", got, exists(s))
	}
	x.c.add(7 * day)
	x.e.sweepSessions()
	if exists(s) {
		t.Fatal("still there after 7 days")
	}
}

func TestAdoptionRunsOnce(t *testing.T) {
	x := sessionHarness(t, 0)
	x.e.sweepSessions()
	s := storedSession(t, "tm-dev-1", testID(1))
	x.e.St.Items["old"] = &state.Item{ID: "old", Phase: state.PhaseDone, WorkerSessions: []string{testID(1)}}
	x.e.sweepSessions()
	if !exists(s) {
		t.Fatal("a session restored later was claimed again")
	}
}

func TestOnlyStartedSessionsAreRecorded(t *testing.T) {
	x := sessionHarness(t, defaultDays)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	a := x.e.St.Agents["tm-dev-1"]
	if a == nil || a.Worktree == "" {
		t.Fatalf("not spawned in a worktree: %+v", a)
	}
	if got := x.e.St.WorktreeSessions[a.Session].Worktree; got != filepath.Base(a.Worktree) {
		t.Errorf("started session recorded under %q", got)
	}
	var ha herdr.Agent
	if err := json.Unmarshal([]byte(`{"agent_session":{"value":"`+testID(9)+`"}}`), &ha); err != nil {
		t.Fatal(err)
	}
	x.e.noteSession(a, ha)
	if _, ok := x.e.St.WorktreeSessions[testID(9)]; ok {
		t.Error("a session the user may have resumed in the pane is up for deletion")
	}
}

func TestSessionStaysWhileAnAgentRunsIt(t *testing.T) {
	x := sessionHarness(t, 0)
	s := x.recorded(t, "tm-dev-1", 1)
	x.e.St.Agents["tm-dev-2"] = &state.Agent{Name: "tm-dev-2", SeenSession: testID(1)}
	x.e.sweepSessions()
	if !exists(s) {
		t.Fatal("deleted a session in use")
	}
}

func TestSessionsSettleOneByOne(t *testing.T) {
	x := sessionHarness(t, 0)
	fine, missing, broken := x.recorded(t, "tm-dev-1", 1), testID(2), testID(3)
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	x.e.keepSessionRecord(missing, sessions.Place{Kind: "pi", Store: "/nonexistent/store", Worktree: "tm-dev-2"})
	x.e.keepSessionRecord(broken, sessions.Place{Kind: "pi", Store: notADir, Worktree: "tm-dev-3"})
	for n := range 50 { // enough that one comes before the fine one, whatever the map order
		x.e.keepSessionRecord(testID(100+n), sessions.Place{Kind: "pi", Store: notADir, Worktree: "tm-dev-3"})
	}
	x.e.sweepSessions()
	if _, left := x.e.St.WorktreeSessions[testID(1)]; left || exists(fine) {
		t.Error("another session's trouble held up a deleted one")
	}
	for _, id := range []string{missing, broken} {
		if _, ok := x.e.St.WorktreeSessions[id]; !ok {
			t.Errorf("%s forgotten without looking in its store", id)
		}
	}
}

// Without a session flag herdr reports the ID; a spawn that fails after that still left a session.
func TestReportedSessionRecordedWhenSpawnFails(t *testing.T) {
	x := sessionHarness(t, defaultDays)
	kind := x.e.Cfg.Agents["claude"]
	kind.SessionFlag = ""
	x.e.Cfg.Agents["claude"] = kind
	x.h.onStart = func(name string) {
		setAgentSession(x, name, testID(9))
		x.e.mu.Lock()
		x.e.St.Items[x.e.St.Agents[name].ItemID].Phase = state.PhaseDone // no longer wanted: cancelled before its first prompt
		x.e.mu.Unlock()
	}
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	if x.e.St.Agents["tm-dev-1"] != nil {
		t.Fatal("the spawn was not cancelled")
	}
	if got := x.e.St.WorktreeSessions[testID(9)].Worktree; got == "" {
		t.Fatalf("reported session lost: %v", x.e.St.WorktreeSessions)
	}
}

func TestSessionStaysWhileTheCoordinatorHasIt(t *testing.T) {
	x := sessionHarness(t, 2)
	s := x.recorded(t, "tm-dev-1", 1)
	x.e.St.Coord.Session = testID(1)
	x.e.sweepSessions()
	x.c.add(30 * day)
	x.e.sweepSessions()
	if !exists(s) {
		t.Fatal("deleted the coordinator's session")
	}
	x.e.St.Coord.Session = testID(2)
	x.e.sweepSessions()
	if !exists(s) {
		t.Fatal("the days did not start when the coordinator left the session")
	}
	x.c.add(2 * day)
	x.e.sweepSessions()
	if exists(s) {
		t.Fatal("still there 2 days after the coordinator left it")
	}
}

func TestSessionReportedAsPathIsRunning(t *testing.T) {
	x := sessionHarness(t, 0)
	path := "/home/u/.pi/agent/sessions/--r--/2026-01-01T00-00-00-000Z_" + testID(1) + ".jsonl"
	x.e.St.Coord.Session = path
	if !x.e.sessionRunning(testID(1)) {
		t.Error("the coordinator's session is not seen as running")
	}
	x.e.St.Coord.Session = ""
	x.e.St.Agents["tm-dev-2"] = &state.Agent{Name: "tm-dev-2", SeenSession: path}
	if !x.e.sessionRunning(testID(1)) || x.e.sessionRunning(testID(2)) {
		t.Error("a worker's session is not told apart")
	}
}
