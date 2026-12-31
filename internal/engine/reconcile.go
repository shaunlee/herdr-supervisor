package engine

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/capacity"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

var mergeReportWait = 10 * time.Minute

func (e *Engine) Reconcile(ctx context.Context) {
	e.mu.Lock()
	off := e.offlineLocked()
	e.mu.Unlock()
	if off {
		e.sweepOrphans(ctx)
		e.mu.Lock()
		defer e.mu.Unlock()
		defer e.save()
		e.retryLeftovers(ctx)
		return
	}
	var (
		issues []tracker.Issue
		ierr   error
		prs    []tracker.PR
		perr   error
		sample capacity.Sample
		serr   error
		wg     sync.WaitGroup
	)
	wg.Add(4)
	go func() {
		defer wg.Done()
		issues, ierr = e.Tracker.ListOpenIssues(ctx)
	}()
	go func() {
		defer wg.Done()
		prs, perr = e.Tracker.ListOpenPRs(ctx)
	}()
	go func() {
		defer wg.Done()
		sample, serr = e.Sample()
	}()
	go func() {
		defer wg.Done()
		e.whoami(ctx)
	}()
	wg.Wait()
	if serr != nil {
		e.logf("capacity sample: %v", serr)
	}
	e.syncBase(ctx)
	e.sweepOrphans(ctx)
	view := prsOfPass{open: prs}
	if ierr == nil && perr == nil {
		view = e.completePRs(ctx, prs)
		prs = view.open
		e.mu.Lock()
		if !e.offlineLocked() {
			e.followPRs(view)
		}
		e.mu.Unlock()
		e.readOwners(ctx, prs)
		e.settlePRClaims(ctx)
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	if e.offlineLocked() {
		e.retryLeftovers(ctx)
		return
	}
	now := e.Now()
	e.trackerOK = ierr == nil && perr == nil
	if !e.trackerOK {
		err := cmp.Or(ierr, perr)
		e.logf("tracker: %v", err)
		e.notice("tracker-error", 30*time.Minute, state.MsgFailed, "",
			fmt.Sprintf("Cannot read the %s tracker: %v\nDispatch is paused until it recovers. Check the CLI login.", e.Tracker.Name(), err), true)
	} else {
		delete(e.St.Notices, "tracker-error")
		var in []tracker.Issue
		anyOpen := map[string]bool{}
		for _, is := range issues {
			anyOpen[is.Key] = true
			if e.wanted(is) {
				in = append(in, is)
			}
		}
		e.lastIssues, e.lastPRs = in, prs
		e.syncIssues(ctx, issues, now)
		e.St.RoleChosenKept = true
		e.giveUpOthersWork(ctx)
		e.syncPRs(ctx, view, now)
		e.retryCloses(ctx)
		e.settleClaims(ctx)
		e.qaTriggers(ctx, issues)
		e.startConflictScan(ctx, now)
		e.checkDeps(ctx, anyOpen, sample)
	}
	e.retryLeftovers(ctx)
	e.gateDirections(ctx)
	e.askDueReviews()
	e.askLessons(ctx)
	e.queueRetro(ctx)
	e.dispatch(ctx, sample)
	if e.trackerOK {
		e.lastOpen = e.classifyOpen(issues)
		e.askUnhandled(e.lastOpen)
	}
	e.watchdog(now)
	e.itemWatchdog(now)
	e.channelWatchdog(ctx, now)
}

func (e *Engine) itemWatchdog(now time.Time) {
	limit := max(e.Cfg.Timing.IdleGrace.Duration*5, 5*time.Minute)
	waiting := map[string]bool{}
	for _, m := range e.St.OpenMessages() {
		if m.NeedsReply && m.ItemID != "" {
			waiting[m.ItemID] = true
		}
	}
	_, capped := e.roleWaits()
	for _, nd := range capped {
		waiting[nd.it.ID] = true
	}
	for _, it := range e.St.SortedItems() {
		key := "stuck-" + it.ID
		busy := it.Held && e.failedIdle(it) == nil || !it.Active() || waiting[it.ID] || it.Phase == state.PhaseQueued || e.depWait(it)
		for _, n := range []string{it.Worker, it.Reviewer} {
			if a := e.St.Agents[n]; a != nil && (!a.Ready || a.Expecting || a.Status == "working") {
				busy = true
			}
		}
		if busy {
			it.Stuck = time.Time{}
			delete(e.St.Notices, key)
			continue
		}
		if it.Stuck.IsZero() {
			it.Stuck = now
			continue
		}
		if now.Sub(it.Stuck) < limit {
			continue
		}
		if it.Phase == state.PhaseChoosing {
			e.notice(key, e.Cfg.Timing.Remind.Duration, state.MsgStalled, it.ID, fmt.Sprintf(
				"%s waits for a human to pick its design direction (%s), and no question about it is open. "+
					"Show the options on the issue to the human and pass on their answer with `sup pick %s \"...\"` (or `--again`); to keep the current design, close the issue.",
				e.itemLabel(it), now.Sub(it.Stuck).Round(time.Minute), it.ID), true)
			continue
		}
		why := fmt.Sprintf("phase %s, worker %q, reviewer %q", it.Phase, it.Worker, it.Reviewer)
		if it.Phase == state.PhasePROpen && it.Reviewer == "" {
			why += fmt.Sprintf("; no reviewer could start (capacity: %s)", cmp.Or(e.gateReason, e.lastCap.Reason))
		}
		if a := e.failedIdle(it); a != nil {
			why += fmt.Sprintf("; %s reported it cannot continue %s ago and was told nothing since: `sup tell %s` to go on, or `sup release %s`",
				a.Name, now.Sub(a.Failed).Round(time.Minute), a.Name, a.Name)
		}
		e.notice(key, e.Cfg.Timing.Remind.Duration, state.MsgStalled, it.ID, fmt.Sprintf(
			"%s has not moved for %s and nobody is working on it (%s). Decide: `sup tell`, `sup spawn`, `sup release` + `sup unhold`, or `sup hold` with a reason.",
			e.itemLabel(it), now.Sub(it.Stuck).Round(time.Minute), why), true)
	}
}

func (e *Engine) channelWatchdog(ctx context.Context, now time.Time) {
	remind := e.Cfg.Timing.Remind.Duration
	if remind <= 0 {
		return
	}
	var stale, escalated []*state.Message
	pending := 0
	for _, m := range e.St.Messages {
		if !m.Closed.IsZero() {
			continue
		}
		if m.Delivered.IsZero() && !e.batched(m, now) {
			pending++
		}
		switch {
		case isLessonsAsk(m):
		case m.Escalated:
			escalated = append(escalated, m)
		case m.NeedsReply && now.Sub(m.Created) >= 2*remind:
			stale = append(stale, m)
		}
	}
	if len(stale) > 0 && now.Sub(e.St.Notices["human-stale"]) >= 2*remind {
		e.St.Notices["human-stale"] = now
		_ = e.notify(ctx, fmt.Sprintf("[%s] %d decision(s) stuck", e.Cfg.Team, len(stale)),
			fmt.Sprintf("The coordinator (%s, status %s) has not handled them for %s+. Check its pane or run `sup inbox`.",
				e.St.Coord.Name, e.coordStatus, (2*remind).Round(time.Minute)))
	}
	if e.coordStatus == "blocked" && pending > 0 && now.Sub(e.St.Notices["coord-blocked"]) >= remind {
		e.St.Notices["coord-blocked"] = now
		_ = e.notify(ctx, fmt.Sprintf("[%s] coordinator is waiting on a dialog", e.Cfg.Team),
			fmt.Sprintf("%d supervisor message(s) can't be delivered until you answer the coordinator's prompt.", pending))
	}
	if len(escalated) > 0 && now.Sub(e.St.Notices["human-escalated"]) >= remind {
		e.St.Notices["human-escalated"] = now
		_ = e.notify(ctx, fmt.Sprintf("[%s] %d escalation(s) waiting for you", e.Cfg.Team, len(escalated)), oneLine(escalated[0].Text, 160))
	}
}

func (e *Engine) wanted(is tracker.Issue) bool {
	tc := e.Cfg.Tracker
	return e.excludedBy(is.Labels) == "" &&
		(len(tc.IncludeLabels) == 0 || anyFold(is.Labels, tc.IncludeLabels)) &&
		(len(tc.Authors) == 0 || anyFold([]string{is.Author}, tc.Authors))
}

func anyFold(have, want []string) bool {
	for _, h := range have {
		for _, w := range want {
			if strings.EqualFold(h, w) {
				return true
			}
		}
	}
	return false
}

func (e *Engine) hasRole(r string) bool { return e.Roles[r] != nil }

func (e *Engine) repickRole(it *state.Item, labels []string) {
	if it.Kind != state.KindIssue || it.RoleChosen || it.Priority || it.Phase != state.PhaseQueued || it.Worker != "" || it.PR > 0 || len(it.WorkerSessions) > 0 {
		return
	}
	r := e.roleFor(labels)
	if !e.St.RoleChosenKept && r != it.Role {
		it.RoleChosen = true
		e.logf("%s: keeps its %s (chosen before this version; labels say %s)", it.ID, it.Role, r)
		return
	}
	if r != it.Role {
		e.logf("%s: labels now pick a %s (was %s)", it.ID, r, it.Role)
		it.Role = r
	}
}

func (e *Engine) roleFor(labels []string) string {
	for _, l := range labels {
		if r, ok := e.Cfg.Policy.RoleByLabel[strings.ToLower(l)]; ok && e.Roles[r] != nil {
			return r
		}
	}
	if e.Roles[e.Cfg.Policy.DefaultRole] != nil {
		return e.Cfg.Policy.DefaultRole
	}
	return "coder"
}

func (e *Engine) syncIssues(ctx context.Context, issues []tracker.Issue, now time.Time) {
	open, anyOpen := map[string]bool{}, map[string]bool{}
	for _, is := range issues {
		anyOpen[is.Key] = true
		if !e.wanted(is) {
			continue
		}
		open[is.Key] = true
		id := "issue-" + is.Key
		it := e.St.Items[id]
		if it == nil {
			if busy, who := e.assignedElsewhere(is); busy {
				e.notice("assigned-"+id, e.Cfg.Timing.StaleClaim.Duration, state.MsgFYI, "", fmt.Sprintf(
					"Issue #%s %q is assigned to %s, so it is not dispatched. To have the team work on it anyway: `sup takeover issue-%s \"reason\"`.",
					is.Key, is.Title, who, is.Key), false)
				continue
			}
			e.St.Items[id] = &state.Item{ID: id, Kind: state.KindIssue, Key: is.Key, Title: is.Title, URL: is.URL,
				Role: e.roleFor(is.Labels), Phase: state.PhaseQueued, Created: now, Updated: now}
			e.updateFromIssue(ctx, e.St.Items[id], is)
			e.logf("new %s %q", id, is.Title)
			continue
		}
		switch {
		case !it.Active() && it.PendingClose != "":
		case !it.Active() && now.Sub(it.Closed) > 10*time.Minute:
			it.Phase, it.PR, it.Rounds, it.Held, it.HeldWhy, it.Respawns = state.PhaseQueued, 0, 0, false, "", 0
			it.Direction, it.Redo, it.OptionsAt, it.SpelledOut, it.LeftoverSweep = "", "", 0, false, false
			it.Title, it.Updated = is.Title, now
			e.msg(state.MsgFYI, "supervisor", id, fmt.Sprintf("Issue #%s was reopened; re-queued for a %s.", is.Key, it.Role), false)
		default:
			e.updateFromIssue(ctx, it, is)
			if it.Phase == state.PhaseQueued && it.Worker == "" && !it.Priority && it.Takeover == "" {
				if busy, who := e.assignedElsewhere(is); busy {
					delete(e.St.Items, id)
					e.notice("assigned-"+id, e.Cfg.Timing.StaleClaim.Duration, state.MsgFYI, "", fmt.Sprintf(
						"Issue #%s %q was assigned to %s after it was queued, so it is no longer dispatched. To have the team work on it anyway: `sup takeover issue-%s \"reason\"`.",
						is.Key, is.Title, who, is.Key), false)
				}
			}
		}
	}
	for id, it := range e.St.Items {
		if it.Kind != state.KindIssue || !it.Active() {
			continue
		}
		if it.Phase == state.PhaseQueued && !open[it.Key] && it.Worker == "" {
			if it.Priority && !anyOpen[it.Key] {
				is, err := e.Tracker.GetIssue(ctx, it.Key)
				if err != nil {
					it.LookupFails++
					e.logf("queued request %s: issue lookup failed: %v (keeping it, not dispatched)", it.ID, err)
					continue
				}
				if is.State == "open" && e.wanted(is) {
					it.LookupFails = 0
					e.updateFromIssue(ctx, it, is)
					continue
				}
			}
			delete(e.St.Items, id)
			continue
		}
		if anyOpen[it.Key] {
			it.LookupFails = 0
		}
		if anyOpen[it.Key] || it.Phase == state.PhaseCleanup || (it.PR > 0 && !it.Held) || e.St.OwnerWait[it.ID] || e.issueOpen(ctx, it) {
			continue
		}
		e.retire(ctx, it, fmt.Sprintf("Issue #%s was closed outside the workflow.", it.Key))
	}
}

func (e *Engine) issueOpen(ctx context.Context, it *state.Item) bool {
	is, err := e.Tracker.GetIssue(ctx, it.Key)
	if err != nil {
		it.LookupFails++
		e.logf("issue #%s missing from the open list, lookup failed (%d in a row): %v (keeping it)", it.Key, it.LookupFails, err)
		if it.LookupFails >= 3 {
			e.notice("lookup-"+it.ID, e.Cfg.Timing.StaleClaim.Duration, state.MsgQuestion, it.ID, fmt.Sprintf(
				"Issue #%s is no longer in the open-issue list and looking it up fails (%v). It may have been deleted or transferred. "+
					"If so, tell its workers to stop (`sup release <agent>`); otherwise `sup ack <this id>`.", it.Key, err), true)
		}
		return true
	}
	it.LookupFails = 0
	delete(e.St.Notices, "lookup-"+it.ID)
	return is.State == "open"
}

func (e *Engine) retire(ctx context.Context, it *state.Item, why string) {
	it.Held, it.HeldWhy = false, ""
	if rv := e.St.Agents[it.Reviewer]; rv != nil {
		e.release(ctx, rv, "item retired")
	}
	it.Reviewer = ""
	e.closeMsgs("item retired", func(m *state.Message) bool { return m.ItemID == it.ID && m.NeedsReply })
	if cd := e.St.Agents[it.Worker]; cd != nil && cd.Ready {
		it.Phase = state.PhaseCleanup
		note := e.cleanupHandoff(ctx, cd, "[supervisor] "+why+" Stop working on it. Clean up every resource you created for it."+leaveScratch+" Then run `sup report cleaned -m \"...\"`.")
		e.msg(state.MsgFYI, "supervisor", it.ID, why+" Its worker is cleaning up and will be released"+note+".", false)
		return
	}
	if it.WorkerParked {
		it.Phase = state.PhaseCleanup
		e.msg(state.MsgFYI, "supervisor", it.ID, why+" Its worker was parked for capacity; it is respawned to clean up.", false)
		return
	}
	e.msg(state.MsgFYI, "supervisor", it.ID, why+" Item retired.", false)
	e.finish(ctx, it)
}

func (e *Engine) syncPRs(ctx context.Context, view prsOfPass, now time.Time) {
	prs := view.open
	openPR, linked := map[int]tracker.PR{}, map[int]*state.Item{}
	for _, p := range prs {
		openPR[p.Number] = p
	}
	for _, it := range e.St.Items {
		if it.PR > 0 && it.Active() {
			linked[it.PR] = it
		}
	}
	maps.DeleteFunc(e.adoptWait, func(_ string, pr int) bool { return !view.unknown[pr] })
	if e.adoptWait == nil {
		e.adoptWait = map[string]int{}
	}
	for key, q := range e.St.UnreadableMsgs { // known from before a restart
		if view.unknown[q.PR] {
			e.adoptWait["issue-"+key] = q.PR
		}
	}
	for _, p := range prs {
		if li := linked[p.Number]; li != nil || p.Draft {
			if li != nil && li.Kind == state.KindPR {
				e.adoptExternal(ctx, li, p)
			}
			continue
		}
		verdict := e.judgePR(p)
		if verdict == prLeave {
			continue
		}
		if id, ok := strings.CutPrefix(p.HeadRef, "sup/"); ok {
			if it := e.St.Items[id]; it != nil && it.Active() && it.PR == 0 {
				if e.St.OwnerWait[it.ID] {
					continue
				}
				why := e.foreignPR(p, true)
				if why == "" {
					it.PR = p.Number
					delete(e.St.Notices, "adopt-wait-"+it.ID)
					if it.Worker == "" && (it.Phase == state.PhaseWorking || it.Phase == state.PhaseQueued) {
						it.Phase = state.PhasePROpen
					} else if cd := e.St.Agents[it.Worker]; cd != nil && cd.Ready && it.Phase == state.PhaseWorking {
						e.logf("%s: adopted PR #%d while %s works on it", it.ID, p.Number, cd.Name)
						e.handoff(ctx, cd, fmt.Sprintf("[supervisor] Open PR #%d (branch %s) is already the PR for %s. Do not open another one: "+
							"continue on that branch, make sure it fulfils the issue, push, then run `sup report pr --pr %d`.", p.Number, p.HeadRef, it.ID, p.Number))
					}
					continue
				}
				if e.codeLogin == "" && !p.CrossRepo {
					e.adoptWait[it.ID] = p.Number
					e.notice("adopt-wait-"+it.ID, time.Hour, state.MsgFYI, it.ID, fmt.Sprintf(
						"%s waits: open PR #%d is on its branch %s, but whether this account opened it cannot be checked yet (the code-host login is unknown; it is looked up again every minute). No coder starts meanwhile.",
						it.ID, p.Number, p.HeadRef), false)
					continue
				}
				e.notice("adopt-"+strconv.Itoa(p.Number), 0, state.MsgFYI, it.ID, fmt.Sprintf(
					"Open PR #%d uses branch %s, which looks like %s's, but it was not adopted: %s. It is handled as an external PR.",
					p.Number, p.HeadRef, it.ID, why), false)
			} else if it != nil && !it.Active() && e.directionMissing(it) {
				key := strconv.Itoa(p.Number)
				if !e.St.SeenPRs[key] {
					e.St.SeenPRs[key] = true
					e.msg(state.MsgQuestion, "supervisor", "", fmt.Sprintf(
						"Open PR #%d (branch %s) holds a design for %s that no human picked, and that item is closed. "+
							"Close the PR via the tracker CLI (the current design stays), then `sup ack <this id>`.", p.Number, p.HeadRef, it.ID), true)
				}
				continue
			}
		}
		key := strconv.Itoa(p.Number)
		if e.Cfg.Policy.ReviewExternalPRs && verdict != prAsk {
			if id := "pr-" + key; e.St.Items[id] == nil {
				forIssue, _ := issueOfBranch(p)
				e.St.Items[id] = &state.Item{ID: id, Kind: state.KindPR, Key: key, PR: p.Number, ForIssue: forIssue, Title: p.Title, URL: p.URL,
					Role: "coder", Phase: state.PhasePROpen, Created: now, Updated: now, Base: e.ownBase(p.BaseRef)}
			}
		} else if !e.St.SeenPRs[key] {
			e.St.SeenPRs[key] = true
			e.msg(state.MsgQuestion, "supervisor", "", fmt.Sprintf(
				"Open PR #%d %q (branch %s) is not managed by the supervisor. Every PR must be closed for the team to finish. "+
					"Options: `sup spawn reviewer --pr %d` (review, then merge or send back), or close it yourself via the tracker CLI, then `sup ack <this id>`.",
				p.Number, p.Title, p.HeadRef, p.Number), true)
		}
	}
	for _, it := range e.St.Items {
		if it.PR == 0 || !it.Active() || strings.HasPrefix(it.HeldWhy, fmt.Sprintf("PR #%d closed", it.PR)) || e.St.OwnerWait[it.ID] {
			continue
		}
		if _, ok := openPR[it.PR]; ok || !(conflictPhases[it.Phase] || it.Phase == state.PhaseChoosing) {
			continue
		}
		p, known := view.ended[it.PR]
		if !known {
			var err error
			if p, err = e.Tracker.GetPR(ctx, it.PR); err != nil {
				continue
			}
		}
		switch p.State {
		case "merged":
			if rv := e.St.Agents[it.Reviewer]; rv != nil && rv.Expecting {
				reviewed := it.ReviewSHA == "" || p.HeadSHA == "" || p.HeadSHA == it.ReviewSHA
				if it.MergeSeen.IsZero() {
					it.MergeSeen = now
				}
				if reviewed && now.Sub(it.MergeSeen) < mergeReportWait {
					continue
				}
			}
			e.logf("%s: PR #%d merged outside the workflow", it.ID, it.PR)
			if it.ReviewSHA != "" && p.HeadSHA != "" && p.HeadSHA != it.ReviewSHA {
				e.msg(state.MsgFailed, "supervisor", it.ID, fmt.Sprintf("PR #%d was merged outside the review flow at head %s, but the last review covered %s: the commits %s..%s went in unreviewed. "+
					"Review them (`git log -p %s..%s`) and fix forward or revert.", it.PR, short(p.HeadSHA), short(it.ReviewSHA),
					short(it.ReviewSHA), short(p.HeadSHA), it.ReviewSHA, p.HeadSHA), true)
			}
			e.baseSyncDue, e.conflictDue, it.Merged, it.MergedSHA = true, true, true, p.HeadSHA
			e.deleteMergedBranch(p)
			closeNote := e.closeIssue(ctx, it, fmt.Sprintf("Resolved by PR #%d (closed by supervisor).", it.PR))
			e.msg(state.MsgFYI, "supervisor", it.ID, fmt.Sprintf("PR #%d was merged outside the review flow; moving to cleanup.%s", it.PR, closeNote), false)
			if rv := e.St.Agents[it.Reviewer]; rv != nil {
				e.release(ctx, rv, "pr merged")
			}
			it.Phase = state.PhaseCleanup
			if cd := e.St.Agents[it.Worker]; cd != nil && cd.Ready {
				e.cleanupHandoff(ctx, cd, fmt.Sprintf("[supervisor] PR #%d was merged. Clean up every resource you created for this work."+leaveScratch+" Then run `sup report cleaned -m \"...\"`.", it.PR))
			} else if !it.WorkerParked {
				e.finish(ctx, it)
			}
		case "closed":
			if it.Kind == state.KindPR {
				e.retire(ctx, it, fmt.Sprintf("PR #%d was closed without merging.", it.PR))
				continue
			}
			it.Held, it.HeldWhy = true, fmt.Sprintf("PR #%d closed without merge", it.PR)
			e.msg(state.MsgFailed, "supervisor", it.ID, fmt.Sprintf(
				"PR #%d for %s was closed without merging. Decide: `sup tell %s \"open a new PR ...\"` then `sup unhold %s`, or release the workers (`sup release`) and close the issue.",
				it.PR, e.itemLabel(it), it.Worker, it.ID), true)
		}
	}
}

type need struct {
	it       *state.Item
	role     string
	slot     string
	prio     int
	inFlight bool
	deps     depState
}

func (e *Engine) needs() []need {
	var out []need
	for i, it := range e.St.SortedItems() {
		if !it.Active() || it.Held || it.Foreign != nil || e.St.OwnerWait[it.ID] || it.BaseWhy != "" && it.Phase != state.PhaseCleanup {
			continue
		}
		base := i + 10
		switch it.Phase {
		case state.PhaseQueued:
			if it.Worker != "" || (!it.Priority && (!e.Cfg.Policy.AutoDispatch || e.St.Paused || !e.trackerOK)) ||
				(it.Kind == state.KindIssue && (!e.trackerOK || it.LookupFails > 0)) || e.adoptWait[it.ID] != 0 {
				continue
			}
			p := base + 1000
			if it.Priority {
				p = base + 500
			}
			out = append(out, need{it: it, role: it.Role, slot: "worker", prio: p, deps: e.depState(it)})
		case state.PhaseWorking, state.PhaseFixing, state.PhaseCleanup:
			if it.Worker == "" && e.adoptWait[it.ID] == 0 {
				out = append(out, need{it: it, role: workerRole(it), slot: "worker", prio: base, inFlight: true, deps: e.depState(it)})
			}
		case state.PhasePROpen, state.PhaseReviewing:
			if it.Reviewer == "" && (e.Cfg.Policy.AutoReview || it.Priority || it.Phase == state.PhaseReviewing) && !e.directionMissing(it) && e.reviewWait(it) == "" &&
				(e.claimer() == nil || !e.readBackoff(issueToReview(it))) {
				out = append(out, need{it: it, role: "reviewer", slot: "reviewer", prio: base, inFlight: true})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].prio < out[j].prio })
	return out
}

func (e *Engine) dispatch(ctx context.Context, sample capacity.Sample) {
	if e.draining {
		return
	}
	b := e.budget(sample)
	e.lastCap, e.lastSample = b.dNew, sample
	slotWaits, roleWaits := 0, map[string]int{}
	defer func() { e.logRoleWaits(roleWaits) }()
	nds := e.needs()
	if len(nds) == 0 {
		return
	}
	ws := e.teamWorkspace(ctx, e.St.Coord.Name)
	if ws == "" {
		e.noWorkspace(ctx, len(nds))
		return
	}
	for _, nd := range nds {
		switch b.admit(nd) {
		case startNow:
			e.startSpawn(ctx, nd, ws)
		case waitSlot:
			slotWaits++
		case waitRole:
			roleWaits[nd.role]++
		}
	}
	if slotWaits > 0 {
		e.logf("capacity: %d need(s) waiting (%s)", slotWaits, b.slotReason())
	}
}

func (e *Engine) noWorkspace(ctx context.Context, waiting int) {
	now := e.Now()
	if now.Sub(e.St.Notices["no-workspace"]) < 30*time.Minute {
		return
	}
	e.St.Notices["no-workspace"] = now
	e.logf("%d agent(s) to start, but no herdr workspace for them: no coordinator found, and the daemon is not in a herdr pane", waiting)
	_ = e.notify(ctx, "["+e.Cfg.Team+"] agents wait for the coordinator",
		fmt.Sprintf("%d agent(s) wait to start: sup opens them where the coordinator runs. Run `sup start` in this repo.", waiting))
}

func (e *Engine) watchdog(now time.Time) {
	active, held, queued := 0, 0, 0
	var heldList []string
	parked := map[string]bool{}
	for _, o := range e.lastOpen {
		parked["issue-"+o.Key] = o.Class == openParked
	}
	for _, it := range e.St.SortedItems() {
		if !it.Active() || it.Retro || parked[it.ID] {
			continue
		}
		active++
		if it.Held {
			held++
			heldList = append(heldList, fmt.Sprintf("%s (%s)", it.ID, it.HeldWhy))
		}
		if it.Phase == state.PhaseQueued {
			queued++
		}
	}
	if e.trackerOK {
		done := active == 0 && e.workingAgents() == 0 && e.spawning == len(e.retroSpawns) && len(e.lastPRs) == 0 && teamDone(e.lastOpen)
		e.idleNotice(e.lastOpen, done)
		if done {
			e.teamStuck(0, nil, "")
			return
		}
	}
	if active == 0 || len(e.St.Agents) > 0 || e.spawning > 0 {
		e.teamStuck(active, nil, "")
		return
	}
	var why, sig []string
	if e.St.Paused {
		why = append(why, "team is paused (`sup resume`)")
		sig = append(sig, "paused")
	}
	if !e.Cfg.Policy.AutoDispatch && queued > 0 {
		why = append(why, fmt.Sprintf("%d queued item(s) and auto_dispatch is off: use `sup spawn <role> --issue N`", queued))
		sig = append(sig, fmt.Sprintf("queued %d", queued))
	}
	if held > 0 {
		why = append(why, "held: "+strings.Join(heldList, "; "))
		sig = append(sig, heldList...)
	}
	if e.lastCap.Slots == 0 {
		why = append(why, "no capacity: "+e.lastCap.Reason)
		if len(sig) == 0 { // capacity comes and goes: it changes the reasons only when it is the only one
			sig = append(sig, "no capacity")
		}
	}
	e.teamStuck(active, why, strings.Join(sig, "\n"))
}

// teamStuck tells the coordinator once per set of reasons, like the QUESTION
// about undecided issues: an unanswered IDLE is reminded through the inbox.
// Reasons that come and go (capacity) wait out the remind interval. An empty
// sig means nothing is stuck, and the open IDLE is closed.
func (e *Engine) teamStuck(active int, why []string, sig string) {
	if sig == e.St.StuckSig || sig != "" && e.Now().Sub(e.St.Notices["team-idle"]) < e.Cfg.Timing.Remind.Duration {
		return
	}
	e.St.StuckSig = sig
	resolution := "superseded"
	if sig == "" {
		resolution = "the team is no longer stuck"
	}
	e.closeMsgs(resolution, func(m *state.Message) bool { return m.Kind == state.MsgIdle })
	if len(why) == 0 {
		return
	}
	e.St.Notices["team-idle"] = e.Now()
	e.msg(state.MsgIdle, "supervisor", "", fmt.Sprintf(
		"%d open item(s) but no worker is running. Reasons:\n- %s\nUnblock the team (unhold/resume/spawn/answer), end a task nobody should redo (`sup close <task> \"why\"`), or escalate what truly needs a human.",
		active, strings.Join(why, "\n- ")), true)
}

func (e *Engine) adoptExternal(ctx context.Context, ext *state.Item, p tracker.PR) {
	id, ok := strings.CutPrefix(p.HeadRef, "sup/")
	if !ok {
		return
	}
	it := e.St.Items[id]
	if it == nil || !it.Active() || it.PR != 0 || it.Kind != state.KindIssue || it.Foreign != nil || e.St.OwnerWait[it.ID] {
		return
	}
	if e.St.OwnerWait[ext.ID] { // its owner is confirmed first, and no coder starts meanwhile
		e.adoptWait[it.ID] = p.Number
		return
	}
	if e.foreignPR(p, true) != "" {
		if e.codeLogin == "" && !p.CrossRepo {
			e.adoptWait[it.ID] = p.Number
		}
		return
	}
	if ext.Worker != "" && it.Worker != "" {
		if m := e.notice("adopt-ext-"+ext.ID, 0, state.MsgFYI, it.ID, fmt.Sprintf(
			"PR #%d (handled as %s) is on %s's branch %s, but both have a worker (%s, %s); not merging them. Release one (`sup release`).",
			p.Number, ext.ID, it.ID, p.HeadRef, ext.Worker, it.Worker), false); m != nil {
			m.Immediate = true
		}
		return
	}
	e.logf("%s: PR #%d was taken as external (%s); it is this issue's PR", it.ID, p.Number, ext.ID)
	it.PR = p.Number
	delete(e.St.Notices, "adopt-wait-"+it.ID)
	if coder := e.St.Agents[it.Worker]; coder != nil && coder.Ready && it.Phase == state.PhaseWorking {
		if rv := e.St.Agents[ext.Reviewer]; rv != nil {
			e.release(ctx, rv, "PR now belongs to "+it.ID)
		}
		e.handoff(ctx, coder, fmt.Sprintf("[supervisor] Open PR #%d (branch %s) is already the PR for %s. Do not open another one: "+
			"continue on that branch, make sure it fulfils the issue, push, then run `sup report pr --pr %d`.", p.Number, p.HeadRef, it.ID, p.Number))
	} else {
		it.Phase, it.Reviewer, it.Rounds, it.Tally, it.Findings = ext.Phase, ext.Reviewer, ext.Rounds, ext.Tally, ext.Findings
		it.ReviewSHA, it.ReviewMark, it.ReviewMarked, it.ReviewedSHA, it.ReviewedBy, it.RoundMoved, it.ScopeBase = ext.ReviewSHA, ext.ReviewMark, ext.ReviewMarked, ext.ReviewedSHA, ext.ReviewedBy, ext.RoundMoved, ext.ScopeBase
		if ext.Held {
			it.Held, it.HeldWhy = true, ext.HeldWhy
		}
		it.Worker = cmp.Or(it.Worker, ext.Worker)
		it.WorkerSessions = append(it.WorkerSessions, ext.WorkerSessions...)
		it.WorkerNames = append(it.WorkerNames, ext.WorkerNames...)
		it.ReviewerNames = append(it.ReviewerNames, ext.ReviewerNames...)
		for _, a := range e.St.Agents {
			if a.ItemID == ext.ID {
				a.ItemID = it.ID
			}
		}
	}
	delete(e.St.Items, ext.ID)
	e.msg(state.MsgFYI, "supervisor", it.ID, fmt.Sprintf("Open PR #%d, first handled as an external PR (%s), is %s's own PR (branch %s): linked to it.", p.Number, ext.ID, it.ID, p.HeadRef), false)
}
