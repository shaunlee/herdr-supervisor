package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/coord"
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
	if !rec.Launched || rec.Terminal == "" || rec.Terminal == ha.TerminalID {
		e.takeCoordinator(ctx, ha)
		return
	}
	lasts := e.coordDoubtLasts(ha)
	unlock, lockErr := e.lockCoord()
	if errors.Is(lockErr, coord.ErrBusy) {
		return // `sup start` is starting one, and tells us when it is done
	}
	if lockErr != nil {
		unlock = func() {}
	}
	l := coordPaneOf(rec)
	l.Pane = ha.PaneID
	owner, err := e.identify(ctx, l)
	switch {
	case err == nil && owner == paneSame:
		if ha.TerminalID != "" {
			e.logf("coordinator %s runs in terminal %s now (was %s), its process is the same", rec.Name, ha.TerminalID, rec.Terminal)
		}
		e.takeCoordinator(ctx, ha)
	case err == nil && owner == paneRestarted && ha.TerminalID != "" && (lockErr == nil || lasts):
		rec.Pane, rec.Terminal, rec.Kind = ha.PaneID, ha.TerminalID, ha.Agent
		why := e.cannotRestart(rec)
		if lockErr != nil {
			why = lockErr.Error()
		}
		if why != "" {
			e.takeUnknownCoordinator(ctx, ha, "herdr restarted the coordinator without its role and permissions, and sup cannot restart it properly: "+why)
			break
		}
		e.coordDoubt = coordDoubt{}
		e.startCoordRestart(coordRestart{rec: rec, afterHerdr: true, unlock: unlock})
		return
	case err == nil && owner == paneEither && ha.TerminalID != "":
		e.takeUnknownCoordinator(ctx, ha, "The coordinator runs in a new terminal. If the computer or herdr restarted, it lost its role and permissions: run `sup coordinator restart`.")
	case lasts && ha.TerminalID == "":
		e.takeUnknownCoordinator(ctx, ha, fmt.Sprintf("herdr does not say which terminal the coordinator runs in, so whether it is still the one sup started cannot be told, and sup cannot restart it. Look at `herdr agent get %s`: once it shows a terminal_id, `sup coordinator restart` works again.", rec.Name))
	case lasts:
		e.takeUnknownCoordinator(ctx, ha, "Whether the coordinator is still the one sup started cannot be told. If it does not act as the coordinator, run `sup coordinator restart`.")
	}
	unlock()
}

func (e *Engine) takeCoordinator(ctx context.Context, ha herdr.Agent) {
	e.coordDoubt = coordDoubt{}
	e.noteCoordinator(ha)
	if rec := &e.St.Coord; rec.Launched && rec.Shell == "" {
		rec.Shell, _ = e.confirmPane(ctx, coordPaneOf(*rec)) // unread: the next poll tries again
	}
}

// takeUnknownCoordinator starts the record over: what it held was of another process.
func (e *Engine) takeUnknownCoordinator(ctx context.Context, ha herdr.Agent, text string) {
	e.St.Coord.Terminal, e.St.Coord.Shell = "", ""
	e.takeCoordinator(ctx, ha)
	e.logf("%s", text)
	e.msgNow("supervisor", "", text+" This is for the human: tell them.")
	_ = e.notify(ctx, fmt.Sprintf("[%s] coordinator needs a look", e.Cfg.Team), text)
}

// coordDoubt is since when it is unclear who runs in that terminal.
type coordDoubt struct {
	since          time.Time
	pane, terminal string
}

func (e *Engine) coordDoubtLasts(ha herdr.Agent) bool {
	if d := e.coordDoubt; d.since.IsZero() || d.pane != ha.PaneID || d.terminal != ha.TerminalID {
		e.coordDoubt = coordDoubt{since: e.Now(), pane: ha.PaneID, terminal: ha.TerminalID}
	}
	return e.Now().Sub(e.coordDoubt.since) >= doubtFor
}

// lockCoord keeps `sup start` and the daemon from starting or ending the
// coordinator at the same time.
func (e *Engine) lockCoord() (unlock func(), err error) {
	if e.CoordLock == nil {
		return func() {}, nil
	}
	return e.CoordLock()
}
