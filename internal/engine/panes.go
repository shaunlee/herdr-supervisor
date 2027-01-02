package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/state"
)

const doubtFor = time.Minute

var errPaneUnsure = errors.New("whose pane it is cannot be told")

func (e *Engine) paneOf(a *state.Agent) state.Leftover {
	return state.Leftover{Agent: a.Name, Pane: a.PaneID, Terminal: a.Terminal, Shell: a.Shell, Session: lastSession(a),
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
	owner, err := e.identify(ctx, l)
	switch {
	case err != nil:
		return err
	case owner == paneUnsure:
		return errPaneUnsure
	case owner == paneGone:
		e.logf("pane %s of %s is gone or somebody else's now: not closing it", l.Pane, l.Agent)
		return nil
	}
	if err := e.Herdr.PaneClose(ctx, l.Pane); err != nil && !herdr.IsCode(err, "pane_not_found") {
		return err
	}
	return nil
}

type paneOwner int

const (
	paneGone      paneOwner = iota // closed, or somebody else's
	paneSame                       // what we started still runs in it
	paneRestarted                  // ours, but herdr started it again
	paneEither                     // ours; an older record cannot tell whether it was restarted
	paneUnsure
)

// identify is the only judge of whose pane it is. Its terminal proves it, but
// herdr gives every pane a new terminal when it restarts (and resumes the agent
// in it) or hands over to a new server (and keeps the process). Then the shell
// process proves it, or the agent's name with its session, or, when only a
// shell came back, the label: agent names are never reused. Part of that, or
// somebody in the agent's worktree, leaves it unsure.
func (e *Engine) identify(ctx context.Context, l state.Leftover) (paneOwner, error) {
	p, err := e.Herdr.PaneGet(ctx, l.Pane)
	if herdr.IsCode(err, "pane_not_found") {
		return paneGone, nil
	}
	if err != nil {
		return paneUnsure, err
	}
	comparable := l.Terminal != "" && p.TerminalID != ""
	if comparable && p.TerminalID == l.Terminal {
		return paneSame, nil
	}
	restarted := paneEither
	if l.Shell != "" {
		shell, err := e.shellIn(ctx, l.Pane)
		if err != nil {
			return paneUnsure, err
		}
		if shell == l.Shell {
			return paneSame, nil
		}
		restarted = paneRestarted
	}
	labelled := p.Label != "" && p.Label == l.Agent
	inside := within(l.Hold, p.Cwd) || within(l.Hold, p.ForegroundCwd)
	ag, err := e.Herdr.AgentGet(ctx, l.Pane)
	if herdr.IsCode(err, "agent_not_found") {
		switch {
		case labelled:
			return paneRestarted, nil
		case inside || !comparable:
			return paneUnsure, nil
		}
		return paneGone, nil
	}
	if err != nil {
		return paneUnsure, err
	}
	named, resumed := ag.Name != "" && ag.Name == l.Agent, sameSession(l.Session, ag)
	switch {
	case named && (!comparable || resumed):
		return restarted, nil
	case named || labelled || inside || !comparable || resumed: // without the name, a human may have resumed the session
		return paneUnsure, nil
	}
	return paneGone, nil
}

func within(dir, path string) bool {
	if dir == "" || path == "" {
		return false
	}
	rel, err := filepath.Rel(realPath(dir), realPath(path))
	return err == nil && filepath.IsLocal(rel)
}

func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// shellIn names the shell process of a pane; "" when none runs: herdr lists an
// agent it has yet to resume before its pane has a process.
func (e *Engine) shellIn(ctx context.Context, pane string) (string, error) {
	pid, err := e.Herdr.PaneShellPID(ctx, pane)
	if herdr.IsCode(err, "pane_not_found") {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if pid <= 0 {
		return "", errors.New("herdr reports no shell PID")
	}
	started, err := e.Started(pid)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d %s", pid, started), nil
}

func sameTerminal(a *state.Agent, ha herdr.Agent) bool {
	return a.Terminal == "" || ha.TerminalID == "" || a.Terminal == ha.TerminalID
}

// stillOurAgent tells whether the agent found under a's name is the one we
// started, so that it can be prompted and watched. Until that is proven nothing
// of what we know about a changes: it is the evidence.
func (e *Engine) stillOurAgent(ctx context.Context, a *state.Agent, ha herdr.Agent) bool {
	l := e.paneOf(a)
	l.Pane = ha.PaneID
	if !sameTerminal(a, ha) {
		owner, err := e.identify(ctx, l)
		switch {
		case err != nil || owner == paneUnsure:
			e.doubtAgent(a, err)
			return false
		case owner == paneGone: // since it was listed
			return false
		case owner == paneRestarted:
			e.replaceRestarted(ctx, a, l)
			return false
		case owner == paneEither:
			e.askAbout(a, "its terminal is a new one. If the computer or herdr restarted, it cannot report any more")
		}
		e.logf("%s runs in terminal %s now (was %s)", a.Name, ha.TerminalID, a.Terminal)
	}
	a.PaneID, a.Terminal = ha.PaneID, cmp.Or(ha.TerminalID, a.Terminal)
	delete(e.agentDoubt, a.Name)
	if a.Shell == "" {
		a.Shell, _ = e.shellIn(ctx, a.PaneID) // unread: the next poll tries again
	}
	return true
}

// agentMissing: no agent has a's name any more.
func (e *Engine) agentMissing(ctx context.Context, a *state.Agent, inPane herdr.Agent) {
	l := e.paneOf(a)
	switch owner, err := e.identify(ctx, l); {
	case err != nil || owner == paneUnsure:
		e.doubtAgent(a, err)
	case owner == paneRestarted:
		e.replaceRestarted(ctx, a, l)
	case owner == paneEither: // it is back
	default:
		e.agentDied(ctx, a, inPane, owner == paneSame)
	}
}

// mayReach refuses to type into an agent that is not proven to be ours. Poll
// finds out which it is.
func (e *Engine) mayReach(ctx context.Context, a *state.Agent) error {
	ha, err := e.Herdr.AgentGet(ctx, a.Name)
	if err != nil {
		return err
	}
	if !sameTerminal(a, ha) {
		return fmt.Errorf("%s runs in a new terminal (pane %s), and whether it is still the agent sup started is being checked", a.Name, ha.PaneID)
	}
	return nil
}

// holdOlderLeftovers: records from before Hold do not say which checkout the
// agent in the pane works in.
func (e *Engine) holdOlderLeftovers(ctx context.Context) {
	for i := range e.St.Leftovers {
		if l := &e.St.Leftovers[i]; l.Pane != "" && l.Hold == "" && l.Worktree == "" {
			l.Hold = e.checkoutOf(ctx, *l)
			e.logf("pane %s of %s was left open: its checkout %s waits for it", l.Pane, l.Agent, l.Hold)
		}
	}
}

func (e *Engine) checkoutOf(ctx context.Context, l state.Leftover) string {
	if p, err := e.Herdr.PaneGet(ctx, l.Pane); err == nil {
		for _, cwd := range []string{p.Cwd, p.ForegroundCwd} {
			if !within(e.Cfg.WorktreeDir(), cwd) {
				continue
			}
			rel, _ := filepath.Rel(realPath(e.Cfg.WorktreeDir()), realPath(cwd))
			if name, _, _ := strings.Cut(rel, string(filepath.Separator)); name != "." {
				return filepath.Join(e.Cfg.WorktreeDir(), name)
			}
		}
	}
	for _, it := range e.St.Items {
		if !slices.Contains(it.WorkerNames, l.Agent) {
			continue
		}
		if it.KeptWorktree != "" {
			return it.KeptWorktree
		}
		if a := e.St.Agents[it.Worker]; a != nil && a.Worktree != "" {
			return e.ownCheckout(a.Worktree)
		}
	}
	return e.WT.Path(l.Agent)
}

// replaceRestarted takes an agent that herdr restarted off its work, which then
// gets a new one in the same worktree. Its pane goes first: two agents must
// never work in one worktree.
func (e *Engine) replaceRestarted(ctx context.Context, a *state.Agent, l state.Leftover) {
	if err := e.closeIfOurs(ctx, l); err != nil {
		e.doubtAgent(a, fmt.Errorf("herdr restarted it, and its pane cannot be closed: %w", err))
		return
	}
	it := e.itemOf(a)
	next := "Nothing was waiting for it."
	if it != nil && it.Active() {
		next = "A new one takes over when the work needs one, in the same worktree if it was on a branch."
		if it.Held {
			next = "Its work is on hold: a new one starts after `sup unhold " + it.ID + "`."
		}
	}
	e.logf("%s was restarted by herdr: pane %s closed, to be replaced", a.Name, l.Pane)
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

// doubtAgent asks only once the doubt has lasted: herdr may report a resumed
// agent's session a little later than the agent.
func (e *Engine) doubtAgent(a *state.Agent, err error) {
	why := "whether it is still the agent sup started cannot be told. It gets no prompts, and nobody else gets its worktree"
	if err != nil {
		why += fmt.Sprintf(" (%v)", err)
	}
	since, ok := e.agentDoubt[a.Name]
	if !ok {
		if e.agentDoubt == nil {
			e.agentDoubt = map[string]time.Time{}
		}
		e.agentDoubt[a.Name] = e.Now()
		e.logf("%s: %s", a.Name, why)
		return
	}
	if e.Now().Sub(since) >= doubtFor {
		e.askAbout(a, why)
	}
}

func doubtNotice(agent string) string { return "doubt-" + agent }

func (e *Engine) askAbout(a *state.Agent, why string) {
	e.notice(doubtNotice(a.Name), 0, state.MsgFYI, a.ItemID, fmt.Sprintf(
		"%s (pane %s) needs a look: %s. The human (not an agent) closes that pane to have it replaced; its worktree is kept.", a.Name, a.PaneID, why), false)
}
