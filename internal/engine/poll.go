package engine

import (
	"cmp"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/state"
)

const (
	sessionUnknown = "?"
	maxAutoTries   = 2
)

type cachedRegexp struct {
	re  *regexp.Regexp
	err error
}

var (
	dimRe         = regexp.MustCompile(`\x1b\[2m[^\x1b]*`)
	ansiRe        = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]|\r`)
	volatileRe    = regexp.MustCompile(`\d+(\.\d+)?\s*(s|m|ms|tokens|t/s|%)|\d{1,2}:\d{2}(:\d{2})?|[◐◓◑◒✻✳✶✢·*⏺]`)
	holdLogAfter  = 2 * time.Minute
	coordStillFor = 4 * time.Second
	reCache       sync.Map
)

func compiledRe(pattern string) (*regexp.Regexp, error) {
	if v, ok := reCache.Load(pattern); ok {
		c := v.(cachedRegexp)
		return c.re, c.err
	}
	re, err := regexp.Compile(pattern)
	reCache.Store(pattern, cachedRegexp{re: re, err: err})
	return re, err
}

func stripVolatile(s string) string { return volatileRe.ReplaceAllString(s, "") }

func screenHash(s string) string {
	h := sha1.Sum([]byte(stripVolatile(s)))
	return hex.EncodeToString(h[:8])
}
func (e *Engine) Poll(ctx context.Context) {
	list, err := e.Herdr.AgentList(ctx)
	if err != nil {
		e.logf("agent.list: %v", err)
		return
	}
	byName, byPane := make(map[string]herdr.Agent, len(list)), make(map[string]herdr.Agent, len(list))
	for _, a := range list {
		if a.Name != "" {
			byName[a.Name] = a
		}
		byPane[a.PaneID] = a
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.Now()

	e.coordSeen = false
	if c := e.St.Coord.Name; c != "" {
		ha, ok := byName[c]
		if !ok && e.coordRestart == "" {
			ha, ok = e.reattachCoordinator(ctx, c, byPane)
		}
		if ok {
			e.noteCoordinator(ha)
			if ha.Status != e.coordStatus {
				e.coordSince = now
			}
			e.coordSeen, e.coordStatus, e.coordPane, e.coordKind = true, ha.Status, ha.PaneID, ha.Agent
		} else {
			e.coordStatus = "missing"
		}
	}

	for _, a := range e.St.SortedAgents() {
		if !a.Ready || a.Releasing {
			continue
		}
		ha, ok := byName[a.Name]
		if !ok {
			cur, err := e.Herdr.AgentGet(ctx, a.Name)
			switch {
			case err == nil:
				ha = cur
			case herdr.IsCode(err, "agent_not_found"):
				e.agentDied(ctx, a, byPane[a.PaneID])
				continue
			default:
				continue
			}
		}
		if ha.PaneID != a.PaneID {
			a.PaneID = ha.PaneID
		}
		if ha.TerminalID != "" && ha.Name == a.Name {
			if a.Terminal == "" {
				a.Terminal = ha.TerminalID
			} else if a.Terminal != ha.TerminalID && !e.termWarned[a.Name] {
				if e.termWarned == nil {
					e.termWarned = map[string]bool{}
				}
				e.termWarned[a.Name] = true
				e.logf("%s runs in terminal %s, not %s as recorded at spawn: keeping the record", a.Name, ha.TerminalID, a.Terminal)
			}
		}
		e.noteSession(a, ha)
		if ha.Status != a.Status || ha.StateChangeSeq != a.StatusSeq {
			if ha.Status != a.Status {
				a.StatusSince = now
			}
			a.Status, a.StatusSeq = ha.Status, ha.StateChangeSeq
		}
		if a.Status == "blocked" {
			e.handleBlocked(ctx, a)
			continue
		}
		if e.St.OwnerWait[a.ItemID] {
			if it := e.St.Items[a.ItemID]; it == nil || !it.Active() {
				delete(e.St.OwnerWait, a.ItemID)
			}
		}
		if e.holdPrompt(a) != "" {
			continue
		}
		if len(a.Outbox) > 0 {
			e.flushOutbox(ctx, a)
		}
		switch a.Status {
		case "idle", "done":
			e.answerTurnOver(a, now)
			e.handleIdle(ctx, a, now)
		case "working", "unknown":
			e.checkStall(ctx, a, now)
		}
	}
	if !e.offlineLocked() {
		e.deliver(ctx, now)
	}
	e.save()
}

func (e *Engine) agentDied(ctx context.Context, a *state.Agent, pane herdr.Agent) {
	it, screen := e.itemOf(a), ""
	if t, err := e.Herdr.PaneRead(ctx, a.PaneID, 40); err == nil {
		screen = herdr.ScreenTail(t, 15)
	}
	e.logf("agent %s gone (pane %s)", a.Name, a.PaneID)
	label := e.itemLabel(it)
	if it != nil && it.LeftoverSweep && it.Worker == a.Name {
		e.msg(state.MsgFYI, a.Name, a.ItemID, fmt.Sprintf("%s, removing what agents left on %s, exited unexpectedly; %s is done without it.\nLast screen:\n%s",
			a.Name, label, it.ID, screen), false)
		workerLeft(it)
		if pane.PaneID == "" {
			e.closePane(ctx, a.Name, a.PaneID, a.Terminal)
		}
		e.forgetAgent(a, true)
		e.finish(ctx, it)
		return
	}
	auto := it != nil && it.Active() && it.Respawns < 1 && !it.Held
	what := "Its pane was kept for inspection."
	if auto {
		what = "A replacement will be spawned automatically (it reuses the same worktree)."
	}
	e.msg(state.MsgDied, a.Name, a.ItemID, fmt.Sprintf("Worker %s (%s, %s) exited unexpectedly. %s\nLast screen:\n%s",
		a.Name, a.Role, label, what, screen), !auto)
	e.noteFact(it, a.Role, state.FactDied, "exited unexpectedly. Last screen:\n"+screen)
	if it != nil {
		if it.Worker == a.Name {
			workerLeft(it)
		}
		if it.Reviewer == a.Name {
			it.Reviewer = ""
		}
		if auto {
			it.Respawns++
		} else if it.Active() {
			it.Held, it.HeldWhy = true, "worker died; decide via sup unhold/spawn"
		}
	}
	if pane.PaneID == "" {
		e.closePane(ctx, a.Name, a.PaneID, a.Terminal)
	}
	e.forgetAgent(a, a.Branch == "")
	e.Kick()
}

func (e *Engine) noteSession(a *state.Agent, ha herdr.Agent) {
	if ha.AgentSession == nil || ha.AgentSession.Value == "" {
		if a.SeenSession != "" && a.SeenSession != sessionUnknown {
			a.Epoch++
			a.SeenSession = sessionUnknown
			e.logf("%s: herdr no longer reports its CLI session; its context counts as new", a.Name)
		}
		return
	}
	if was := cmp.Or(a.SeenSession, a.Session); was != "" && was != ha.AgentSession.Value {
		a.Epoch++
		e.logf("%s runs a new CLI session now (%s, was %s)", a.Name, ha.AgentSession.Value, was)
	}
	a.SeenSession = ha.AgentSession.Value
}

func (e *Engine) forgetAgent(a *state.Agent, removeWorktree bool) {
	delete(e.St.Agents, a.Name)
	delete(e.screenCheck, a.Name)
	if !e.paneLeft(a.Name) {
		e.dropScratch(a.Name)
	}
	it := e.St.Items[a.ItemID]
	if !removeWorktree && a.Worktree != "" && a.Branch != "" && it != nil && it.Active() {
		it.KeptWorktree, it.KeptBranch = a.Worktree, a.Branch
	}
	if removeWorktree && a.Worktree != "" {
		merged := ""
		if it != nil {
			merged = it.MergedSHA
		}
		del := a.Branch != "" && (it == nil || !it.Active() || it.Phase == state.PhaseCleanup)
		e.removeWorktree(a.Name, a.Worktree, a.Branch, del, merged)
	}
	e.closeMsgs("agent released", func(m *state.Message) bool {
		return m.From == a.Name && (m.Kind == state.MsgBlocked || m.Kind == state.MsgStalled || m.Kind == state.MsgFailed && !m.Delivered.IsZero())
	})
}

func (e *Engine) handleBlocked(ctx context.Context, a *state.Agent) {
	if a.BlockedSeq == a.StatusSeq && a.BlockedSeq != 0 {
		return
	}
	screen, err := e.Herdr.PaneVisible(ctx, a.PaneID)
	if err != nil {
		return
	}
	if a.AutoSeq != a.StatusSeq {
		a.AutoSeq, a.AutoTries = a.StatusSeq, 0
	}
	tried := ""
	if a.AutoTries < maxAutoTries {
		if e.autoKeys(ctx, a.Name, a.Kind, screen) {
			a.AutoTries++
			return
		}
	} else {
		tried = fmt.Sprintf("\n(The configured auto-answer was sent %d times and did not end it.)", a.AutoTries)
	}
	a.BlockedSeq = max(a.StatusSeq, 1)
	e.msg(state.MsgBlocked, a.Name, a.ItemID, fmt.Sprintf(
		"%s (%s, %s) is waiting on an interactive dialog:\n```\n%s\n```\nAnswer with `sup keys %s <keys>` (e.g. `enter`, `down enter`, `esc`) or `sup tell %s \"...\"`.%s",
		a.Name, a.Role, e.itemLabel(e.itemOf(a)), herdr.ScreenTail(screen, 25), a.Name, a.Name, tried), true)
}

func (e *Engine) autoKeys(ctx context.Context, target, kind, screen string) bool {
	for _, rule := range e.Cfg.Agents[kind].AutoKeys {
		if re, err := compiledRe(rule.Match); err == nil && re.MatchString(screen) {
			e.logf("auto-answer %s dialog /%s/ with %v", target, rule.Match, rule.Keys)
			if err := e.Herdr.AgentSendKeys(ctx, target, rule.Keys); err != nil {
				e.logf("send keys %s: %v", target, err)
				return false
			}
			return true
		}
	}
	return false
}

func (e *Engine) handleIdle(ctx context.Context, a *state.Agent, now time.Time) {
	grace := e.Cfg.Timing.IdleGrace.Duration
	if !a.Expecting || now.Sub(a.StatusSince) < grace || now.Sub(a.LastPrompt) < grace {
		return
	}
	it := e.itemOf(a)
	if a.Nudges < e.Cfg.Timing.MaxNudges {
		a.Nudges++
		e.logf("nudge %s (%d)", a.Name, a.Nudges)
		n := a.Nudges
		_ = e.prompt(ctx, a, "[supervisor] You stopped without reporting. If your current step is finished, run the matching "+
			"`sup report <event>` now. If you need a decision, or wait for someone to look at or confirm something, run `sup ask \"...\"`: "+
			"a progress report tells nobody. Otherwise, continue working on: "+e.itemLabel(it)+".")
		a.Nudges = n
		return
	}
	a.Expecting = false
	screen, _ := e.Herdr.PaneRead(ctx, a.PaneID, 60)
	e.msg(state.MsgStalled, a.Name, a.ItemID, fmt.Sprintf(
		"%s (%s, %s) is idle and has not reported after %d nudges. Last screen:\n```\n%s\n```\nDecide: `sup tell %s \"...\"`, `sup release %s` (then `sup unhold %s` for a fresh worker), or `sup escalate`.",
		a.Name, a.Role, e.itemLabel(it), a.Nudges, herdr.ScreenTail(screen, 25), a.Name, a.Name, a.ItemID), true)
}

func (e *Engine) checkStall(ctx context.Context, a *state.Agent, now time.Time) {
	stall := e.Cfg.Timing.Stall.Duration
	if stall <= 0 {
		return
	}
	if t, ok := e.screenCheck[a.Name]; ok && now.Sub(t) < time.Minute {
		return
	}
	e.screenCheck[a.Name] = now
	screen, err := e.Herdr.PaneVisible(ctx, a.PaneID)
	if err != nil {
		return
	}
	if hs := screenHash(screen); hs != a.ScreenHash {
		a.ScreenHash, a.ScreenAt, a.StallAlerted = hs, now, false
		e.treeBusy(ctx, a)
		return
	}
	if !a.StallAlerted && now.Sub(a.ScreenAt) >= stall {
		if busy, cpu := e.treeBusy(ctx, a); busy {
			e.logf("%s: screen unchanged for %s but its processes are busy (cpu %s); not stalled",
				a.Name, now.Sub(a.ScreenAt).Round(time.Minute), cpu.Round(time.Second))
			a.ScreenAt = now
			return
		}
		a.StallAlerted = true
		e.msg(state.MsgStalled, a.Name, a.ItemID, fmt.Sprintf(
			"%s (%s, %s) has shown status %q with an unchanged screen for %s. Possibly hung:\n```\n%s\n```\nInspect with `sup read %s`; then `sup keys %s esc`, `sup tell`, or `sup release`.",
			a.Name, a.Role, e.itemLabel(e.itemOf(a)), a.Status, now.Sub(a.ScreenAt).Round(time.Minute), herdr.ScreenTail(screen, 20), a.Name, a.Name), true)
	}
}

func (e *Engine) treeBusy(ctx context.Context, a *state.Agent) (bool, time.Duration) {
	if e.CPU == nil {
		return false, 0
	}
	pid, err := e.Herdr.PaneShellPID(ctx, a.PaneID)
	if err != nil || pid <= 0 {
		return false, 0
	}
	cpu, err := e.CPU(pid)
	if err != nil {
		return false, 0
	}
	prev := time.Duration(a.CPUTime)
	a.CPUTime = int64(cpu)
	return prev > 0 && cpu-prev >= 2*time.Second, cpu
}

func (e *Engine) deliver(ctx context.Context, now time.Time) {
	e.noteHold(e.deliverOnce(ctx, now), now)
}

func (e *Engine) noteHold(why string, now time.Time) {
	if why == "" {
		if e.holdLogged != "" {
			e.logf("coordinator delivery resumed after %s", now.Sub(e.holdSince).Round(time.Second))
		}
		e.holdWhy, e.holdLogged = "", ""
		return
	}
	if why != e.holdWhy {
		if e.holdWhy == "" {
			e.holdSince = now
		}
		e.holdWhy = why
	}
	if now.Sub(e.holdSince) >= holdLogAfter && e.holdLogged != why {
		e.holdLogged = why
		e.logf("coordinator delivery held for %s: %s (%d open message(s))", now.Sub(e.holdSince).Round(time.Second), why, len(e.St.OpenMessages()))
	}
}

func (e *Engine) deliverOnce(ctx context.Context, now time.Time) string {
	coordinator := e.St.Coord.Name
	if coordinator == "" {
		if len(e.St.OpenMessages()) > 0 {
			return "no coordinator configured (`sup start` or `sup up`)"
		}
		return ""
	}
	remind, wake := e.Cfg.Timing.Remind.Duration, false
	var fresh, due []*state.Message
	for _, m := range e.St.OpenMessages() {
		switch {
		case m.Delivered.IsZero():
			fresh = append(fresh, m)
			wake = wake || !e.batched(m, now)
		case m.NeedsReply && !m.Escalated && remind > 0 && now.Sub(m.Delivered) >= remind && now.Sub(m.Reminded) >= remind:
			due = append(due, m)
			wake = true
		}
	}
	if !wake {
		return ""
	}
	if e.coordRestart != "" {
		return "coordinator restart in progress (" + e.coordRestart + ")"
	}
	if !e.coordSeen {
		if now.Sub(e.St.Notices["coord-missing"]) > 30*time.Minute {
			e.St.Notices["coord-missing"] = now
			_ = e.notify(ctx, "["+e.Cfg.Team+"] coordinator not running",
				fmt.Sprintf("%d supervisor message(s) waiting. Start the coordinator (sup start) or run `sup inbox`.", len(fresh)+len(due)))
		}
		return fmt.Sprintf("coordinator %q not found in herdr", coordinator)
	}
	if e.coordStatus != "idle" && e.coordStatus != "done" {
		return fmt.Sprintf("coordinator status is %q, waiting for idle", e.coordStatus)
	}
	if now.Sub(e.coordSince) < 5*time.Second || now.Sub(e.St.LastDelivery) < 10*time.Second {
		return "settling"
	}
	if why := e.coordQuiet(ctx, now); why != "" {
		return why
	}
	text := e.composeDigest(fresh, due)
	err := e.Herdr.AgentPrompt(ctx, coordinator, text)
	if (herdr.IsCode(err, "agent_not_ready") || herdr.IsCode(err, "agent_not_found")) && e.rebindCoordinator(ctx, now) {
		err = e.Herdr.AgentPrompt(ctx, coordinator, text)
	}
	if err != nil {
		e.logf("deliver to coordinator: %v", err)
		return "prompting the coordinator failed: " + err.Error()
	}
	e.St.LastDelivery, e.coordStatus, e.coordSince = now, "working", now
	for _, m := range fresh {
		m.Delivered = now
		if !m.NeedsReply {
			m.Closed = now
		}
	}
	for _, m := range due {
		m.Reminded = now
	}
	return ""
}

func (e *Engine) rebindCoordinator(ctx context.Context, now time.Time) bool {
	name, pane, want := e.St.Coord.Name, cmp.Or(e.coordPane, e.St.Coord.Pane), e.St.Coord.Terminal
	if pane == "" || want == "" || now.Sub(e.St.Notices["coord-rebind"]) < time.Minute {
		return false
	}
	e.St.Notices["coord-rebind"] = now
	for _, a := range e.St.Agents {
		if a.PaneID == pane {
			return false
		}
	}
	if pn, err := e.Herdr.PaneGet(ctx, pane); err != nil || pn.TerminalID != want {
		e.logf("coordinator %s: herdr refuses prompts to it, and pane %s cannot be confirmed as its own (terminal %q, recorded %q, %v); not re-binding",
			name, pane, pn.TerminalID, want, err)
		return false
	}
	if err := e.Herdr.AgentRename(ctx, pane, name); err != nil {
		e.logf("coordinator %s: re-binding its name in pane %s: %v", name, pane, err)
		return false
	}
	e.logf("coordinator %s: herdr refused prompts to its name; re-bound it to the agent in pane %s", name, pane)
	return true
}

func (e *Engine) batched(m *state.Message, now time.Time) bool {
	batch := e.Cfg.Timing.FYIBatch.Duration
	return batch > 0 && m.Kind == state.MsgFYI && !m.NeedsReply && !m.Immediate && now.Sub(m.Created) < batch
}

func (e *Engine) coordQuiet(ctx context.Context, now time.Time) string {
	if e.coordPane == "" {
		return ""
	}
	screen, err := e.Herdr.PaneVisible(ctx, e.coordPane)
	if err != nil {
		return "cannot read the coordinator pane: " + err.Error()
	}
	if hs := screenHash(screen); hs != e.coordHash {
		e.coordHash, e.coordStable = hs, now
		return "coordinator screen still changing"
	}
	if now.Sub(e.coordStable) < coordStillFor {
		return "coordinator screen still changing"
	}
	kc := e.Cfg.Agents[e.coordKind]
	if kc.InputLine == "" {
		return ""
	}
	re, err := compiledRe(kc.InputLine)
	if err != nil || re.NumSubexp() < 1 {
		return ""
	}
	if raw, err := e.Herdr.PaneVisibleANSI(ctx, e.coordPane); err == nil && raw != "" {
		screen = ansiRe.ReplaceAllString(dimRe.ReplaceAllString(raw, ""), "")
	}
	ms := re.FindAllStringSubmatch(screen, -1)
	if len(ms) == 0 {
		return ""
	}
	typed := strings.TrimSpace(strings.ReplaceAll(ms[len(ms)-1][1], "\u00a0", " "))
	if typed == "" {
		return ""
	}
	if kc.InputPlaceholder != "" {
		if pre, err := compiledRe(kc.InputPlaceholder); err == nil && pre.MatchString(typed) {
			return ""
		}
	}
	if now.Sub(e.St.Notices["coord-typing"]) > 10*time.Minute && len(e.St.OpenMessages()) > 0 {
		e.logf("holding delivery: coordinator input box has unsent text")
		e.St.Notices["coord-typing"] = now
	}
	return "coordinator input box has unsent text"
}

func (e *Engine) composeDigest(fresh, due []*state.Message) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[supervisor] team %s: %d new message(s)", e.Cfg.Team, len(fresh))
	if len(due) > 0 {
		fmt.Fprintf(&b, ", %d still unanswered", len(due))
	}
	b.WriteByte('\n')
	needs, act := 0, false
	for _, m := range fresh {
		b.WriteString(e.formatMsg(m))
		if m.NeedsReply {
			needs++
		}
		act = act || m.Immediate
	}
	if len(due) > 0 {
		b.WriteString("\nReminder, still waiting for your decision:\n")
		for _, m := range due {
			fmt.Fprintf(&b, "• #%d %s from %s: %s\n", m.ID, m.Kind, m.From, oneLine(m.Text, 160))
		}
	}
	running, open := 0, 0
	for _, a := range e.St.Agents {
		if a.Ready {
			running++
		}
	}
	for _, it := range e.St.Items {
		if it.Active() {
			open++
		}
	}
	if needs+len(due) > 0 || act {
		fmt.Fprintf(&b, "\n(team: %d agents running, %d open items. Details: `sup status`, `sup inbox`.)", running, open)
		if needs+len(due) > 0 {
			b.WriteString("\nDecide every item marked ⚠ with sup commands: answer/tell/keys/release/spawn/ack. Use escalate only if a human is truly required.")
		}
	} else {
		fmt.Fprintf(&b, "\n(team: %d agents running, %d open items.) All of these are FYI and already closed: no reply, `sup ack` or status check needed. Act only if one shows a problem the team missed.", running, open)
	}
	return b.String()
}

func (e *Engine) formatMsg(m *state.Message) string {
	mark := "•"
	if m.NeedsReply {
		mark = "⚠"
	}
	head := fmt.Sprintf("%s #%d %s", mark, m.ID, m.Kind)
	if m.From != "" && m.From != "supervisor" {
		head += " from " + m.From
	}
	if it := e.St.Items[m.ItemID]; it != nil {
		head += " [" + e.itemLabel(it) + "]"
	}
	if humansOnly(m) != nil {
		return head + ":\n" + indent(clip(m.Text, 9000)) + "\n"
	}
	s := head + ":\n" + indent(clip(m.Text, 1800)) + "\n"
	if m.Kind == state.MsgQuestion {
		s += fmt.Sprintf("  → reply: sup answer %d \"<decision>\"\n", m.ID)
	}
	return s
}

func indent(s string) string {
	return "  " + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n  ")
}
