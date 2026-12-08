package engine

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/shaun/supervisor/internal/herdr"
	"github.com/shaun/supervisor/internal/state"
)

type cachedRegexp struct {
	re  *regexp.Regexp
	err error
}

var reCache sync.Map // pattern string -> cachedRegexp

func compiledRe(pattern string) (*regexp.Regexp, error) {
	if v, ok := reCache.Load(pattern); ok {
		c := v.(cachedRegexp)
		return c.re, c.err
	}
	re, err := regexp.Compile(pattern)
	reCache.Store(pattern, cachedRegexp{re: re, err: err})
	return re, err
}

// Poll observes herdr agent states, handles blocked/idle/stalled/dead workers,
// and delivers queued messages to the coordinator.
func (e *Engine) Poll(ctx context.Context) {
	list, err := e.Herdr.AgentList(ctx)
	if err != nil {
		e.logf("agent.list: %v", err)
		return
	}
	byName := make(map[string]herdr.Agent, len(list))
	byPane := make(map[string]herdr.Agent, len(list))
	for _, a := range list {
		if a.Name != "" {
			byName[a.Name] = a
		}
		byPane[a.PaneID] = a
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.Now()
	dirty := false

	// coordinator
	e.coordSeen = false
	if c := e.St.Coord.Name; c != "" {
		prevCoord := e.St.Coord
		ha, ok := byName[c]
		if !ok && e.coordRestart == "" {
			ha, ok = e.reattachCoordinator(ctx, c, byPane)
		}
		if ok {
			e.noteCoordinator(ha)
			if ha.Status != e.coordStatus {
				e.coordSince = now
			}
			e.coordSeen = true
			e.coordStatus = ha.Status
			e.coordPane, e.coordKind = ha.PaneID, ha.Agent
		} else {
			e.coordStatus = "missing"
		}
		if e.St.Coord != prevCoord {
			dirty = true
		}
	}

	for _, a := range e.St.SortedAgents() {
		if !a.Ready || a.Releasing {
			continue
		}
		ha, ok := byName[a.Name]
		if !ok {
			// The list was sampled before the lock: an agent that became ready
			// in between is missing from it. Confirm before declaring a death.
			cur, err := e.Herdr.AgentGet(ctx, a.Name)
			switch {
			case err == nil:
				ha, ok = cur, true
			case herdr.IsCode(err, "agent_not_found"):
				// name cleared: agent process exited (pane may still be a shell)
				e.agentDied(ctx, a, byPane[a.PaneID])
				dirty = true
				continue
			default:
				continue // cannot tell now; the next poll decides
			}
		}
		if ha.PaneID != a.PaneID {
			a.PaneID = ha.PaneID // pane moved by the user
			dirty = true
		}
		// the terminal it runs in, learned while it provably runs there
		// (herdr lists it under its name): agents from before Terminal was
		// recorded (a hot upgrade), or whose spawn could not read it, get it
		// now, so their pane can be told apart once the CLI has exited
		if ha.TerminalID != "" && ha.Name == a.Name {
			switch {
			case a.Terminal == "":
				a.Terminal = ha.TerminalID
				dirty = true
			case a.Terminal != ha.TerminalID && !e.termWarned[a.Name]:
				if e.termWarned == nil {
					e.termWarned = map[string]bool{}
				}
				e.termWarned[a.Name] = true
				e.logf("%s runs in terminal %s, not %s as recorded at spawn: keeping the record", a.Name, ha.TerminalID, a.Terminal)
			}
		}
		prevSeen, prevEpoch := a.SeenSession, a.Epoch
		e.noteSession(a, ha)
		if a.SeenSession != prevSeen || a.Epoch != prevEpoch {
			dirty = true
		}
		if ha.Status != a.Status || ha.StateChangeSeq != a.StatusSeq {
			if ha.Status != a.Status {
				a.StatusSince = now
			}
			a.Status = ha.Status
			a.StatusSeq = ha.StateChangeSeq
			dirty = true
		}
		if a.Status == "blocked" {
			if e.handleBlocked(ctx, a) { // known dialogs are answered offline too
				dirty = true
			}
			continue
		}
		if e.St.OwnerWait[a.ItemID] {
			if it := e.St.Items[a.ItemID]; it == nil || !it.Active() {
				delete(e.St.OwnerWait, a.ItemID)
				dirty = true
			}
		}
		if e.holdPrompt(a) != "" {
			continue // nobody is prodded offline, nor before its item's owner is confirmed
		}
		if len(a.Outbox) > 0 {
			e.flushOutbox(ctx, a) // handoffs that failed earlier
			dirty = true
		}
		switch a.Status {
		case "idle", "done":
			prevTurn := ""
			if it := e.itemOf(a); it != nil {
				prevTurn = it.AnswerTurn
			}
			e.answerTurnOver(a, now)
			if it := e.itemOf(a); it != nil && it.AnswerTurn != prevTurn {
				dirty = true
			}
			if e.handleIdle(ctx, a, now) {
				dirty = true
			}
		case "working", "unknown":
			if e.checkStall(ctx, a, now) {
				dirty = true
			}
		}
	}
	if !e.offlineLocked() {
		if e.deliver(ctx, now) {
			dirty = true
		}
	}
	if dirty || e.saveErr != nil || len(e.removeQueue) > 0 {
		e.save()
	}
}

func (e *Engine) agentDied(ctx context.Context, a *state.Agent, pane herdr.Agent) {
	it := e.itemOf(a)
	screen := ""
	if t, err := e.Herdr.PaneRead(ctx, a.PaneID, 40); err == nil {
		screen = screenTail(t, 15)
	}
	e.logf("agent %s gone (pane %s)", a.Name, a.PaneID)
	label := e.itemLabel(it)
	if it != nil && it.LeftoverSweep && it.Worker == a.Name {
		// the sweep is tried once: what it did not remove is named when the item is done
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
	// detach the agent from the item but keep the worktree so the replacement keeps the work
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
	// close the leftover shell pane only if no (other) agent lives there
	if pane.PaneID == "" {
		e.closePane(ctx, a.Name, a.PaneID, a.Terminal)
	}
	// detached checkouts hold no unique work; branch worktrees are kept for the replacement
	e.forgetAgent(a, a.Branch == "")
	e.Kick()
}

// noteSession records the CLI session herdr reports for a; a change (or, on
// the first look, one other than it was started with) bumps Epoch: a fresh
// context. Caller holds e.mu.
func (e *Engine) noteSession(a *state.Agent, ha herdr.Agent) {
	if ha.AgentSession == nil || ha.AgentSession.Value == "" {
		// herdr reported a session for this agent before and now does not:
		// which context runs there is unknown until it does again (an agent
		// whose CLI never reports one, claude, keeps sup's own session)
		if a.SeenSession != "" && a.SeenSession != sessionUnknown {
			a.Epoch++
			a.SeenSession = sessionUnknown
			e.logf("%s: herdr no longer reports its CLI session; its context counts as new", a.Name)
		}
		return
	}
	was := a.SeenSession
	if was == "" {
		was = a.Session
	}
	if was != "" && was != ha.AgentSession.Value {
		a.Epoch++
		e.logf("%s runs a new CLI session now (%s, was %s)", a.Name, ha.AgentSession.Value, was)
	}
	a.SeenSession = ha.AgentSession.Value
}

// sessionUnknown is SeenSession while herdr omits a session it reported
// before: no finished review round counts for that context.
const sessionUnknown = "?"

// forgetAgent drops the agent record; removeWorktree also deletes its checkout.
func (e *Engine) forgetAgent(a *state.Agent, removeWorktree bool) {
	delete(e.St.Agents, a.Name)
	delete(e.screenCheck, a.Name)
	if !e.paneLeft(a.Name) {
		e.dropScratch(a.Name)
	} // else the agent may still run (its pane did not close): it goes with the pane
	if !removeWorktree && a.Worktree != "" && a.Branch != "" {
		// kept for a successor: remember it, so it goes when the item ends
		// even if no successor comes
		if it := e.St.Items[a.ItemID]; it != nil && it.Active() {
			it.KeptWorktree, it.KeptBranch = a.Worktree, a.Branch
		}
	}
	if removeWorktree && a.Worktree != "" {
		// drop the branch only once its work is merged or abandoned
		del, merged := false, ""
		it := e.St.Items[a.ItemID]
		if a.Branch != "" && (it == nil || !it.Active() || it.Phase == state.PhaseCleanup) {
			del = true // only if its commits are saved elsewhere (gitwt.RemoveSafely)
		}
		if it != nil {
			merged = it.MergedSHA
		}
		e.removeWorktree(a.Name, a.Worktree, a.Branch, del, merged)
	}
	// close any open blocked/stalled messages from this agent, and a failure
	// the coordinator has seen (what to do with the agent is moot now)
	for _, m := range e.St.OpenMessages() {
		if m.From == a.Name && (m.Kind == state.MsgBlocked || m.Kind == state.MsgStalled || m.Kind == state.MsgFailed && !m.Delivered.IsZero()) {
			m.Closed = e.Now()
			m.Resolution = "agent released"
		}
	}
}

func (e *Engine) handleBlocked(ctx context.Context, a *state.Agent) bool {
	if a.BlockedSeq == a.StatusSeq && a.BlockedSeq != 0 {
		return false // already handled this blocked episode
	}
	screen, err := e.Herdr.PaneVisible(ctx, a.PaneID)
	if err != nil {
		return false
	}
	// a known dialog is answered, but only a few times per episode: keys
	// that do not end it would otherwise go out every poll, and nobody
	// would hear of the dialog
	if a.AutoSeq != a.StatusSeq {
		a.AutoSeq, a.AutoTries = a.StatusSeq, 0
	}
	tried := ""
	if a.AutoTries < maxAutoTries {
		if e.autoKeys(ctx, a.Name, a.Kind, screen) {
			a.AutoTries++
			return true
		}
	} else {
		tried = fmt.Sprintf("\n(The configured auto-answer was sent %d times and did not end it.)", a.AutoTries)
	}
	a.BlockedSeq = a.StatusSeq
	if a.BlockedSeq == 0 {
		a.BlockedSeq = 1
	}
	it := e.itemOf(a)
	e.msg(state.MsgBlocked, a.Name, a.ItemID, fmt.Sprintf(
		"%s (%s, %s) is waiting on an interactive dialog:\n```\n%s\n```\nAnswer with `sup keys %s <keys>` (e.g. `enter`, `down enter`, `esc`) or `sup tell %s \"...\"`.%s",
		a.Name, a.Role, e.itemLabel(it), screenTail(screen, 25), a.Name, a.Name, tried), true)
	return true
}

// maxAutoTries: auto-answers per blocked episode before it is forwarded.
const maxAutoTries = 2

// autoKeys answers known dialogs (folder trust etc.) configured per agent kind.
func (e *Engine) autoKeys(ctx context.Context, target, kind, screen string) bool {
	ak, ok := e.Cfg.Agents[kind]
	if !ok {
		return false
	}
	for _, rule := range ak.AutoKeys {
		re, err := compiledRe(rule.Match)
		if err != nil || !re.MatchString(screen) {
			continue
		}
		e.logf("auto-answer %s dialog /%s/ with %v", target, rule.Match, rule.Keys)
		if err := e.Herdr.AgentSendKeys(ctx, target, rule.Keys); err != nil {
			e.logf("send keys %s: %v", target, err)
			return false
		}
		return true
	}
	return false
}

func (e *Engine) handleIdle(ctx context.Context, a *state.Agent, now time.Time) bool {
	if !a.Expecting {
		return false
	}
	grace := e.Cfg.Timing.IdleGrace.Duration
	if now.Sub(a.StatusSince) < grace || now.Sub(a.LastPrompt) < grace {
		return false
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
		return true
	}
	a.Expecting = false
	screen, _ := e.Herdr.PaneRead(ctx, a.PaneID, 60)
	e.msg(state.MsgStalled, a.Name, a.ItemID, fmt.Sprintf(
		"%s (%s, %s) is idle and has not reported after %d nudges. Last screen:\n```\n%s\n```\nDecide: `sup tell %s \"...\"`, `sup release %s` (then `sup unhold %s` for a fresh worker), or `sup escalate`.",
		a.Name, a.Role, e.itemLabel(it), a.Nudges, screenTail(screen, 25), a.Name, a.Name, a.ItemID), true)
	return true
}

func (e *Engine) checkStall(ctx context.Context, a *state.Agent, now time.Time) bool {
	stall := e.Cfg.Timing.Stall.Duration
	if stall <= 0 {
		return false
	}
	if t, ok := e.screenCheck[a.Name]; ok && now.Sub(t) < time.Minute {
		return false
	}
	e.screenCheck[a.Name] = now
	screen, err := e.Herdr.PaneVisible(ctx, a.PaneID)
	if err != nil {
		return false
	}
	h := sha1.Sum([]byte(stripVolatile(screen)))
	hs := hex.EncodeToString(h[:8])
	if hs != a.ScreenHash {
		a.ScreenHash, a.ScreenAt, a.StallAlerted = hs, now, false
		e.treeBusy(ctx, a) // baseline for the next stall decision
		return true
	}
	if !a.StallAlerted && now.Sub(a.ScreenAt) >= stall {
		// A frozen screen is not proof of a hang: long test suites or builds can
		// run for hours without output. If the pane's process tree is still
		// burning CPU, the agent is busy.
		if busy, cpu := e.treeBusy(ctx, a); busy {
			e.logf("%s: screen unchanged for %s but its processes are busy (cpu %s); not stalled",
				a.Name, now.Sub(a.ScreenAt).Round(time.Minute), cpu.Round(time.Second))
			a.ScreenAt = now
			return true
		}
		a.StallAlerted = true
		e.msg(state.MsgStalled, a.Name, a.ItemID, fmt.Sprintf(
			"%s (%s, %s) has shown status %q with an unchanged screen for %s. Possibly hung:\n```\n%s\n```\nInspect with `sup read %s`; then `sup keys %s esc`, `sup tell`, or `sup release`.",
			a.Name, a.Role, e.itemLabel(e.itemOf(a)), a.Status, now.Sub(a.ScreenAt).Round(time.Minute), screenTail(screen, 20), a.Name, a.Name), true)
		return true
	}
	return false
}

// treeBusy reports whether the agent's pane process tree used CPU since the
// last probe (≥ 2s), recording the new total.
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

var (
	dimRe  = regexp.MustCompile(`\x1b\[2m[^\x1b]*`)
	ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]|\r`)
)

var volatileRe = regexp.MustCompile(`\d+(\.\d+)?\s*(s|m|ms|tokens|t/s|%)|\d{1,2}:\d{2}(:\d{2})?|[◐◓◑◒✻✳✶✢·*⏺]`)

// stripVolatile removes spinners/timers so a frozen screen hashes stably.
func stripVolatile(s string) string { return volatileRe.ReplaceAllString(s, "") }

// ---- coordinator delivery ----

func (e *Engine) deliver(ctx context.Context, now time.Time) bool {
	why, mutated := e.deliverOnce(ctx, now)
	e.noteHold(why, now)
	return mutated
}

// holdLogAfter: a hold this old is logged (shorter ones are the normal
// settling and batching pauses).
var holdLogAfter = 2 * time.Minute

// noteHold records why waiting messages did not go out this poll, and logs
// a hold that lasts, once per reason: every early return of a delivery used
// to be silent, so a coordinator that never got anything left no trace.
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

// deliverOnce sends due messages to the coordinator. It returns why messages
// that should go out now did not ("" when sent, or when nothing was due),
// and whether it mutated persistent state.
func (e *Engine) deliverOnce(ctx context.Context, now time.Time) (string, bool) {
	coordinator := e.St.Coord.Name
	if coordinator == "" {
		if len(e.St.OpenMessages()) > 0 {
			return "no coordinator configured (`sup start` or `sup up`)", false
		}
		return "", false
	}
	remind := e.Cfg.Timing.Remind.Duration
	var fresh, due []*state.Message
	wake := false // something the coordinator must see now
	for _, m := range e.St.OpenMessages() {
		switch {
		case m.Delivered.IsZero():
			fresh = append(fresh, m)
			if !e.batched(m, now) {
				wake = true
			}
		case m.NeedsReply && !m.Escalated && remind > 0 && now.Sub(m.Delivered) >= remind && now.Sub(m.Reminded) >= remind:
			due = append(due, m)
			wake = true
		}
	}
	// Held-back FYIs go out with the next message that wakes the
	// coordinator, or when the oldest has waited timing.fyi_batch: every
	// delivery costs the coordinator a full turn over its whole context.
	if !wake {
		return "", false
	}
	if e.coordRestart != "" {
		return "coordinator restart in progress (" + e.coordRestart + ")", false // everything waits for it
	}
	if !e.coordSeen {
		mutated := false
		if t := e.St.Notices["coord-missing"]; now.Sub(t) > 30*time.Minute {
			e.St.Notices["coord-missing"] = now
			mutated = true
			_ = e.notify(ctx, "["+e.Cfg.Team+"] coordinator not running",
				fmt.Sprintf("%d supervisor message(s) waiting. Start the coordinator (sup start) or run `sup inbox`.", len(fresh)+len(due)))
		}
		return fmt.Sprintf("coordinator %q not found in herdr", coordinator), mutated
	}
	if e.coordStatus != "idle" && e.coordStatus != "done" {
		return fmt.Sprintf("coordinator status is %q, waiting for idle", e.coordStatus), false
	}
	// let the coordinator settle and let bursts of events batch up
	if now.Sub(e.coordSince) < 5*time.Second || now.Sub(e.St.LastDelivery) < 10*time.Second {
		return "settling", false
	}
	// don't type over the human: wait until the screen is still and the input box empty
	prevTyping := e.St.Notices["coord-typing"]
	if why := e.coordQuiet(ctx, now); why != "" {
		return why, !e.St.Notices["coord-typing"].Equal(prevTyping)
	}
	text := e.composeDigest(fresh, due)
	mutated := false
	err := e.Herdr.AgentPrompt(ctx, coordinator, text)
	if (herdr.IsCode(err, "agent_not_ready") || herdr.IsCode(err, "agent_not_found")) && e.rebindCoordinator(ctx, now) {
		mutated = true
		err = e.Herdr.AgentPrompt(ctx, coordinator, text)
	}
	if err != nil {
		e.logf("deliver to coordinator: %v", err)
		return "prompting the coordinator failed: " + err.Error(), mutated
	}
	e.St.LastDelivery = now
	e.coordStatus = "working" // optimistic until next poll
	e.coordSince = now
	for _, m := range fresh {
		m.Delivered = now
		if !m.NeedsReply {
			m.Closed = now
		}
	}
	for _, m := range due {
		m.Reminded = now
	}
	return "", true
}

// rebindCoordinator puts the coordinator's name back on the agent in its
// pane after herdr refused a prompt to that name although it lists it idle
// ("not an active named agent", seen with a pi coordinator: `agent get`
// did not find the name, while the pane still ran it). Only in the recorded
// pane, only while that pane still holds the recorded terminal (pane ids are
// handed out again), never in a worker's pane, and at most once a minute.
// Caller holds e.mu.
func (e *Engine) rebindCoordinator(ctx context.Context, now time.Time) bool {
	name, pane, want := e.St.Coord.Name, e.coordPane, e.St.Coord.Terminal
	if pane == "" {
		pane = e.St.Coord.Pane
	}
	if pane == "" || want == "" {
		return false
	}
	if t := e.St.Notices["coord-rebind"]; now.Sub(t) < time.Minute {
		return false
	}
	e.St.Notices["coord-rebind"] = now
	for _, a := range e.St.Agents {
		if a.PaneID == pane {
			return false
		}
	}
	pn, err := e.Herdr.PaneGet(ctx, pane)
	if err != nil || pn.TerminalID != want {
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

// batched reports whether an undelivered message may wait for the next
// batch: a plain FYI, younger than timing.fyi_batch.
func (e *Engine) batched(m *state.Message, now time.Time) bool {
	batch := e.Cfg.Timing.FYIBatch.Duration
	return batch > 0 && m.Kind == state.MsgFYI && !m.NeedsReply && !m.Immediate && now.Sub(m.Created) < batch
}

// coordQuiet reports why the coordinator pane does not look untouched ("" =
// it does): the screen has not changed for a few seconds and its input box
// holds no typed text.
// coordStillFor: how long the coordinator's screen must not change before
// the supervisor types into it.
var coordStillFor = 4 * time.Second

func (e *Engine) coordQuiet(ctx context.Context, now time.Time) string {
	if e.coordPane == "" {
		return ""
	}
	screen, err := e.Herdr.PaneVisible(ctx, e.coordPane)
	if err != nil {
		return "cannot read the coordinator pane: " + err.Error()
	}
	h := sha1.Sum([]byte(stripVolatile(screen)))
	hs := hex.EncodeToString(h[:8])
	if hs != e.coordHash {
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
	if err != nil || re.NumSubexp() < 1 { // no group for the typed text: cannot tell
		return ""
	}
	// Dim (SGR 2) text is the agent's ghost suggestion, not human input: drop it.
	if raw, err := e.Herdr.PaneVisibleANSI(ctx, e.coordPane); err == nil && raw != "" {
		screen = ansiRe.ReplaceAllString(dimRe.ReplaceAllString(raw, ""), "")
	}
	ms := re.FindAllStringSubmatch(screen, -1)
	if len(ms) == 0 {
		return "" // input box not recognizable: rely on the stillness check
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
	if t := e.St.Notices["coord-typing"]; now.Sub(t) > 10*time.Minute && len(e.St.OpenMessages()) > 0 {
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
	b.WriteString("\n")
	needs, act := 0, false
	for _, m := range fresh {
		b.WriteString(e.formatMsg(m))
		if m.NeedsReply {
			needs++
		}
		if m.Immediate {
			act = true // an FYI to act on (start qa, release one, catch up after a restart)
		}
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
		// nothing to decide: don't invite a status check, it costs a turn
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
		// the human's question: shown whole, and it says itself how the
		// answer goes back (`sup answer` is refused)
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
