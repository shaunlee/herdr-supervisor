package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/shaun/supervisor/internal/state"
)

// Offline mode is for a machine that leaves the network (a laptop on the
// move). While offline nothing that needs the network runs (tracker reads,
// claims and heartbeats, base sync, identity checks, dispatch), and nobody is
// prodded: no nudges, stall alerts, stuck-item notices or coordinator
// deliveries, because every agent and the coordinator are cut off too. Local
// bookkeeping goes on: agent status, dialogs, questions and reports queue up,
// pane and worktree cleanup. Agents are not interrupted; ones that run local
// work (tests, builds) carry on.

// offlineLocked: the network-facing and prodding paths are off. Caller holds e.mu.
func (e *Engine) offlineLocked() bool { return e.St.Offline || e.resuming }

// trackerBound: handling this report reads or writes the tracker.
func trackerBound(event string, it *state.Item) bool {
	switch event {
	case EvPR, EvPushed, EvFindings, EvMerged:
		return true
	case EvDone:
		return it.Kind == state.KindIssue || it.QATarget != ""
	case EvCleaned:
		return it.Kind == state.KindIssue // finishing releases the issue claim
	}
	return false
}

// workflowEvent: a report that moves an item along (not progress, ask or failed).
func workflowEvent(event string) bool {
	switch event {
	case EvPR, EvPushed, EvFindings, EvMerged, EvDone, EvCleaned, EvOptions:
		return true
	}
	return false
}

// holdPrompt says why prompts to a do not go out now ("" = they do): offline,
// or its item's owner is unconfirmed since `sup online`. Held prompts wait in
// its outbox. Caller holds e.mu.
func (e *Engine) holdPrompt(a *state.Agent) string {
	switch {
	case e.offlineLocked():
		return "the supervisor is offline"
	case a != nil && e.St.OwnerWait[a.ItemID]:
		return "who owns its item is not confirmed since the network came back"
	}
	return ""
}

// IsOffline reports whether the team is offline.
func (e *Engine) IsOffline() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.St.Offline
}

// GoOffline puts the team offline.
func (e *Engine) GoOffline() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.offlineGen++ // a `sup online` still running sees this and stops
	if e.St.Offline {
		if e.resuming {
			return fmt.Sprintf("%s: staying offline (the running `sup online` is cancelled)", e.Cfg.Team)
		}
		return fmt.Sprintf("%s: already offline since %s", e.Cfg.Team, e.St.OfflineSince.Local().Format("15:04"))
	}
	defer e.save()
	e.St.Offline, e.St.OfflineSince = true, e.Now().Round(0) // wall clock: the monotonic one may stop while asleep
	e.logf("offline: tracker, claims, sync and dispatch stopped; agents are not prodded")
	return fmt.Sprintf("%s: offline. Tracker, claims, base sync and dispatch are stopped; agents keep running and are not nudged. Run `sup online` when the network is back.", e.Cfg.Team)
}

// GoOnline brings an offline team back: it first confirms the tracker is
// reachable (unless force), then checks who owns each item (another
// supervisor may have taken one over while this one could not heartbeat),
// renews the claims, and only then tells the agents that were cut off to
// carry on and lets dispatch run again. Clocks that ran while offline are
// restarted so no watchdog fires for the time away.
func (e *Engine) GoOnline(ctx context.Context, force bool) (string, error) {
	e.mu.Lock()
	if !e.St.Offline {
		e.mu.Unlock()
		return e.Cfg.Team + ": not offline", nil
	}
	if e.resuming {
		e.mu.Unlock()
		return e.Cfg.Team + ": already coming back online", nil
	}
	e.resuming = true
	since := e.St.OfflineSince
	gen := e.offlineGen
	e.mu.Unlock()
	done := false
	defer func() {
		if !done {
			e.mu.Lock()
			e.resuming = false
			e.mu.Unlock()
		}
	}()

	var note string
	if _, err := e.Tracker.ListOpenIssues(ctx); err != nil {
		if !force {
			return "", fmt.Errorf("%s: still offline: the %s tracker is not reachable (%v). Retry `sup online` when the network is back, or `sup online --force`", e.Cfg.Team, e.Tracker.Name(), err)
		}
		note = fmt.Sprintf(" The %s tracker is still not reachable (%v): ownership could not be checked; dispatch waits for it.", e.Tracker.Name(), err)
	}

	e.mu.Lock()
	if e.offlineGen != gen {
		e.mu.Unlock()
		return "", fmt.Errorf("%s: `sup offline` came in meanwhile: staying offline", e.Cfg.Team)
	}
	now := e.Now()
	away := now.Round(0).Sub(since.Round(0)).Round(time.Minute)
	e.St.Offline, e.St.OfflineSince = false, time.Time{}
	// held from the first save that says "online": a daemon restarted before
	// the ownership checks below finish must not send queued work either
	e.holdUnconfirmed(nil)
	e.restartClocks(now)
	e.lastWhoami = time.Time{}
	e.lastBaseSync = time.Time{}
	e.save()
	e.mu.Unlock()

	// ownership first: an item taken over elsewhere releases its agents here
	// instead of being told to continue
	// (the run loop's checks stay held back by e.resuming meanwhile)
	e.whoami(ctx)
	verified, why := e.claimChecks(ctx)
	e.heartbeats(ctx)

	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	e.resuming, done = false, true
	if e.offlineGen != gen {
		// offline again meanwhile: nobody is prompted; the next online does it
		if !e.St.Offline {
			e.St.Offline, e.St.OfflineSince = true, e.Now().Round(0)
		}
		return "", fmt.Errorf("%s: `sup offline` came in meanwhile: offline again", e.Cfg.Team)
	}
	claims := e.claimer() != nil
	told, unsure, checked := 0, 0, 0
	for range verified {
		checked++
	}
	if claims {
		e.holdUnconfirmed(verified)
	}
	for _, a := range e.St.SortedAgents() {
		if !a.Ready || a.Releasing || !a.Expecting || a.Status == "working" || a.Status == "blocked" {
			continue // busy, waiting on a dialog, or not waiting for a report
		}
		it := e.itemOf(a)
		if it != nil && e.St.OwnerWait[it.ID] {
			unsure++ // maybe taken over meanwhile: the regular checks decide first
			continue
		}
		if err := e.prompt(ctx, a, fmt.Sprintf("[supervisor] The network is back (this machine was offline for %s). "+
			"If a command, push, or API call failed meanwhile, retry it. Then continue working on: %s. "+
			"When your step is done, run the matching `sup report <event>`.", away, e.itemLabel(it))); err == nil {
			told++
		}
	}
	e.logf("online after %s; %d item(s) ownership checked, %d agent(s) told to continue, %d not (unchecked: %s)", away, checked, told, unsure, why)
	e.Kick()
	own := ""
	switch {
	case !claims:
		own = "Claims are off: no ownership to check. "
	default:
		own = fmt.Sprintf("Ownership checked for %d item(s). ", checked)
	}
	if unsure > 0 {
		if why == "" {
			why = "not read"
		}
		own += fmt.Sprintf("%d agent(s) were NOT told to continue: their item's owner could not be checked (%s); the regular checks retry every reconcile and the usual nudges follow. ", unsure, why)
	}
	return fmt.Sprintf("%s: online (offline for %s). %s%d agent(s) told to continue, dispatch resumed.%s",
		e.Cfg.Team, away, own, told, note), nil
}

// holdUnconfirmed puts every item with agents whose owner is not confirmed
// (not in verified) on hold: nothing queued goes out to its agents, busy or
// not, and nobody prods them, until a claim check confirms it (St.OwnerWait,
// saved with the state). No-op with claims off. Caller holds e.mu.
func (e *Engine) holdUnconfirmed(verified map[string]bool) {
	if e.claimer() == nil {
		return
	}
	for _, it := range e.St.Items {
		if it.Kind == state.KindIssue && it.Active() && it.Foreign == nil && (it.Worker != "" || it.Reviewer != "") && !verified[it.ID] {
			if e.St.OwnerWait == nil {
				e.St.OwnerWait = map[string]bool{}
			}
			e.St.OwnerWait[it.ID] = true
		}
	}
}

// restartClocks makes the time spent offline count for nothing: idle and
// stall timers, stuck-item timers and reminder schedules start over. Caller
// holds e.mu.
func (e *Engine) restartClocks(now time.Time) {
	for _, a := range e.St.Agents {
		a.StatusSince, a.ScreenAt = now, now
		if a.Expecting {
			a.LastPrompt = now
		}
		a.Nudges, a.StallAlerted = 0, false
	}
	for k := range e.screenCheck {
		delete(e.screenCheck, k)
	}
	for _, it := range e.St.Items {
		it.Stuck = time.Time{}
		it.OwnerChecked = time.Time{} // check ownership now
	}
	if e.St.Notices == nil {
		e.St.Notices = map[string]time.Time{}
	}
	for _, k := range []string{"human-stale", "coord-blocked"} {
		e.St.Notices[k] = now
	}
}
