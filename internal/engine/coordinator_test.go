package engine

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/coord"
	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/state"
)

// coordHarness: a harness whose coordinator tm-coord was started by `sup
// start` in pane w1:p0 (terminal term-0) with claude session S1, and short
// restart timings.
func coordHarness(t *testing.T) *harness {
	t.Helper()
	x := newHarness(t, nil)
	x.h.mu.Lock()
	x.h.panes["w1:p0"] = herdr.Pane{PaneID: "w1:p0", TabID: "w1:t0", WorkspaceID: "w1", TerminalID: "term-0", ForegroundCwd: x.e.Cfg.Root}
	x.h.agents["tm-coord"].TerminalID = "term-0"
	x.h.agents["tm-coord"].Agent = "claude"
	x.h.quitOn = "/exit"
	x.h.mu.Unlock()
	x.e.St.Coord = state.CoordRecord{Name: "tm-coord", Pane: "w1:p0", Terminal: "term-0", Kind: "claude", Session: "S1", Launched: true}
	old := []time.Duration{restartIdleWait, restartExitWait, upgradeWait, restartPoll, coordStillFor}
	restartIdleWait, restartExitWait, upgradeWait, restartPoll, coordStillFor = 300*time.Millisecond, 300*time.Millisecond, 300*time.Millisecond, 5*time.Millisecond, 0
	t.Cleanup(func() {
		restartIdleWait, restartExitWait, upgradeWait, restartPoll, coordStillFor = old[0], old[1], old[2], old[3], old[4]
	})
	dir := t.TempDir() // claude transcripts: S1 has one
	os.MkdirAll(filepath.Join(dir, "projects", "-repo"), 0o700)
	os.WriteFile(filepath.Join(dir, "projects", "-repo", "S1.jsonl"), []byte("{}\n"), 0o600)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	return x
}

// (a) quit and started again by hand in the same pane: herdr knows it by pane
// only; the supervisor names it again and delivers to it.
func TestCoordinatorReattachedAfterManualRestart(t *testing.T) {
	x := coordHarness(t)
	x.h.mu.Lock()
	delete(x.h.agents, "tm-coord")
	x.h.agents["pane:w1:p0"] = &herdr.Agent{Agent: "claude", Status: "idle", PaneID: "w1:p0", TerminalID: "term-0"}
	x.h.mu.Unlock()
	x.e.mu.Lock()
	x.e.msgNow("supervisor", "", "hello coordinator")
	x.e.mu.Unlock()
	x.poll()
	if !x.e.coordSeen {
		t.Fatal("coordinator not re-attached")
	}
	if _, err := x.h.AgentGet(nil, "tm-coord"); err != nil {
		t.Fatal("not named tm-coord again")
	}
	x.c.add(time.Minute)
	x.poll()
	x.poll()
	if !strings.Contains(x.h.lastPrompt("tm-coord"), "hello coordinator") {
		t.Fatalf("queued message not delivered: %q", x.h.lastPrompt("tm-coord"))
	}
}

// Not adopted: another terminal in the same pane id, a named agent, or a pane
// one of our workers runs in.
func TestCoordinatorNotAdoptedElsewhere(t *testing.T) {
	for _, tc := range []struct {
		name string
		ag   herdr.Agent
	}{
		{"other terminal", herdr.Agent{Agent: "claude", Status: "idle", PaneID: "w1:p0", TerminalID: "term-99"}},
		{"named agent", herdr.Agent{Name: "someone", Agent: "claude", Status: "idle", PaneID: "w1:p0", TerminalID: "term-0"}},
	} {
		x := coordHarness(t)
		x.h.mu.Lock()
		delete(x.h.agents, "tm-coord")
		a := tc.ag
		x.h.agents["k"] = &a
		x.h.mu.Unlock()
		x.poll()
		if x.e.coordSeen {
			t.Fatalf("%s: adopted", tc.name)
		}
	}
}

// (c) restart: quit when idle, start again in the same pane, resume S1.
func TestCoordinatorRestartResumes(t *testing.T) {
	x := coordHarness(t)
	if _, err := x.e.RestartCoordinator(false); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	if x.e.coordRestart != "" {
		t.Fatalf("restart still marked running: %q", x.e.coordRestart)
	}
	if ps := x.h.allPrompts("tm-coord"); len(ps) == 0 || ps[0] != "/exit" {
		t.Fatalf("no /exit: %q", ps)
	}
	args := x.h.startArgs["tm-coord"]
	if len(args) < 2 || args[0] != "--resume" || args[1] != "S1" {
		t.Fatalf("not resumed: %q", args)
	}
	a, _ := x.h.AgentGet(nil, "tm-coord")
	if a.PaneID != "w1:p0" {
		t.Fatalf("started in %s, not its old pane", a.PaneID)
	}
	if c := x.e.St.Coord; c.Session != "S1" || c.Pane != "w1:p0" || !c.Launched {
		t.Fatalf("record %+v", c)
	}
	if !hasMsg(x, state.MsgFYI, "conversation was resumed") {
		t.Fatal("coordinator not told it was restarted")
	}
	if len(x.h.tabs) != 0 {
		t.Fatalf("opened a tab: %v", x.h.tabs)
	}
}

// A session with no transcript cannot be resumed: a fresh one, with a new id.
func TestCoordinatorRestartFreshWhenNoTranscript(t *testing.T) {
	x := coordHarness(t)
	x.e.St.Coord.Session = "EMPTY"
	if _, err := x.e.RestartCoordinator(false); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	args := strings.Join(x.h.startArgs["tm-coord"], " ")
	if strings.Contains(args, "--resume") || !strings.Contains(args, "--session-id") || strings.Contains(args, "EMPTY") {
		t.Fatalf("args %q", args)
	}
	if !hasMsg(x, state.MsgFYI, "NEW session") || len(x.h.notes) == 0 {
		t.Fatal("lost context not reported to the coordinator and the human")
	}
}

// --upgrade runs the configured command in the pane, then restarts; a failed
// upgrade still restarts the coordinator (old version) and tells the human.
func TestCoordinatorRestartUpgrade(t *testing.T) {
	x := coordHarness(t)
	if _, err := x.e.RestartCoordinator(true); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	runs := strings.Join(x.h.runs["w1:p0"], "\n")
	if !strings.Contains(runs, "command claude update") {
		t.Fatalf("upgrade not run: %q", runs)
	}
	if !hasMsg(x, state.MsgFYI, "(exit 0)") {
		t.Fatal("upgrade result not reported")
	}

	y := coordHarness(t)
	y.h.upgradeExit = "1"
	if _, err := y.e.RestartCoordinator(true); err != nil {
		t.Fatal(err)
	}
	y.e.Wait()
	if _, err := y.h.AgentGet(nil, "tm-coord"); err != nil || !hasMsg(y, state.MsgFYI, "upgrade FAILED") || len(y.h.notes) == 0 {
		t.Fatalf("failed upgrade: running %v, notes %v", err == nil, y.h.notes)
	}
}

// Busy the whole time: no /exit, the coordinator keeps running, the human is told.
func TestCoordinatorRestartWaitsForIdle(t *testing.T) {
	x := coordHarness(t)
	x.h.setStatus("tm-coord", "working")
	if _, err := x.e.RestartCoordinator(false); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	for _, p := range x.h.allPrompts("tm-coord") {
		if p == "/exit" {
			t.Fatal("quit a busy coordinator")
		}
	}
	if x.e.coordRestart != "" || !hasMsg(x, state.MsgFailed, "keeps running") || len(x.h.notes) == 0 {
		t.Fatalf("restart %q, notes %v", x.e.coordRestart, x.h.notes)
	}
}

// Refused: a coordinator sup did not start, a kind without exit_command, or
// --upgrade without upgrade_cmd; one restart at a time.
func TestCoordinatorRestartRefused(t *testing.T) {
	x := coordHarness(t)
	x.e.St.Coord.Launched = false
	if _, err := x.e.RestartCoordinator(false); err == nil {
		t.Fatal("restarted a coordinator sup did not start")
	}
	x = coordHarness(t)
	c := x.e.Cfg.Agents["claude"]
	c.UpgradeCmd = ""
	x.e.Cfg.Agents["claude"] = c
	if _, err := x.e.RestartCoordinator(true); err == nil {
		t.Fatal("--upgrade without upgrade_cmd")
	}
	c.ExitCommand = ""
	x.e.Cfg.Agents["claude"] = c
	if _, err := x.e.RestartCoordinator(false); err == nil {
		t.Fatal("no exit_command")
	}
	x = coordHarness(t)
	x.h.setStatus("tm-coord", "working")
	if _, err := x.e.RestartCoordinator(false); err != nil {
		t.Fatal(err)
	}
	if _, err := x.e.RestartCoordinator(false); err == nil {
		t.Fatal("second restart while one runs")
	}
	x.e.Wait()
}

// Messages wait during the restart and reach the restarted coordinator.
func TestCoordinatorRestartHoldsDeliveries(t *testing.T) {
	x := coordHarness(t)
	x.h.onStart = func(name string) {
		x.e.mu.Lock()
		x.e.msg(state.MsgFYI, "supervisor", "", "news during restart", false)
		x.e.mu.Unlock()
		x.poll()
		x.c.add(time.Minute)
		x.poll()
		x.poll() // all checks pass but the restart: must not type into the starting coordinator
	}
	if _, err := x.e.RestartCoordinator(false); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	for _, p := range x.h.allPrompts("tm-coord") {
		if strings.Contains(p, "news during restart") {
			t.Fatal("delivered during the restart")
		}
	}
	x.poll() // sees the restarted coordinator
	x.c.add(time.Minute)
	x.poll()
	x.poll()
	if !strings.Contains(x.h.lastPrompt("tm-coord"), "news during restart") {
		t.Fatalf("held message not delivered after: %q", x.h.lastPrompt("tm-coord"))
	}
}

// What a stuck pane shows stays in the pane: the failure is logged, kept in
// the inbox and sent as a desktop notification.
func TestCoordinatorRestartKeepsScreenPrivate(t *testing.T) {
	x := coordHarness(t)
	old := coord.BusyRetry
	coord.BusyRetry = time.Millisecond
	t.Cleanup(func() { coord.BusyRetry = old })
	var logged strings.Builder
	x.e.Log = log.New(&logged, "", 0)
	x.h.mu.Lock()
	x.h.startErr = &herdr.Error{Code: "agent_pane_busy", Message: "not an available shell"}
	x.h.screens["w1:p0"] = "TOKEN=private-marker"
	x.h.mu.Unlock()
	if _, err := x.e.RestartCoordinator(false); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	if !hasMsg(x, state.MsgFailed, "pane w1:p0 did not reach its prompt") || len(x.h.notes) == 0 {
		t.Fatalf("stuck pane not reported: notes %q", x.h.notes)
	}
	saved, err := json.Marshal(x.e.St)
	if err != nil {
		t.Fatal(err)
	}
	for where, text := range map[string]string{"state": string(saved), "notification": strings.Join(x.h.notes, "\n"), "log": logged.String()} {
		if strings.Contains(text, "private-marker") {
			t.Errorf("the pane's screen reached the %s: %s", where, text)
		}
	}
}
