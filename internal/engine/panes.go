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

var (
	errPaneUnsure = errors.New("whose pane it is cannot be told")
	errNotReached = errors.New("not proven to be the agent sup started")
)

func (e *Engine) paneOf(a *state.Agent) state.Leftover {
	return state.Leftover{Agent: a.Name, Pane: a.PaneID, Terminal: a.Terminal, Shell: a.Shell, Session: lastSession(a),
		Holds: e.ownCheckouts(a.Worktree), Since: e.Now()}
}

func (e *Engine) ownCheckouts(paths ...string) []string {
	var own []string
	for _, p := range paths {
		if p != "" && p != e.Cfg.Root && !slices.Contains(own, p) {
			own = append(own, p)
		}
	}
	return own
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
	paneSame                       // the agent we started still runs in it
	paneExited                     // its shell is the one we started, with no agent in it
	paneRestarted                  // ours, but herdr started it again
	paneEither                     // ours; an older record cannot tell whether it was restarted
	paneUnsure
)

// identify is the only judge of whose pane it is, and of who is in it: a human
// may have started an agent of their own in ours. Its terminal proves it, but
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
		return e.occupant(ctx, l)
	}
	restarted := paneEither
	if l.Shell != "" {
		shell, err := e.shellIn(ctx, l.Pane)
		if err != nil {
			return paneUnsure, err
		}
		if shell == l.Shell {
			return e.occupant(ctx, l)
		}
		restarted = paneRestarted
	}
	labelled := p.Label != "" && p.Label == l.Agent && !l.NoLabel
	inside := slices.ContainsFunc(append([]string{l.Worktree}, l.Holds...), func(dir string) bool { return within(dir, p.Cwd) || within(dir, p.ForegroundCwd) })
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
	case named && resumed:
		return restarted, nil
	case named || labelled || inside || !comparable || resumed: // without the name, a human may have resumed the session
		return paneUnsure, nil
	}
	return paneGone, nil
}

func (e *Engine) occupant(ctx context.Context, l state.Leftover) (paneOwner, error) {
	ag, err := e.Herdr.AgentGet(ctx, l.Pane)
	switch {
	case herdr.IsCode(err, "agent_not_found"):
		return paneExited, nil
	case err != nil:
		return paneUnsure, err
	case ag.Name != l.Agent:
		return paneUnsure, nil
	}
	return paneSame, nil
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

// confirmPane returns the shell of a pane that still has its recorded terminal.
// The terminal is looked at last: terminals are never reused, so the shell, and
// a label set before, are that terminal's too, and not of a pane that got its ID.
func (e *Engine) confirmPane(ctx context.Context, l state.Leftover) (string, error) {
	shell, shellErr := e.shellIn(ctx, l.Pane)
	p, err := e.Herdr.PaneGet(ctx, l.Pane)
	switch {
	case herdr.IsCode(err, "pane_not_found"):
		return "", errPaneUnsure
	case err != nil:
		return "", err
	case l.Terminal == "" || p.TerminalID == "":
		return "", fmt.Errorf("herdr does not say which terminal pane %s holds", l.Pane)
	case p.TerminalID != l.Terminal:
		return "", errPaneUnsure
	case shellErr != nil: // the pane is confirmed all the same
		return "", nil
	}
	return shell, nil
}

// sameTerminal: a terminal missing on either side proves nothing.
func sameTerminal(recorded string, ha herdr.Agent) bool {
	return recorded != "" && recorded == ha.TerminalID
}

// stillOurAgent tells whether the agent found under a's name is the one we
// started, so that it can be prompted and watched. Until that is proven nothing
// of what we know about a changes: it is the evidence.
func (e *Engine) stillOurAgent(ctx context.Context, a *state.Agent, ha herdr.Agent) bool {
	l := e.paneOf(a)
	l.Pane = ha.PaneID
	if !sameTerminal(a.Terminal, ha) {
		owner, err := e.identify(ctx, l)
		switch {
		case err == nil && (owner == paneGone || owner == paneExited):
			e.doubtAgent(a, l.Pane, errors.New("herdr lists it, but does not find it in its pane"))
			return false
		case err != nil || owner == paneUnsure:
			e.doubtAgent(a, l.Pane, err)
			return false
		case owner == paneRestarted:
			e.replaceRestarted(ctx, a, l)
			return false
		}
		if a.Terminal != "" && ha.TerminalID != "" {
			e.logf("%s runs in terminal %s now (was %s)", a.Name, ha.TerminalID, a.Terminal)
			if owner == paneEither {
				e.askAbout(a, l.Pane, "its terminal is a new one. If the computer or herdr restarted, it cannot report any more")
			}
		}
	}
	if a.Shell == "" {
		now := l
		now.Terminal = cmp.Or(ha.TerminalID, a.Terminal)
		shell, err := e.confirmPane(ctx, now)
		if err != nil { // it may have changed since it was listed
			e.doubtAgent(a, l.Pane, err)
			return false
		}
		a.Shell = shell // unread: the next poll tries again
	}
	a.PaneID, a.Terminal = ha.PaneID, cmp.Or(ha.TerminalID, a.Terminal)
	delete(e.agentDoubt, a.Name)
	delete(e.St.Notices, doubtNotice(a.Name)) // a later doubt is told again
	return true
}

// agentMissing: no agent has a's name any more.
func (e *Engine) agentMissing(ctx context.Context, a *state.Agent) {
	l := e.paneOf(a)
	switch owner, err := e.identify(ctx, l); {
	case err != nil || owner == paneUnsure:
		e.doubtAgent(a, l.Pane, err)
	case owner == paneRestarted:
		e.replaceRestarted(ctx, a, l)
	case owner == paneEither, owner == paneSame: // it is back
	default:
		e.agentDied(ctx, a, owner == paneExited)
	}
}

// reach finds a's agent, and refuses one that is not proven to be what we
// started: nothing is typed into it or learnt from it. Poll finds out which it is.
func (e *Engine) reach(ctx context.Context, a *state.Agent) (herdr.Agent, error) {
	return e.reachIn(ctx, e.paneOf(a))
}

func (e *Engine) reachIn(ctx context.Context, l state.Leftover) (herdr.Agent, error) {
	ha, err := e.Herdr.AgentGet(ctx, l.Agent)
	if err == nil && sameTerminal(l.Terminal, ha) {
		return ha, nil
	}
	if err == nil {
		var owner paneOwner
		l.Pane = ha.PaneID
		if owner, err = e.identify(ctx, l); err == nil && owner != paneSame {
			err = errPaneUnsure
		}
	}
	if err != nil {
		return herdr.Agent{}, fmt.Errorf("%s (pane %s): %w: %w", l.Agent, l.Pane, errNotReached, err)
	}
	return ha, nil
}

// startingPane: the pane made for an agent may be closed, and its ID used again,
// while the agent is being started.
func (e *Engine) startingPane(ctx context.Context, l state.Leftover) error {
	owner, err := e.identify(ctx, l)
	if err == nil && owner != paneSame && owner != paneExited {
		err = errPaneUnsure
	}
	if err != nil {
		return fmt.Errorf("pane %s made for %s: %w", l.Pane, l.Agent, err)
	}
	return nil
}

// readPane shows a pane's screen only while it is the agent's: in an unsure one
// a human may be working.
func (e *Engine) readPane(ctx context.Context, l state.Leftover, lines int) (string, error) {
	owner, err := e.identify(ctx, l)
	if err != nil {
		return "", err
	}
	if owner != paneSame && owner != paneEither {
		return "", fmt.Errorf("pane %s is not shown: whether %s still runs in it is not clear", l.Pane, l.Agent)
	}
	return e.Herdr.PaneRead(ctx, l.Pane, lines)
}

// holding is the pane left open whose agent may still work in the checkout.
func (e *Engine) holding(path string) (state.Leftover, bool) {
	i := slices.IndexFunc(e.St.Leftovers, func(l state.Leftover) bool {
		return l.Pane != "" && (l.HoldsFrom == state.HoldsUnread && !e.newCheckouts[path] || l.Worktree == path || slices.Contains(l.Holds, path))
	})
	if path == "" || i < 0 {
		return state.Leftover{}, false
	}
	return e.St.Leftovers[i], true
}

// holdOlder: a record from before Holds does not say which checkout the agent
// in the pane works in. No single clue settles it (a shell changes directory,
// agents take over each other's checkouts), so all of them are held, and it is
// asked again as long as the pane is open.
func (e *Engine) holdOlder(ctx context.Context, l state.Leftover) state.Leftover {
	older := l.Worktree == "" && len(l.Holds) == 0 && l.Session == "" && l.Shell == ""
	if l.Pane == "" || l.HoldsFrom == "" && !older {
		return l
	}
	found := append(slices.Clone(l.Holds), e.WT.Path(l.Agent))
	for _, it := range e.St.Items {
		if slices.Contains(it.WorkerNames, l.Agent) {
			found = append(found, it.KeptWorktree)
			if a := e.St.Agents[it.Worker]; a != nil {
				found = append(found, a.Worktree)
			}
		}
	}
	p, err := e.Herdr.PaneGet(ctx, l.Pane)
	switch {
	case err == nil || herdr.IsCode(err, "pane_not_found"):
		found = append(found, e.checkoutAt(p.Cwd), e.checkoutAt(p.ForegroundCwd))
		l.HoldsFrom = state.HoldsGuessed
	case l.HoldsFrom == "":
		l.HoldsFrom = state.HoldsUnread
	}
	l.Holds = e.ownCheckouts(found...)
	return l
}

func (e *Engine) checkoutAt(cwd string) string {
	dir := e.Cfg.WorktreeDir()
	if !within(dir, cwd) {
		return ""
	}
	rel, _ := filepath.Rel(realPath(dir), realPath(cwd))
	name, _, _ := strings.Cut(rel, string(filepath.Separator))
	if name == "." {
		return ""
	}
	return filepath.Join(dir, name)
}

// replaceRestarted takes an agent that herdr restarted off its work, which then
// gets a new one in the same worktree. Its pane goes first: two agents must
// never work in one worktree.
func (e *Engine) replaceRestarted(ctx context.Context, a *state.Agent, l state.Leftover) {
	if err := e.closeIfOurs(ctx, l); err != nil {
		e.doubtAgent(a, l.Pane, fmt.Errorf("herdr restarted it, and its pane cannot be closed: %w", err))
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
func (e *Engine) doubtAgent(a *state.Agent, pane string, err error) {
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
		e.askAbout(a, pane, why)
	}
}

func doubtNotice(agent string) string { return "doubt-" + agent }

func (e *Engine) askAbout(a *state.Agent, pane, why string) {
	e.notice(doubtNotice(a.Name), 0, state.MsgFYI, a.ItemID, fmt.Sprintf(
		"%s (pane %s) needs a look: %s. The human (not an agent) closes that pane to have it replaced; its worktree is kept.", a.Name, pane, why), false)
}
