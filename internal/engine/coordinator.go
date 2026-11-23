package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/shaun/supervisor/internal/config"
	"github.com/shaun/supervisor/internal/coord"
	"github.com/shaun/supervisor/internal/herdr"
	"github.com/shaun/supervisor/internal/state"
)

// reattachCoordinator finds the coordinator again after its CLI was quit and
// started by hand in the same pane: herdr then knows the new agent by its pane
// only (the name is gone). It is adopted, and named again, only when that pane
// is still the same terminal, the agent has no name, and no worker of ours
// runs there. Caller holds e.mu.
func (e *Engine) reattachCoordinator(ctx context.Context, c string, byPane map[string]herdr.Agent) (herdr.Agent, bool) {
	rec := e.St.Coord
	if rec.Name != c || rec.Pane == "" || rec.Terminal == "" {
		return herdr.Agent{}, false
	}
	ha, ok := byPane[rec.Pane]
	if !ok || ha.Name != "" || ha.TerminalID != rec.Terminal {
		return herdr.Agent{}, false
	}
	for _, a := range e.St.Agents {
		if a.PaneID == rec.Pane {
			return herdr.Agent{}, false
		}
	}
	if err := e.Herdr.AgentRename(ctx, rec.Pane, c); err != nil {
		e.logf("re-attach coordinator in %s: %v", rec.Pane, err)
		return herdr.Agent{}, false
	}
	e.logf("coordinator %s re-attached: its %s was restarted in pane %s", c, ha.Agent, rec.Pane)
	ha.Name = c
	return ha, true
}

// noteCoordinator keeps the record of where the coordinator runs current.
// Caller holds e.mu.
func (e *Engine) noteCoordinator(c string, ha herdr.Agent) {
	rec := &e.St.Coord
	if rec.Name != c {
		if rec.Name != "" {
			return // recorded for another coordinator: SetCoordinator decides
		}
		*rec = state.CoordRecord{Name: c}
	}
	rec.Pane, rec.Kind = ha.PaneID, ha.Agent
	if ha.TerminalID != "" {
		rec.Terminal = ha.TerminalID
	}
	if ha.AgentSession != nil && ha.AgentSession.Value != "" {
		rec.Session = ha.AgentSession.Value
	}
}

// Timings of a coordinator restart (shortened in tests).
var (
	restartIdleWait = 10 * time.Minute // for the coordinator to finish its turn
	restartExitWait = time.Minute      // for its CLI to quit
	upgradeWait     = 15 * time.Minute // for the upgrade command
	restartPoll     = 2 * time.Second
)

// RestartCoordinator quits the coordinator once it is idle, optionally runs
// the kind's configured upgrade_cmd in its pane, and starts it again there with
// its conversation resumed. Deliveries wait meanwhile. Only for a coordinator
// `sup start` launched: sup knows how to start that one again.
func (e *Engine) RestartCoordinator(upgrade bool) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.coordRestart != "" {
		return "", fmt.Errorf("a coordinator restart is already running (%s)", e.coordRestart)
	}
	if e.draining {
		return "", fmt.Errorf("the daemon is restarting; try again in a moment")
	}
	rec := e.St.Coord
	if !rec.Launched || rec.Name == "" || rec.Name != e.Cfg.Coordinator || rec.Pane == "" || rec.Terminal == "" {
		return "", fmt.Errorf("coordinator %q was not started by `sup start` (or its pane is unknown), so sup cannot start it again. "+
			"Quit it, upgrade, and start it again in the same pane: the supervisor re-attaches it", e.Cfg.Coordinator)
	}
	kc := e.Cfg.Agents[rec.Kind]
	if kc.ExitCommand == "" {
		return "", fmt.Errorf("no exit_command for %s ([agents.%s] exit_command); restart it by hand", rec.Kind, rec.Kind)
	}
	cmd := ""
	if upgrade {
		if kc.UpgradeCmd == "" {
			return "", fmt.Errorf("no upgrade_cmd for %s ([agents.%s] upgrade_cmd)", rec.Kind, rec.Kind)
		}
		cmd = kc.UpgradeCmd
	}
	e.coordRestart = "waiting for the coordinator to be idle"
	e.wg.Add(1)
	go e.runCoordRestart(rec, kc, cmd)
	what := "restart"
	if cmd != "" {
		what = "restart with `" + cmd + "`"
	}
	return fmt.Sprintf("coordinator %s: %s scheduled. It waits until %s is idle; messages are held meanwhile (`sup status` shows the step).",
		rec.Name, what, rec.Name), nil
}

func (e *Engine) setRestartStep(s string) {
	e.mu.Lock()
	e.coordRestart = s
	e.mu.Unlock()
	e.logf("coordinator restart: %s", s)
}

func (e *Engine) runCoordRestart(rec state.CoordRecord, kc config.AgentKind, cmd string) {
	defer e.wg.Done()
	ctx, cancel := context.WithTimeout(context.Background(), restartIdleWait+restartExitWait+upgradeWait+10*time.Minute)
	defer cancel()
	stop := func(step string, err error, running bool) {
		text := fmt.Sprintf("Coordinator restart stopped while %s: %v.", step, err)
		if running {
			text += " The coordinator keeps running as it was."
		} else {
			text += " The coordinator is NOT running: start it with `sup start` (it resumes in the same pane)."
		}
		e.mu.Lock()
		e.coordRestart = ""
		e.logf("%s", text)
		e.msg(state.MsgFailed, "supervisor", "", text, false)
		e.save()
		e.mu.Unlock()
		_ = e.notify(ctx, "["+e.Cfg.Team+"] coordinator restart failed", text)
		e.Kick()
	}

	// 1. idle, and nobody typing to it. It must be the recorded terminal:
	// nothing, not even /exit, goes to an agent that merely has the name.
	var moved error
	if !waitUntil(ctx, restartIdleWait, func() bool {
		ag, err := e.Herdr.AgentGet(ctx, rec.Name)
		if err != nil {
			return false
		}
		// the terminal must be confirmed, not merely not contradicted: an
		// answer without a terminal id is checked against the pane
		tid := ag.TerminalID
		if tid == "" && ag.PaneID == rec.Pane {
			p, perr := e.Herdr.PaneGet(ctx, rec.Pane)
			if perr != nil {
				return false // cannot tell now
			}
			tid = p.TerminalID
		}
		if ag.PaneID != rec.Pane || tid != rec.Terminal {
			shown := tid
			if shown == "" {
				shown = "unknown"
			}
			moved = fmt.Errorf("%s now runs in pane %s, terminal %s (recorded: pane %s, terminal %s)", rec.Name, ag.PaneID, shown, rec.Pane, rec.Terminal)
			return true
		}
		if ag.Status != "idle" && ag.Status != "done" {
			return false
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		e.coordPane = ag.PaneID
		return e.coordQuiet(ctx, e.Now()) == ""
	}) {
		stop("waiting for the coordinator to be idle", fmt.Errorf("it stayed busy (or someone was typing to it) for %s", restartIdleWait), true)
		return
	}

	if moved != nil {
		stop("checking the coordinator's terminal", moved, true)
		return
	}

	// 2. quit
	e.setRestartStep("quitting the coordinator")
	if err := e.Herdr.AgentPrompt(ctx, rec.Name, kc.ExitCommand); err != nil {
		stop("asking the coordinator to quit", err, true)
		return
	}
	if !waitUntil(ctx, restartExitWait, func() bool {
		_, err1 := e.Herdr.AgentGet(ctx, rec.Name)
		_, err2 := e.Herdr.AgentGet(ctx, rec.Pane)
		return herdr.IsCode(err1, "agent_not_found") && herdr.IsCode(err2, "agent_not_found")
	}) {
		stop("waiting for the coordinator to quit", fmt.Errorf("it still runs %s after `%s`", restartExitWait, kc.ExitCommand), true)
		return
	}

	// the pane must still be the coordinator's terminal before anything is
	// typed into it (pane ids are handed out again)
	samePane := func() error {
		p, err := e.Herdr.PaneGet(ctx, rec.Pane)
		if err != nil {
			return fmt.Errorf("pane %s: %v", rec.Pane, err)
		}
		if p.TerminalID != rec.Terminal {
			return fmt.Errorf("pane %s now holds another terminal (%s, recorded %s)", rec.Pane, p.TerminalID, rec.Terminal)
		}
		return nil
	}

	// 3. upgrade, in its pane (the human's shell setup applies; the output stays visible)
	upgraded, upgradeFailed := "", false
	if cmd != "" {
		if err := samePane(); err != nil {
			stop("checking the coordinator's pane", err, false)
			return
		}
		e.setRestartStep("running `" + cmd + "`")
		nonce := state.NewID()[:8]
		done := regexp.MustCompile(`SUP-UPGRADE-` + nonce + `-(\d+)-DONE`) // the echoed command line shows $?, not digits
		line := fmt.Sprintf("cd %s && %s; echo SUP-UPGRADE-%s-$?-DONE", shellQuote(e.Cfg.Root), cmd, nonce)
		if err := e.Herdr.PaneRun(ctx, rec.Pane, line); err != nil {
			stop("starting the upgrade", err, false)
			return
		}
		code := -1
		if !waitUntil(ctx, upgradeWait, func() bool {
			out, _ := e.Herdr.PaneRead(ctx, rec.Pane, 400)
			if m := done.FindStringSubmatch(out); m != nil {
				code, _ = strconv.Atoi(m[1])
				return true
			}
			return false
		}) {
			stop("running `"+cmd+"`", fmt.Errorf("it did not finish within %s; it may still run in pane %s", upgradeWait, rec.Pane), false)
			return
		}
		upgraded = fmt.Sprintf(" after `%s` (exit %d)", cmd, code)
		if code != 0 {
			upgraded += ": the upgrade FAILED, the old version runs"
			upgradeFailed = true
		}
	}

	// 4. start again in the same pane, resuming its conversation
	e.setRestartStep("starting the coordinator")
	if err := samePane(); err != nil {
		stop("checking the coordinator's pane", err, false)
		return
	}
	plan, err := e.coordPlan(rec)
	if err != nil {
		stop("preparing the coordinator", err, false)
		return
	}
	res, err := coord.Launch(ctx, e.Herdr, plan)
	if err != nil {
		stop("starting the coordinator", err, false)
		return
	}
	text := "You were restarted by `sup coordinator restart`" + upgraded + "."
	if res.Warn != "" {
		e.logf("coordinator restart: %s", res.Warn)
	}
	if res.Resumed {
		text += " Your conversation was resumed; carry on."
	} else {
		text += " This is a NEW session: the previous conversation could not be resumed (" + res.Note + "). Run `sup status` and `sup inbox` to catch up."
	}
	e.mu.Lock()
	e.St.Coord = res.Rec
	e.coordRestart = ""
	e.coordStatus, e.coordSeen = "", false
	e.logf("coordinator restarted%s (resumed %v %s)", upgraded, res.Resumed, res.Note)
	e.msgNow("supervisor", "", text)
	e.save()
	e.mu.Unlock()
	if !res.Resumed || upgradeFailed {
		_ = e.notify(ctx, "["+e.Cfg.Team+"] coordinator restarted", text)
	}
	e.Kick()
}

// coordPlan is how the daemon starts the recorded coordinator again.
func (e *Engine) coordPlan(rec state.CoordRecord) (coord.Plan, error) {
	guide, err := coord.Guide(e.Cfg.Root, e.SupBin)
	if err != nil {
		return coord.Plan{}, err
	}
	roleKind := ""
	if r := e.Roles["coordinator"]; r != nil {
		roleKind = r.Kind
	}
	pk := e.Cfg.Resolve("coordinator", roleKind)
	model, effort := "", ""
	if pk.Agent == rec.Kind {
		model, effort = pk.Model, pk.Effort
	}
	return coord.Plan{Root: e.Cfg.Root, Workspace: e.Cfg.Workspace, Name: rec.Name, Kind: rec.Kind, Model: model, Effort: effort,
		Cfg: e.Cfg, Guide: guide, Allow: coord.Allowed(rec.Kind, filepath.Base(e.SupBin), e.Tracker.IssueCmd(), e.Tracker.PRCmd()),
		Pane: rec.Pane, Terminal: rec.Terminal, Resume: rec.Session, Log: e.logf}, nil
}

// waitUntil polls cond until it holds or d passes.
func waitUntil(ctx context.Context, d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(restartPoll):
		}
	}
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
