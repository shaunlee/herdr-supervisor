package engine

import (
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/coord"
	"github.com/shaunlee/herdr-supervisor/internal/state"
)

// coordBack is a running coordinator, its shell on record, in a pane that herdr
// then gives a new terminal.
func coordBack(t *testing.T, keepShell bool) *harness {
	t.Helper()
	x := coordHarness(t)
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
		if started(x) != comes || !comes && timesTold(x, "is still the one sup started cannot be told") != 1 {
			t.Fatalf("session comes %v: started %v", comes, started(x))
		}
	}
}

// Only its shell came back: that is for `sup start`, and the human is told.
func TestCoordinatorShellAloneIsNotStarted(t *testing.T) {
	x := coordBack(t, false)
	x.h.agents["tm-coord"].AgentSession = nil
	x.poll() // in doubt, and then it is gone
	delete(x.h.agents, "tm-coord")
	x.e.mu.Lock()
	x.e.msgNow("supervisor", "", "hello coordinator")
	x.e.mu.Unlock()
	for range 2 {
		x.c.add(time.Hour)
		x.poll()
		x.e.Wait()
	}
	if started(x) || len(x.h.runs) != 0 || len(x.h.notes) == 0 {
		t.Fatalf("started %v, typed %v, notified %q", started(x), x.h.runs, x.h.notes)
	}
}

// The human changes to another conversation while the restart waits.
func TestCoordinatorSwitchedToAnotherSessionIsNotEnded(t *testing.T) {
	for _, now := range []string{"S2", ""} {
		x := coordBack(t, false)
		x.h.setStatus("tm-coord", "working")
		x.poll()
		if x.e.coordRestart == "" {
			t.Fatal("no restart scheduled")
		}
		x.h.mu.Lock()
		x.h.agents["tm-coord"].AgentSession = session(now)
		x.h.agents["tm-coord"].Status = "idle"
		x.h.mu.Unlock()
		x.e.Wait()
		for range 3 {
			x.poll()
			x.e.Wait()
		}
		if started(x) || slices.Contains(x.h.allPrompts("tm-coord"), "/exit") || timesTold(x, "not in the session it had any more") != 1 {
			t.Fatalf("session %q: started %v, prompts %q", now, started(x), x.h.allPrompts("tm-coord"))
		}
		if now != "" && x.e.St.Coord.Session != now {
			t.Fatalf("record %+v", x.e.St.Coord)
		}
	}
}

// Something changes after the screen was found quiet: the exit command must not follow.
func TestCoordinatorChangedRightBeforeTheExitIsNotEnded(t *testing.T) {
	for _, how := range []string{"other session", "other agent", "other terminal", "working", "unreadable"} {
		x := coordBack(t, false)
		changed := false
		x.h.onANSI = func() {
			x.h.mu.Lock()
			defer x.h.mu.Unlock()
			changed = true
			a := x.h.agents["tm-coord"]
			switch how {
			case "other session":
				a.AgentSession = session("S2")
			case "other agent":
				a.Agent = "codex"
			case "other terminal":
				a.TerminalID = "term-9"
			case "working":
				a.Status = "working"
			case "unreadable":
				x.h.getErr = map[string]error{"tm-coord": errors.New("timeout")}
			}
		}
		x.poll()
		x.e.Wait()
		if !changed {
			t.Fatal("the screen was not read")
		}
		if started(x) || slices.Contains(x.h.allPrompts("tm-coord"), "/exit") || timesTold(x, "it keeps running like that") != 1 {
			t.Fatalf("%s: started %v, prompts %q", how, started(x), x.h.allPrompts("tm-coord"))
		}
	}
}

// A lock that cannot be taken at all is not `sup start` at work: the human is
// told, and messages are not held for ever.
func TestCoordinatorLockBroken(t *testing.T) {
	for _, mended := range []bool{false, true} {
		x := coordBack(t, false)
		lockErr := errors.New("permission denied")
		x.e.CoordLock = func() (func(), error) { return func() {}, lockErr }
		x.poll()
		x.e.Wait()
		if started(x) || x.e.St.Coord.Terminal != "term-0" {
			t.Fatalf("started %v, record %+v", started(x), x.e.St.Coord)
		}
		if mended {
			lockErr = nil
		}
		for range 3 {
			x.c.add(time.Hour)
			x.poll()
			x.e.Wait()
		}
		if started(x) != mended || slices.Contains(x.h.allPrompts("tm-coord"), "/exit") != mended {
			t.Fatalf("mended %v: started %v", mended, started(x))
		}
		if !mended && (timesTold(x, "permission denied") != 1 || len(x.h.notes) != 1 || len(x.h.allPrompts("tm-coord")) == 0) {
			t.Fatalf("told %d times, notified %q, delivered %q", timesTold(x, "permission denied"), x.h.notes, x.h.allPrompts("tm-coord"))
		}
	}
}

// herdr leaves out the terminal first: what is there is not learnt as evidence.
func TestCoordinatorWithoutTerminalIsNotLearnt(t *testing.T) {
	for _, lasts := range []bool{false, true} {
		x := coordBack(t, false)
		x.h.agents["tm-coord"].AgentSession = session("S2")
		x.h.agents["tm-coord"].TerminalID = ""
		x.e.mu.Lock()
		x.e.msgNow("supervisor", "", "hello coordinator")
		x.e.mu.Unlock()
		x.poll()
		if x.e.St.Coord.Session != "S1" || len(x.h.allPrompts("tm-coord")) != 0 {
			t.Fatalf("record %+v, prompts %q", x.e.St.Coord, x.h.allPrompts("tm-coord"))
		}
		if lasts {
			x.c.add(time.Hour)
			x.poll()
			if x.e.St.Coord.Terminal != "" || timesTold(x, "once it shows a terminal_id") != 1 || timesTold(x, "run `sup coordinator restart`") != 0 {
				t.Fatalf("record %+v; advice that cannot work, or none", x.e.St.Coord)
			}
			if _, err := x.e.RestartCoordinator(false); err == nil {
				t.Fatal("restarted without knowing its terminal")
			}
		}
		x.h.agents["tm-coord"].TerminalID = "term-new"
		for range 3 {
			x.poll()
			x.e.Wait()
			x.c.add(time.Hour)
		}
		if started(x) || slices.Contains(x.h.allPrompts("tm-coord"), "/exit") || x.e.St.Coord.Terminal != "term-new" {
			t.Fatalf("lasts %v: started %v, record %+v", lasts, started(x), x.e.St.Coord)
		}
		if timesTold(x, "This is for the human") != 1 {
			t.Fatalf("lasts %v: told %d times", lasts, timesTold(x, "This is for the human"))
		}
	}
}

// `sup start` works on it: the daemon neither ends what it just started nor
// learns from it, until `sup start` says what it made.
func TestCoordinatorBeingStartedIsLeftToSupStart(t *testing.T) {
	x := coordBack(t, false)
	busy := true
	var locks atomic.Int32
	x.e.CoordLock = func() (func(), error) {
		if busy {
			return nil, coord.ErrBusy
		}
		locks.Add(1)
		return func() { locks.Add(-1) }, nil
	}
	for range 3 {
		x.poll()
		x.e.Wait()
		x.c.add(time.Hour)
	}
	if started(x) || x.e.St.Coord.Terminal != "term-0" {
		t.Fatalf("started %v, record %+v", started(x), x.e.St.Coord)
	}
	if _, err := x.e.RestartCoordinator(false); err == nil {
		t.Fatal("restarted while `sup start` runs")
	}
	if _, err := x.e.SetCoordinator(state.CoordRecord{Name: "tm-coord", Pane: "w1:p0", Terminal: "term-new", Kind: "claude", Session: "S1", Launched: true}); err != nil {
		t.Fatal(err)
	}
	if x.e.coordDoubt != (coordDoubt{}) {
		t.Fatal("still in doubt about what `sup start` made")
	}
	busy = false
	x.poll()
	x.e.Wait()
	if started(x) {
		t.Fatal("restarted what `sup start` made")
	}
	x.h.setStatus("tm-coord", "working") // it waits
	if _, err := x.e.RestartCoordinator(false); err != nil {
		t.Fatal(err)
	}
	if locks.Load() != 1 {
		t.Fatal("a restart does not hold the lock")
	}
	x.h.setStatus("tm-coord", "idle")
	x.e.Wait()
	if !started(x) || locks.Load() != 0 {
		t.Fatalf("started %v, locks held %d", started(x), locks.Load())
	}
}

// A minute of doubt about one terminal says nothing about the next.
func TestCoordinatorDoubtStartsOverWithTheTerminal(t *testing.T) {
	x := coordBack(t, false)
	x.h.agents["tm-coord"].AgentSession = nil
	x.poll()
	x.c.add(50 * time.Second)
	x.h.mu.Lock()
	p := x.h.panes["w1:p0"]
	p.TerminalID, x.h.agents["tm-coord"].TerminalID = "term-3", "term-3"
	x.h.panes["w1:p0"] = p
	x.h.mu.Unlock()
	x.poll()
	x.c.add(50 * time.Second)
	x.poll()
	if x.e.St.Coord.Terminal != "term-0" {
		t.Fatal("taken in too soon")
	}
}

// The human quit it: same terminal, so it stays ended.
func TestCoordinatorEndedByTheHumanStaysEnded(t *testing.T) {
	x := coordHarness(t)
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
