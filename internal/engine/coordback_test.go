package engine

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/state"
)

// coordBack is a running coordinator, its shell on record, in a pane that herdr
// then gives a new terminal.
func coordBack(t *testing.T, keepShell bool) *harness {
	t.Helper()
	x := coordHarness(t)
	x.e.HasChildren = func(int) (bool, error) { return false, nil }
	x.h.agents["tm-coord"].AgentSession = session("S1")
	setLabel(x, "w1:p0", "tm-coord")
	x.poll()
	if x.e.St.Coord.Shell == "" {
		t.Fatal("its shell is not recorded")
	}
	x.h.mu.Lock()
	defer x.h.mu.Unlock()
	p := x.h.panes["w1:p0"]
	shell := x.h.shellOf(p.TerminalID)
	p.TerminalID = "term-new"
	if keepShell {
		x.h.shells[p.TerminalID] = shell
	}
	x.h.panes["w1:p0"] = p
	x.h.agents["tm-coord"].TerminalID = "term-new"
	return x
}

func started(x *harness) bool { return len(x.h.startArgs["tm-coord"]) > 0 }

func TestCoordinatorRestartedByHerdrGetsItsRoleBack(t *testing.T) {
	x := coordBack(t, false)
	x.poll()
	x.e.Wait()
	args := x.h.startArgs["tm-coord"]
	if ps := x.h.allPrompts("tm-coord"); len(ps) == 0 || ps[0] != "/exit" {
		t.Fatalf("not ended first: %q", ps)
	}
	if !slices.Contains(args, "--append-system-prompt-file") || !slices.Contains(args, "--allowedTools") || args[0] != "--resume" || args[1] != "S1" {
		t.Fatalf("started with %q", args)
	}
	if c := x.e.St.Coord; c.Pane != "w1:p0" || c.Terminal != "term-new" || c.Session != "S1" || !c.Launched {
		t.Fatalf("record %+v", c)
	}
	if timesTold(x, "without your role and permissions") != 1 {
		t.Fatal("the coordinator was not told")
	}
	x.h.startArgs = nil
	for range 3 {
		x.poll()
		x.e.Wait()
	}
	if started(x) || x.e.St.Coord.Shell == "" {
		t.Fatalf("restarted again: %v, shell %q", started(x), x.e.St.Coord.Shell)
	}
}

func TestCoordinatorBusyAfterHerdrRestartIsLeftRunning(t *testing.T) {
	x := coordBack(t, false)
	x.h.setStatus("tm-coord", "working")
	for range 3 {
		x.poll()
		x.e.Wait()
	}
	if started(x) || slices.Contains(x.h.allPrompts("tm-coord"), "/exit") {
		t.Fatal("ended while it worked")
	}
	if timesTold(x, "run `sup coordinator restart`") != 1 {
		t.Fatalf("told %d times", timesTold(x, "run `sup coordinator restart`"))
	}
	x.h.setStatus("tm-coord", "idle")
	if _, err := x.e.RestartCoordinator(false); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	if !started(x) {
		t.Fatal("cannot be restarted by hand afterwards")
	}
}

func TestCoordinatorIsKept(t *testing.T) {
	for _, how := range []string{"handoff", "the human's own", "older record", "no exit command"} {
		x := coordBack(t, how == "handoff")
		switch how {
		case "the human's own":
			x.e.St.Coord.Launched = false
		case "older record":
			x.e.St.Coord.Shell = ""
		case "no exit command":
			kc := x.e.Cfg.Agents["claude"]
			kc.ExitCommand = ""
			x.e.Cfg.Agents["claude"] = kc
		}
		for range 3 {
			x.poll()
			x.e.Wait()
			x.c.add(time.Hour)
		}
		if started(x) || slices.Contains(x.h.allPrompts("tm-coord"), "/exit") || !x.e.coordSeen || x.e.St.Coord.Terminal != "term-new" {
			t.Fatalf("%s: started %v, seen %v, record %+v", how, started(x), x.e.coordSeen, x.e.St.Coord)
		}
		want := 0
		if how == "older record" || how == "no exit command" {
			want = 1
		}
		if how == "older record" && timesTold(x, "If the computer or herdr restarted") != 1 {
			t.Fatal("not told why it is asked")
		}
		if n := timesTold(x, "This is for the human"); n != want || len(x.h.notes) != want {
			t.Fatalf("%s: told %d times, %d notifications, want %d", how, n, len(x.h.notes), want)
		}
	}
}

// Its session may be reported late: nothing is recorded or delivered meanwhile.
func TestCoordinatorWithLateSession(t *testing.T) {
	for _, comes := range []bool{true, false} {
		x := coordBack(t, false)
		x.h.agents["tm-coord"].AgentSession = nil
		x.e.mu.Lock()
		x.e.msgNow("supervisor", "", "hello coordinator")
		x.e.mu.Unlock()
		for range 3 {
			x.c.add(15 * time.Second)
			x.poll()
		}
		if len(x.h.allPrompts("tm-coord")) != 0 || x.e.St.Coord.Terminal != "term-0" || started(x) {
			t.Fatalf("prompts %q, record %+v", x.h.allPrompts("tm-coord"), x.e.St.Coord)
		}
		if comes {
			x.h.agents["tm-coord"].AgentSession = session("S1")
		}
		x.c.add(time.Hour)
		x.poll()
		x.e.Wait()
		if started(x) != comes || !comes && timesTold(x, "not in the session it had") != 1 {
			t.Fatalf("session comes %v: started %v", comes, started(x))
		}
	}
}

func TestCoordinatorShellLeftByAHerdrRestart(t *testing.T) {
	for _, c := range []struct {
		name string
		mut  func(x *harness)
		want bool
	}{
		{"idle shell", func(x *harness) {}, true},
		{"shell in use", func(x *harness) { x.e.HasChildren = func(int) (bool, error) { return true, nil } }, false},
		{"not our label", func(x *harness) { setLabel(x, "w1:p0", "mine") }, false},
		{"older record", func(x *harness) { x.e.St.Coord.Shell = "" }, false},
		{"resumed by hand", func(x *harness) {
			x.h.agents["hand"] = &herdr.Agent{Agent: "claude", Status: "idle", PaneID: "w1:p0", TerminalID: "term-new", AgentSession: session("S1")}
		}, false},
	} {
		x := coordBack(t, false)
		x.h.mu.Lock()
		delete(x.h.agents, "tm-coord")
		x.h.mu.Unlock()
		c.mut(x)
		x.e.mu.Lock()
		x.e.msgNow("supervisor", "", "hello coordinator")
		x.e.mu.Unlock()
		x.poll()
		x.e.Wait()
		if started(x) {
			t.Fatalf("%s: started at once", c.name)
		}
		x.c.add(2 * time.Minute)
		x.poll()
		x.e.Wait()
		if started(x) != c.want {
			t.Fatalf("%s: started %v", c.name, started(x))
		}
		if c.want {
			if a := x.h.startArgs["tm-coord"]; a[0] != "--resume" || a[1] != "S1" || slices.Contains(x.h.allPrompts("tm-coord"), "/exit") || len(x.h.tabs) != 0 {
				t.Fatalf("args %q, prompts %q, tabs %v", a, x.h.allPrompts("tm-coord"), x.h.tabs)
			}
		} else if len(x.h.notes) != 1 {
			t.Fatalf("%s: the human is not told that it is missing: %q", c.name, x.h.notes)
		}
	}
}

// The human quit it: same terminal, so it stays ended.
func TestCoordinatorEndedByTheHumanStaysEnded(t *testing.T) {
	x := coordHarness(t)
	x.e.HasChildren = func(int) (bool, error) { return false, nil }
	setLabel(x, "w1:p0", "tm-coord")
	x.poll()
	delete(x.h.agents, "tm-coord")
	for range 3 {
		x.c.add(time.Hour)
		x.poll()
		x.e.Wait()
	}
	if started(x) {
		t.Fatal("started again")
	}
}

// A start that fails leaves a record `sup start` can use: the same pane and session.
func TestFailedCoordinatorStartKeepsItsPaneOnRecord(t *testing.T) {
	x := coordBack(t, false)
	x.h.startErr = errors.New("no such command")
	x.poll()
	x.e.Wait()
	if c := x.e.St.Coord; c.Terminal != "term-new" || c.Pane != "w1:p0" || c.Session != "S1" || !c.Launched {
		t.Fatalf("record %+v", c)
	}
	if timesTold(x, "NOT running") != 1 || !hasMsg(x, state.MsgFailed, "sup start") {
		t.Fatal("not told")
	}
}

// Once taken in, a coordinator is known by the shell it has now: a handoff later
// is no restart.
func TestCoordinatorTakenInSurvivesAHandoff(t *testing.T) {
	x := coordBack(t, false)
	x.h.agents["tm-coord"].AgentSession = nil
	for range 2 {
		x.poll()
		x.c.add(time.Hour)
	}
	if x.e.St.Coord.Terminal != "term-new" {
		t.Fatal("not taken in")
	}
	x.h.agents["tm-coord"].AgentSession = session("S1")
	x.poll()
	x.h.mu.Lock()
	p := x.h.panes["w1:p0"]
	x.h.shells["term-3"] = x.h.shellOf(p.TerminalID)
	p.TerminalID, x.h.agents["tm-coord"].TerminalID = "term-3", "term-3"
	x.h.panes["w1:p0"] = p
	x.h.mu.Unlock()
	x.poll()
	x.e.Wait()
	if started(x) || x.e.St.Coord.Terminal != "term-3" {
		t.Fatalf("started %v, record %+v", started(x), x.e.St.Coord)
	}
}
