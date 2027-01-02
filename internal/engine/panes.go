package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/state"
)

const restartDoubtFor = time.Minute

var errPaneUnsure = errors.New("whose pane it is cannot be told")

func (e *Engine) paneOf(a *state.Agent) state.Leftover {
	return state.Leftover{Agent: a.Name, Pane: a.PaneID, Terminal: a.Terminal, ShellPID: a.ShellPID, Session: lastSession(a),
		Hold: e.ownCheckout(a.Worktree), Since: e.Now()}
}

func (e *Engine) ownCheckout(path string) string {
	if path == e.Cfg.Root {
		return ""
	}
	return path
}

func lastSession(a *state.Agent) string {
	if a.SeenSession == sessionUnknown {
		return a.Session
	}
	return cmp.Or(a.SeenSession, a.Session)
}

// sameSession: herdr reports some sessions, pi's, as the path of their file,
// which has the ID in its name.
func sameSession(recorded string, ag herdr.Agent) bool {
	return recorded != "" && ag.AgentSession != nil && strings.Contains(ag.AgentSession.Value, recorded)
}

// closePane closes an agent's pane. One that cannot be closed, or whose owner
// cannot be told, goes to retryLeftovers, which holds its worktree meanwhile.
func (e *Engine) closePane(ctx context.Context, l state.Leftover) {
	if l.Pane == "" {
		return
	}
	switch err := e.closeIfOurs(ctx, l); {
	case err == nil:
	case errors.Is(err, errPaneUnsure):
		e.logf("pane %s of %s: %v; not closing it", l.Pane, l.Agent, err)
		e.St.Leftovers = append(e.St.Leftovers, l)
	default:
		e.logf("close pane %s: %v (will retry)", l.Pane, err)
		e.recordLeftover(l, err)
	}
}

// closeIfOurs returns nil once the pane is not the agent's any more: closed
// now, gone before, or somebody else's.
func (e *Engine) closeIfOurs(ctx context.Context, l state.Leftover) error {
	ours, err := e.paneStillOurs(ctx, l)
	if err != nil {
		return err
	}
	if !ours {
		e.logf("pane %s of %s is gone or somebody else's now: not closing it", l.Pane, l.Agent)
		return nil
	}
	if err := e.Herdr.PaneClose(ctx, l.Pane); err != nil && !herdr.IsCode(err, "pane_not_found") {
		return err
	}
	return nil
}

// paneStillOurs tells whether the pane is still the one the agent was started
// in. Its terminal proves it, but herdr gives every pane a new terminal when it
// restarts (and resumes the agent in it) or hands over to a new server (and
// keeps the process). Then the shell's PID proves it, or the agent's session,
// or, when only a shell came back, the label: agent names are never reused.
func (e *Engine) paneStillOurs(ctx context.Context, l state.Leftover) (bool, error) {
	p, err := e.Herdr.PaneGet(ctx, l.Pane)
	if herdr.IsCode(err, "pane_not_found") {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	comparable := l.Terminal != "" && p.TerminalID != ""
	if comparable && p.TerminalID == l.Terminal {
		return true, nil
	}
	if l.ShellPID != 0 {
		if pid, err := e.Herdr.PaneShellPID(ctx, l.Pane); err == nil && pid == l.ShellPID {
			return true, nil
		}
	}
	labelled := p.Label != "" && p.Label == l.Agent
	ag, err := e.Herdr.AgentGet(ctx, l.Pane)
	if herdr.IsCode(err, "agent_not_found") {
		if !labelled && !comparable {
			return false, errPaneUnsure
		}
		return labelled, nil
	}
	if err != nil {
		return false, err
	}
	named, resumed := ag.Name != "" && ag.Name == l.Agent, sameSession(l.Session, ag)
	switch {
	case named && (!comparable || resumed):
		return true, nil
	case named || labelled || !comparable || resumed: // without the name, a human may have resumed the session
		return false, errPaneUnsure
	}
	return false, nil
}

// knownTerminal tells whether the agent found under a's name is still the one
// we started, so that it can be prompted and watched. herdr resumes the agents
// it restarts without our environment, role, model and permissions: such an
// agent can neither report nor work as it should, and is replaced.
func (e *Engine) knownTerminal(ctx context.Context, a *state.Agent, ha herdr.Agent) bool {
	if ha.TerminalID == "" || ha.Name != a.Name {
		return true
	}
	if a.Terminal == "" {
		a.Terminal = ha.TerminalID
	}
	if a.Terminal == ha.TerminalID {
		delete(e.terminalDoubt, a.Name)
		if a.ShellPID == 0 {
			if pid, err := e.Herdr.PaneShellPID(ctx, a.PaneID); err == nil {
				a.ShellPID = pid
			}
		}
		return true
	}
	pid, err := e.Herdr.PaneShellPID(ctx, a.PaneID)
	// herdr lists an agent it has yet to resume, before its pane has a process.
	unstarted := herdr.IsCode(err, "pane_not_found")
	switch {
	case !unstarted && (err != nil || pid <= 0):
		return false
	case !unstarted && a.ShellPID == 0:
		e.askRestarted(a, "whether it was restarted cannot be told. If it was (the computer or herdr restarted), it cannot report any more")
		return true
	case !unstarted && pid == a.ShellPID:
		e.logf("%s: its terminal is %s now (was %s), its process is the same", a.Name, ha.TerminalID, a.Terminal)
		a.Terminal = ha.TerminalID
		delete(e.terminalDoubt, a.Name)
		return true
	case !sameSession(lastSession(a), ha):
		e.doubtTerminal(a, "it runs in a new terminal, and not in the session it had. It gets no prompts meanwhile")
		return false
	}
	e.replaceRestarted(ctx, a)
	return false
}

// shellCameBack: herdr restarted, and could not resume the agent in its pane.
func (e *Engine) shellCameBack(ctx context.Context, a *state.Agent) (bool, error) {
	p, err := e.Herdr.PaneGet(ctx, a.PaneID)
	if herdr.IsCode(err, "pane_not_found") {
		return false, nil
	}
	if err != nil || p.Label != a.Name || a.Terminal == "" || p.TerminalID == "" || p.TerminalID == a.Terminal {
		return false, err
	}
	pid, err := e.Herdr.PaneShellPID(ctx, a.PaneID)
	if herdr.IsCode(err, "pane_not_found") {
		return true, nil
	}
	if err == nil && pid <= 0 {
		err = errors.New("herdr reports no shell PID")
	}
	return err == nil && pid != a.ShellPID, err
}

// replaceRestarted takes an agent that herdr restarted off its work, which then
// gets a new one in the same worktree. Its pane goes first: two agents must
// never work in one worktree.
func (e *Engine) replaceRestarted(ctx context.Context, a *state.Agent) {
	if err := e.closeIfOurs(ctx, e.paneOf(a)); err != nil {
		e.logf("%s was restarted by herdr; its pane %s is not closed: %v (will retry)", a.Name, a.PaneID, err)
		e.doubtTerminal(a, fmt.Sprintf("herdr restarted it, and its pane cannot be closed (%v), so it is not replaced yet", err))
		return
	}
	it := e.itemOf(a)
	next := "Nothing was waiting for it."
	if it != nil && it.Active() {
		next = "A new one takes over in the same worktree when the work needs one."
		if it.Held {
			next = "Its work is on hold: a new one starts after `sup unhold " + it.ID + "`."
		}
	}
	e.logf("%s was restarted by herdr: pane %s closed, to be replaced", a.Name, a.PaneID)
	e.msg(state.MsgFYI, "supervisor", a.ItemID, fmt.Sprintf("herdr restarted %s (%s, %s). It came back without its identity, role and permissions and could not have reported, so it was closed. %s",
		a.Name, a.Role, e.itemLabel(it), next), false)
	if it != nil {
		if it.Worker == a.Name {
			workerLeft(it)
		}
		if it.Reviewer == a.Name {
			it.Reviewer = ""
		}
	}
	e.forgetAgent(a, a.Branch == "")
	e.Kick()
}

// doubtTerminal asks only once the doubt has lasted: herdr may report a resumed
// agent's session a little later than the agent.
func (e *Engine) doubtTerminal(a *state.Agent, what string) {
	since, ok := e.terminalDoubt[a.Name]
	if !ok {
		if e.terminalDoubt == nil {
			e.terminalDoubt = map[string]time.Time{}
		}
		e.terminalDoubt[a.Name] = e.Now()
		e.logf("%s: %s", a.Name, what)
		return
	}
	if e.Now().Sub(since) >= restartDoubtFor {
		e.askRestarted(a, what)
	}
}

// doubted: what runs under a's name may not be the agent we started, and must
// not be given work.
func (e *Engine) doubted(a *state.Agent) string {
	if _, ok := e.terminalDoubt[a.Name]; !ok {
		return ""
	}
	return "whether " + a.Name + " is still the agent sup started is not clear (look at its pane " + a.PaneID + ")"
}

func restartNotice(agent string) string { return "restarted-" + agent }

func (e *Engine) askRestarted(a *state.Agent, what string) {
	e.notice(restartNotice(a.Name), 0, state.MsgFYI, a.ItemID, fmt.Sprintf(
		"%s (pane %s) needs a look: %s. The human (not an agent) closes that pane to have it replaced; its worktree is kept.", a.Name, a.PaneID, what), false)
}
