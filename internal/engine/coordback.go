package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/state"
)

func coordPaneOf(rec state.CoordRecord) state.Leftover {
	return state.Leftover{Agent: rec.Name, Pane: rec.Pane, Terminal: rec.Terminal, Shell: rec.Shell, Session: rec.Session}
}

// settleCoordinator takes in what herdr says about the coordinator, unless herdr
// restarted it: herdr resumes it without its role and permissions, so it is
// restarted the way `sup coordinator restart` does. One the human started
// (`sup up`) is theirs to start again. Until it is known which, the record
// stays as it is: it is the evidence.
func (e *Engine) settleCoordinator(ctx context.Context, ha herdr.Agent) {
	rec := e.St.Coord
	if !rec.Launched || rec.Terminal == "" || ha.TerminalID == "" || rec.Terminal == ha.TerminalID {
		e.takeCoordinator(ctx, ha)
		return
	}
	l := coordPaneOf(rec)
	l.Pane = ha.PaneID
	owner, err := e.identify(ctx, l)
	switch {
	case err == nil && owner == paneSame:
		e.logf("coordinator %s runs in terminal %s now (was %s), its process is the same", rec.Name, ha.TerminalID, rec.Terminal)
		e.takeCoordinator(ctx, ha)
	case err == nil && owner == paneRestarted:
		e.coordDoubt = time.Time{}
		rec.Pane, rec.Terminal, rec.Kind = ha.PaneID, ha.TerminalID, ha.Agent
		if why := e.cannotRestart(rec); why != "" {
			e.takeCoordinator(ctx, ha)
			e.askCoordRestart(ctx, "herdr restarted the coordinator without its role and permissions, and sup cannot restart it properly: "+why)
			return
		}
		e.startCoordRestart(coordRestart{rec: rec, afterHerdr: true})
	case err == nil && owner == paneEither:
		e.takeCoordinator(ctx, ha)
		e.askCoordRestart(ctx, "The coordinator runs in a new terminal. If the computer or herdr restarted, it lost its role and permissions: run `sup coordinator restart`.")
	case e.coordDoubtLasts():
		e.takeCoordinator(ctx, ha)
		e.askCoordRestart(ctx, "The coordinator runs in a new terminal and not in the session it had. If it does not act as the coordinator, run `sup coordinator restart`.")
	}
}

func (e *Engine) takeCoordinator(ctx context.Context, ha herdr.Agent) {
	e.coordDoubt = time.Time{}
	if rec := &e.St.Coord; rec.Terminal != ha.TerminalID && ha.TerminalID != "" {
		rec.Shell = ""
	}
	e.noteCoordinator(ha)
	if rec := &e.St.Coord; rec.Launched && rec.Shell == "" {
		rec.Shell, _ = e.confirmPane(ctx, coordPaneOf(*rec)) // unread: the next poll tries again
	}
}

// coordShellBack: herdr restarted and brought back only the coordinator's shell.
// It is left alone for a while: herdr may still resume the agent, and the human
// may be running `sup start`.
func (e *Engine) coordShellBack(ctx context.Context) {
	rec := e.St.Coord
	owner, err := paneGone, error(nil)
	if rec.Shell != "" && e.cannotRestart(rec) == "" {
		owner, err = e.identify(ctx, coordPaneOf(rec))
	}
	if err != nil || owner != paneRestarted {
		e.coordDoubt = time.Time{}
		return
	}
	if !e.coordDoubtLasts() {
		return
	}
	e.coordDoubt = time.Time{}
	p, err := e.Herdr.PaneGet(ctx, rec.Pane)
	if err != nil || p.TerminalID == "" || !e.shellIdle(ctx, rec.Pane) {
		return // somebody uses it: the human is told that the coordinator is missing
	}
	rec.Terminal = p.TerminalID
	e.startCoordRestart(coordRestart{rec: rec, afterHerdr: true, quit: true})
}

func (e *Engine) shellIdle(ctx context.Context, pane string) bool {
	if e.HasChildren == nil {
		return false
	}
	pid, err := e.Herdr.PaneShellPID(ctx, pane)
	if err != nil || pid <= 0 {
		return false
	}
	busy, err := e.HasChildren(pid)
	return err == nil && !busy
}

func (e *Engine) coordDoubtLasts() bool {
	if e.coordDoubt.IsZero() {
		e.coordDoubt = e.Now()
	}
	return e.Now().Sub(e.coordDoubt) >= doubtFor
}

func (e *Engine) askCoordRestart(ctx context.Context, text string) {
	e.logf("%s", text)
	e.msgNow("supervisor", "", text+" This is for the human: tell them.")
	_ = e.notify(ctx, fmt.Sprintf("[%s] coordinator needs a look", e.Cfg.Team), text)
}
