package engine

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/shaun/supervisor/internal/state"
	"github.com/shaun/supervisor/internal/tracker"
)

// Report events.
const (
	EvPR       = "pr"
	EvPushed   = "pushed"
	EvFindings = "findings"
	EvMerged   = "merged"
	EvCleaned  = "cleaned"
	EvDone     = "done"
	EvProgress = "progress"
	EvFailed   = "failed"
	EvOptions  = "options" // design options posted; a human picks one (pick_direction)
)

func phases(ps ...string) map[string]bool {
	m := map[string]bool{}
	for _, p := range ps {
		m[p] = true
	}
	return m
}

// reviewerID names one reviewer context: the agent, the session it was
// started with, the CLI session herdr reports now and how often that
// changed. A restart under the same name starts from nothing; so does any
// session not seen before (a first sighting may already be a replacement).
func reviewerID(a *state.Agent) string {
	return fmt.Sprintf("%s#%s#%s#%d", a.Name, a.Session, a.SeenSession, a.Epoch)
}

var incrementalRe = regexp.MustCompile(`(?s)Re-review incrementally: .*?run a full review round instead\. `)

// forReviewer adapts a queued prompt to the reviewer it now goes to: an
// incremental re-review built for a context that has not finished that round
// (a new CLI session meanwhile) becomes a full one. Caller holds e.mu.
func (e *Engine) forReviewer(a *state.Agent, text string) string {
	it := e.St.Items[a.ItemID]
	if it == nil || it.Reviewer != a.Name || (it.ReviewedBy == reviewerID(a) && a.SeenSession != sessionUnknown) {
		return text
	}
	return incrementalRe.ReplaceAllString(text, reReviewText("", "", ""))
}

// eventPhases lists the item phases in which each workflow event is valid.
var eventPhases = map[string]map[string]bool{
	EvPR:       phases(state.PhaseWorking, state.PhaseFixing),
	EvPushed:   phases(state.PhaseFixing, state.PhaseReviewing, state.PhasePROpen),
	EvFindings: phases(state.PhaseReviewing),
	EvMerged:   phases(state.PhaseReviewing, state.PhaseFixing),
	EvDone:     phases(state.PhaseWorking),
	EvCleaned:  phases(state.PhaseCleanup),
	EvOptions:  phases(state.PhaseWorking),
}

var phaseHint = map[string]string{
	state.PhaseWorking:   "You are still implementing: open the PR and report `pr`.",
	state.PhasePROpen:    "Your PR is waiting for a reviewer; end your turn.",
	state.PhaseReviewing: "Your PR is under review; end your turn and wait.",
	state.PhaseFixing:    "Fix the review findings, push, then report `pushed`.",
	state.PhaseCleanup:   "The work is over: clean up and report `cleaned`." + leaveScratch,
	state.PhaseChoosing:  "A human is picking the design direction; end your turn.",
}

// leaveScratch goes with every request to clean up: told to remove its temp
// files, an agent otherwise empties $SUP_SCRATCH with an rm that stops for the
// human's confirmation, and the supervisor deletes that directory anyway.
const leaveScratch = " Leave `$SUP_SCRATCH` to the supervisor, which deletes it."

var ErrUnknownAgent = errors.New("unknown agent (is SUP_AGENT set? only supervisor-spawned workers can report)")

// Report handles `sup report` from a worker. The returned string is printed to the worker.
func (e *Engine) Report(ctx context.Context, agent, event string, pr int, text string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	a := e.St.Agents[agent]
	if a == nil {
		return "", ErrUnknownAgent
	}
	prevExp, prevNudges, prevReport, prevFailed := a.Expecting, a.Nudges, a.LastReport, a.Failed
	it := e.itemOf(a)
	prevTurn := ""
	if it != nil {
		prevTurn = it.AnswerTurn
	}
	out, err := e.report(ctx, a, agent, event, pr, text)
	if err != nil { // a rejected report changes nothing
		a.Expecting, a.Nudges, a.LastReport, a.Failed = prevExp, prevNudges, prevReport, prevFailed
		if it != nil {
			it.AnswerTurn = prevTurn
		}
		e.noteRefused(a, event, err)
	}
	return out, err
}

func (e *Engine) report(ctx context.Context, a *state.Agent, agent, event string, pr int, text string) (string, error) {
	now := e.Now()
	a.LastReport = now
	a.Nudges = 0
	expected := a.Expecting
	a.Expecting = false
	a.Failed = time.Time{}
	it := e.itemOf(a)
	e.logf("report %s %s pr=%d: %s", agent, event, pr, oneLine(text, 160))

	switch event {
	case EvProgress:
		if !expected {
			// nothing was asked of it (its PR waits for review, say): what it
			// says now is for someone to see, often something ready for the
			// human to look at, and it waits for the answer
			m := e.msg(state.MsgQuestion, agent, a.ItemID, fmt.Sprintf("%s (%s, %s), from which the supervisor expects nothing now, reports:\n%s\n\n"+
				"Bring it to whoever has to look at it or decide (the human: show them, or `sup escalate` this message), then pass on the answer with `sup answer`; "+
				"`sup ack` it if nothing is needed.", agent, a.Role, e.itemLabel(it), text), true)
			e.workerAsked(ctx, a, m)
			return fmt.Sprintf("the supervisor was not waiting for a report from you, so this went to the coordinator as question #%d. "+
				"End your turn now; the answer will arrive as a [supervisor] prompt.", m.ID), nil
		}
		a.Expecting = true
		a.LastPrompt = now // treat progress as activity
		return "progress logged; nobody is told. If someone has to look at or confirm something before you go on, use `sup ask` instead. Otherwise continue.", nil

	case EvFailed:
		if it != nil && it.Retro && it.Worker == agent {
			e.msg(state.MsgFYI, agent, it.ID, fmt.Sprintf("The retro could not finish; what it read waits for the next one:\n%s", text), false)
			e.endRetro(ctx, it, "retro failed")
			return "noted; you are being released, and the next retro tries again", nil
		}
		a.Failed = now
		e.msg(state.MsgFailed, agent, a.ItemID, fmt.Sprintf("%s (%s, %s) reports it cannot continue:\n%s", agent, a.Role, e.itemLabel(it), text), true)
		e.noteFact(it, a.Role, state.FactGaveUp, text)
		return "reported to coordinator; end your turn and wait for instructions", nil
	}

	if it == nil {
		e.msgNow(agent, "", fmt.Sprintf("%s reported %q: %s", agent, event, text))
		return "noted", nil
	}
	if e.offlineLocked() && trackerBound(event, it) && (event != EvCleaned || e.claimer() != nil) {
		a.Expecting = true
		return "", later(fmt.Errorf("the supervisor is offline (this machine left the network), so `%s` cannot be checked against the tracker now. "+
			"Keep your report; when the network is back you are told to continue, then report again", event))
	}
	if e.St.OwnerWait[it.ID] && workflowEvent(event) {
		// another supervisor may have taken the item over while this one was
		// offline: nothing it reports moves the item until that is settled
		a.Expecting = true
		return "", later(fmt.Errorf("who owns %s is still being confirmed since the network came back, so `%s` is not accepted yet. "+
			"Keep your report and send it again in a few minutes", it.ID, event))
	}
	// each workflow event may only come from the agent holding that slot
	switch event {
	case EvFindings, EvMerged:
		if it.Reviewer != agent {
			a.Expecting = true
			return "", fmt.Errorf("%q is a reviewer event, and you are not the reviewer of %s (use `sup report failed` or `sup ask` instead)", event, it.ID)
		}
		if a.Session == "" || contains(it.WorkerSessions, a.Session) {
			return "", fmt.Errorf("review rejected: reviewer session %q is not distinct from the implementer session(s) of %s", a.Session, it.ID)
		}
	case EvPR, EvPushed, EvCleaned, EvOptions:
		if it.Worker != agent {
			a.Expecting = true
			return "", fmt.Errorf("%q is a worker event, and you are not the worker of %s", event, it.ID)
		}
	}
	if event == EvPR && pr > 0 && pr == it.PR && !eventPhases[EvPR][it.Phase] {
		// the same PR again: a message about it can cross the first report
		// (adopted while the worker reported it), and repeating is no mistake
		return fmt.Sprintf("PR #%d is already registered for %s. %s", pr, it.ID, phaseHint[it.Phase]), nil
	}
	if allowed, ok := eventPhases[event]; ok && !allowed[it.Phase] {
		a.Expecting = true
		return "", fmt.Errorf("event %q does not fit %s's current phase %q. %s", event, it.ID, it.Phase, phaseHint[it.Phase])
	}
	if err := e.unhandledRecord(agent, it, event); err != nil {
		a.Expecting = true
		return "", err
	}
	if event == EvPR && it.PR > 0 && pr != it.PR && e.Tracker.Name() != "none" {
		p, err := e.Tracker.GetPR(ctx, it.PR)
		switch {
		case err != nil:
			// it may well be open: replacing it would orphan its review
			a.Expecting = true
			return "", later(fmt.Errorf("%s has PR #%d, which could not be checked (%v); it may still be open. Try again shortly; "+
				"if #%d is open, push to its branch and report `pushed` instead; if the check keeps failing, `sup ask` the coordinator", it.ID, it.PR, err, it.PR))
		case p.State == "open":
			a.Expecting = true
			return "", fmt.Errorf("%s already has open PR #%d; push to its branch and report `pushed` instead", it.ID, it.PR)
		}
	}

	if it.AnswerTurn == agent {
		it.AnswerTurn = "" // it acted on the answer: what it reports now moves the PR on
	}
	switch event {
	case EvPR:
		if pr <= 0 {
			a.Expecting = true
			return "", fmt.Errorf("the PR number is missing: run `sup report pr --pr <number> -m \"...\"`")
		}
		// one PR closes one item: merging it must not close a second issue
		for _, o := range e.St.Items {
			if o != it && o.Active() && o.PR == pr {
				a.Expecting = true
				return "", fmt.Errorf("PR #%d is already registered for %s. Open your own PR from branch %s", pr, o.ID, a.Branch)
			}
		}
		p, err := e.Tracker.GetPR(ctx, pr)
		if err != nil && e.Tracker.Name() != "none" {
			a.Expecting = true
			return "", fmt.Errorf("could not find PR #%d on %s: %v", pr, e.Tracker.Name(), err)
		}
		if err == nil && p.State != "open" {
			a.Expecting = true
			return "", fmt.Errorf("PR #%d is %s, not open", pr, p.State)
		}
		if err == nil {
			if why := e.foreignPR(p, false); why != "" {
				a.Expecting = true
				return "", fmt.Errorf("%s; register only the PR you opened from this repository's sup/%s branch", why, it.ID)
			}
			// the PR must carry this item's work: its head is the worker's branch
			if p.HeadRef != "" && a.Branch != "" && p.HeadRef != a.Branch {
				a.Expecting = true
				return "", fmt.Errorf("PR #%d is from branch %s, but your work for %s is on branch %s. Open the PR from %s and register that one", pr, p.HeadRef, it.ID, a.Branch, a.Branch)
			}
			// ... and merges where the work belongs, where the repository
			// chose branches (a base branch nobody set may be a guess)
			if base := e.baseOf(it); p.BaseRef != "" && p.BaseRef != base && (it.Base != "" || len(e.bases()) > 0) {
				a.Expecting = true
				return "", fmt.Errorf("PR #%d merges into %s, but the work for %s belongs on %s. Change its base (`%s edit %d --base %s`), then report again", pr, p.BaseRef, it.ID, base, e.Tracker.PRCmd(), pr, base)
			}
		}
		it.PR = pr
		if it.Title == "" && err == nil {
			it.Title = p.Title
		}
		it.Summary = text
		it.Phase = state.PhasePROpen
		it.Updated = now
		// the PR is claimed (assigned) by its reviewer, before the review starts
		e.msg(state.MsgFYI, agent, it.ID, fmt.Sprintf("PR #%d opened for %s: %s", pr, e.itemLabel(it), oneLine(text, 400)), false)
		if err == nil && e.mergeCheck(ctx, it, p, p.HeadSHA) {
			// registered (so it is not adopted again), but not reviewed until it merges
			it.ConflictTold = it.ConflictSeen
			it.Phase, it.Findings, it.Tally = state.PhaseFixing, "", ""
			a.Expecting, a.LastPrompt = true, now // it goes on working: nudged if it stops
			return fmt.Sprintf("PR #%d registered, but it does not merge yet. %s", pr, e.conflictText(it, true)), nil
		}
		if e.directionMissing(it) && it.Reviewer == "" {
			e.awaitPick(ctx, it, fmt.Sprintf("PR #%d was opened before anyone picked a direction. Its before/after screenshots are the option: "+
				"pick it as it is, or ask for changes with --again.", pr))
			return fmt.Sprintf("PR #%d registered. A human picks the design direction before it is reviewed, so you are being released.", pr), nil
		}
		return fmt.Sprintf("PR #%d registered; %s. End your turn and wait.", pr, e.awaitReview(it)), nil

	case EvPushed:
		if it.PR <= 0 {
			a.Expecting = true
			return "", fmt.Errorf("%s has no registered PR yet: open one and report `pr`", it.ID)
		}
		if pr > 0 && pr != it.PR {
			a.Expecting = true
			return "", fmt.Errorf("PR #%d is not the PR of %s (that is #%d). Push to #%d's branch and report `pushed --pr %d`", pr, it.ID, it.PR, it.PR, it.PR)
		}
		head := ""
		var pushed tracker.PR
		if e.Tracker.Name() != "none" {
			p, err := e.Tracker.GetPR(ctx, it.PR)
			pushed = p
			if err != nil {
				a.Expecting = true
				return "", later(fmt.Errorf("could not verify PR #%d: %v. Try again shortly", it.PR, err))
			}
			if p.State != "open" {
				a.Expecting = true
				return "", fmt.Errorf("PR #%d is %s, not open", it.PR, p.State)
			}
			if p.HeadSHA != "" && p.HeadSHA == it.ReviewSHA {
				a.Expecting = true
				return "", fmt.Errorf("PR #%d still has head %s, the commit already reviewed: nothing new was pushed. Push your fixes to %s first, then report `pushed`", it.PR, short(p.HeadSHA), p.HeadRef)
			}
			head = p.HeadSHA
		}
		chk := *it // a rejected report changes nothing
		if e.mergeCheck(ctx, &chk, pushed, head) {
			a.Expecting = true
			return "", fmt.Errorf("PR #%d at %s does not merge into %s: these files conflict: %s. Not sent to review. %s",
				it.PR, short(head), e.baseRefOf(it), strings.Join(chk.Conflicts, ", "), e.conflictText(&chk, true))
		}
		it.ConflictSeen, it.Conflicts = chk.ConflictSeen, chk.Conflicts
		it.ConflictTold = "" // a new head: an earlier send-back is over (the scan tells again if needed)
		// a human looks again first (a review begun before pick_direction applied runs on)
		if e.directionMissing(it) && it.Reviewer == "" {
			e.awaitPick(ctx, it, fmt.Sprintf("PR #%d was pushed again:\n%s\nLook at its before/after again: "+
				"pick it, or ask for changes with --again.", it.PR, clip(text, 2000)))
			return "noted. The human looks at it again before it is reviewed, so you are being released.", nil
		}
		// a push while a round is open (its prompt may not even be out yet)
		// moves that round's target: the reviewer may cover only part of it
		it.RoundMoved = it.Phase == state.PhaseReviewing
		it.Phase = state.PhaseReviewing
		it.Updated = now
		// a new round: the coder's replies are in, so this round's findings are
		// newer, and this round reviews (and may merge) exactly the pushed head
		it.ReviewMark, it.ReviewMarked = e.inlineMark(ctx, it.PR), true
		// the incremental base is what a finished round of this same reviewer
		// covered, never a commit only announced to it, nor one a predecessor
		// reviewed (a replacement reviews in full)
		prev := ""
		if rv := e.St.Agents[it.Reviewer]; rv != nil {
			// its session as of now, not as of the last poll: a restart in
			// between must not inherit the old context's base
			ha, herr := e.Herdr.AgentGet(ctx, rv.Name)
			if herr == nil {
				e.noteSession(rv, ha)
			}
			// unknown now (herdr did not answer, or no longer reports the
			// session it did): it may be a new context, so the round is a
			// full one
			if herr == nil && rv.SeenSession != sessionUnknown && it.ReviewedBy != "" && it.ReviewedBy == reviewerID(rv) {
				prev = it.ReviewedSHA
			}
		}
		it.ReviewSHA = head
		if m := e.reviewQuestion(it); m != nil {
			e.stopReview(ctx, it, m) // the answer may change what it would re-review
		}
		if rv := e.St.Agents[it.Reviewer]; rv != nil && rv.Ready {
			base := scopeBase(it, head)
			it.ScopeBase = base
			note := e.handoff(ctx, rv, fmt.Sprintf("[supervisor] The coder pushed fixes to PR #%d (round %d):\n%s\n\n%s%s%s"+
				"Then report `findings` or merge and report `merged`.", it.PR, it.Rounds, text, reviewCommitText(it.PR, head), reReviewText(prev, head, e.baseRefOf(it)), scopeText(base, head)))
			return "fixes forwarded to the reviewer" + note + ". End your turn and wait.", nil
		}
		it.Phase = state.PhasePROpen
		it.ScopeBase = "" // the reviewer's spawn sets what its prompt says
		return "noted; " + e.awaitReview(it) + ". End your turn and wait.", nil

	case EvFindings:
		tally, err := Tally(text)
		if err != nil {
			a.Expecting = true
			if _, out := SplitScope(text); out != "" && strings.Contains(err.Error(), "no finding has a severity") {
				return "", fmt.Errorf("every finding is out of scope. With no in-scope finding left, merge the PR and report `merged` (keep the Out of scope list), or label the in-scope findings")
			}
			return "", err
		}
		refs, err := e.followUps(ctx, it, text)
		if err != nil {
			a.Expecting = true
			return "", err
		}
		if err := e.inlineCheck(ctx, it, text); err != nil {
			a.Expecting = true
			return "", err
		}
		e.noteFollowUps(agent, it, refs, text)
		if !it.RoundMoved {
			it.ReviewedSHA, it.ReviewedBy = it.ReviewSHA, reviewerID(a) // this round covered exactly that commit
		} // else: unknown how far it got; the base stays the last known one
		it.RoundMoved = false
		it.Rounds++
		it.Findings, it.Tally = text, tally
		it.Updated = now
		it.Phase = state.PhaseFixing
		if strings.Contains(tally, "P0") || strings.Contains(tally, "P1") {
			e.noteFact(it, workerRole(it), state.FactFindings, fmt.Sprintf("review round %d on PR #%d (%s):\n%s", it.Rounds, it.PR, tally, text))
		}
		if it.Rounds == 3 {
			e.noteFact(it, workerRole(it), state.FactLongReview, fmt.Sprintf("PR #%d is in its third review round; the latest findings (%s):\n%s", it.PR, tally, text))
		}
		if max := e.Cfg.Limits.MaxReviewRounds; max > 0 && it.Rounds > max {
			it.Held, it.HeldWhy = true, fmt.Sprintf("review loop: %d rounds", it.Rounds)
			e.msg(state.MsgLoop, agent, it.ID, fmt.Sprintf(
				"PR #%d has gone through %d review rounds without converging (limit %d). Latest findings (%s):\n%s\n\n"+
					"Rule on them: forward the findings you agree with to the coder via `sup tell %s \"...\"`, or tell the reviewer to merge and file follow-up issues (`sup tell %s \"...\"`). Then `sup unhold %s`.",
				it.PR, it.Rounds, max, tally, text, it.Worker, agent, it.ID), true)
			return "findings recorded; the coordinator will rule on this loop. End your turn and wait.", nil
		}
		conflict := ""
		if conflictFor(it, it.ReviewSHA) {
			// found while the round ran: it goes back with the findings
			it.ConflictTold = it.ConflictSeen
			conflict = "\n\nAlso: the base branch moved during the review. " + e.conflictText(it, false)
		}
		if cd := e.St.Agents[it.Worker]; cd != nil && cd.Ready {
			note := e.handoff(ctx, cd, fmt.Sprintf("[supervisor] Review round %d on PR #%d found issues to fix (%s):\n\n%s%s\n\n"+
				"Fix all of them (or rebut one in a PR comment with reasons), run the tests, push to the same branch, then run "+
				"`sup report pushed --pr %d -m \"<what changed>\"`.", it.Rounds, it.PR, tally, text, conflict, it.PR))
			e.msg(state.MsgFYI, agent, it.ID, fmt.Sprintf("Review round %d on PR #%d: %s, sent back to %s%s.", it.Rounds, it.PR, tally, it.Worker, note), false)
			return fmt.Sprintf("findings recorded (%s) and forwarded to %s%s. End your turn and wait for the re-review request.", tally, it.Worker, note), nil
		}
		e.Kick() // no coder (external PR or died): ensureWorkers spawns one
		return fmt.Sprintf("findings recorded (%s); a coder will be assigned. End your turn and wait.", tally), nil

	case EvMerged:
		// Only the item's own PR counts: --pr is an optional cross-check, never
		// an override (merging some other PR must not close this issue).
		prn := it.PR
		if pr > 0 && prn > 0 && pr != prn {
			a.Expecting = true
			return "", fmt.Errorf("PR #%d is not the PR of %s (that is #%d). Merge #%d and report `merged`", pr, it.ID, prn, prn)
		}
		if prn <= 0 {
			a.Expecting = true
			return "", fmt.Errorf("%s has no registered PR; nothing to verify as merged", it.ID)
		}
		unreviewed := ""
		var mergedPR tracker.PR
		if e.Tracker.Name() != "none" {
			p, err := e.Tracker.GetPR(ctx, prn)
			mergedPR = p
			if err != nil {
				a.Expecting = true
				return "", later(fmt.Errorf("could not verify PR #%d: %v", prn, err))
			}
			if p.State != "merged" {
				a.Expecting = true
				return "", fmt.Errorf("PR #%d is %q, not merged. Merge it first (or report findings)", prn, p.State)
			}
			if it.ReviewSHA != "" && p.HeadSHA != "" && p.HeadSHA != it.ReviewSHA {
				unreviewed = fmt.Sprintf("PR #%d was merged at head %s, but this review round covered %s: the commits %s..%s went in unreviewed. "+
					"Review them (`git log -p %s..%s`) and fix forward or revert.", prn, short(p.HeadSHA), short(it.ReviewSHA),
					short(it.ReviewSHA), short(p.HeadSHA), it.ReviewSHA, p.HeadSHA)
			}
		}
		refs, err := e.followUps(ctx, it, text)
		if err != nil {
			a.Expecting = true
			return "", err
		}
		e.noteFollowUps(agent, it, refs, text)
		if unreviewed != "" {
			// the merge already happened; it cannot be refused, only flagged
			e.msg(state.MsgFailed, agent, it.ID, unreviewed, true)
			e.noteFact(it, a.Role, state.FactUnreviewed, unreviewed)
		}
		closeNote := e.closeIssue(ctx, it, fmt.Sprintf("Resolved by PR #%d (closed by supervisor).", prn))
		e.baseSyncDue = true // the next reconcile brings the local base branch up to date
		e.conflictDue = true // and checks the other open PRs against it
		it.Merged, it.MergedSHA = true, mergedPR.HeadSHA
		e.deleteMergedBranch(mergedPR)
		it.Summary = text
		it.Updated = now
		it.Phase = state.PhaseCleanup
		e.msg(state.MsgFYI, agent, it.ID, fmt.Sprintf("PR #%d merged after %d review round(s).%s %s", prn, it.Rounds, closeNote, oneLine(text, 300)), false)
		e.release(ctx, a, "merged")
		it.Reviewer = ""
		if cd := e.St.Agents[it.Worker]; cd != nil && cd.Ready {
			note := e.cleanupHandoff(ctx, cd, fmt.Sprintf("[supervisor] PR #%d was merged. Clean up every resource you created "+
				"for this work (containers, databases, servers, temp data, test accounts)."+leaveScratch+" Then run `sup report cleaned -m \"<what you removed>\"`.", prn))
			return "merge verified" + closeNote + note + ". You are being released.", nil
		}
		if it.WorkerParked {
			return "merge verified" + closeNote + ". The coder parked for capacity is respawned to clean up. You are being released.", nil
		}
		e.finish(ctx, it)
		return "merge verified" + closeNote + ". You are being released.", nil

	case EvCleaned:
		if it.Phase != state.PhaseCleanup {
			a.Expecting = true
			return "noted, but your item is not in cleanup. Continue your current step.", nil
		}
		e.release(ctx, a, "cleaned")
		it.Worker = ""
		e.finish(ctx, it)
		return "cleanup recorded. You are being released.", nil

	case EvOptions:
		if !e.directionMissing(it) {
			a.Expecting = true
			if it.Direction != "" {
				return "", fmt.Errorf("the direction for %s is set: %s. Build it, open the PR and report `pr`", it.ID, it.Direction)
			}
			return "", fmt.Errorf("%s does not wait for a design direction: build it, open the PR and report `pr`", it.ID)
		}
		it.Summary, it.OptionsAt = text, len(it.WorkerSessions)
		e.awaitPick(ctx, it, "the options are on the issue:\n"+clip(text, 2000))
		return "options recorded; a human picks one. You are being released.", nil

	case EvDone:
		if it.Kind == state.KindIssue && e.prFlow(a.Role) && e.Tracker.Name() != "none" {
			a.Expecting = true
			return "", fmt.Errorf("a %s ships an issue through a PR: open it and report `pr`, then go through review and cleanup. "+
				"If the issue needs no change, say why with `sup ask` and let the coordinator decide", a.Role)
		}
		if it.Retro {
			if err := e.retroDone(ctx, a, it); err != nil {
				a.Expecting = true
				return "", err
			}
			it.Summary, it.Updated = text, now
			e.release(ctx, a, "done")
			it.Worker = ""
			e.finish(ctx, it)
			return "proposals recorded; the human decides on them. You are being released.", nil
		}
		if it.QATarget != "" {
			if err := e.qaDone(ctx, a, it, text); err != nil {
				a.Expecting = true
				return "", err
			}
		}
		it.Summary = text
		it.Updated = now
		note := ""
		if !it.KeepAgent {
			note = e.closeIssue(ctx, it, "Completed by "+agent+" (closed by supervisor):\n\n"+text)
		}
		if it.QATarget == "" { // qaDone told the coordinator
			// a result someone is waiting for (ad-hoc research, a non-PR role): not batched
			e.msgNow(agent, it.ID, fmt.Sprintf("%s finished %s:\n%s%s", agent, e.itemLabel(it), clip(text, 3000), note))
		}
		if it.KeepAgent {
			return "result forwarded to the coordinator. Stay available for follow-ups.", nil
		}
		e.release(ctx, a, "done")
		it.Worker = ""
		e.finish(ctx, it)
		return "result forwarded to the coordinator. You are being released.", nil
	}
	a.Expecting = true
	return "", fmt.Errorf("unknown event %q (want pr|pushed|findings|merged|cleaned|done|options|progress|failed)", event)
}

// awaitReview puts a PR that waits for a reviewer to whoever starts one:
// dispatch (needs), or with auto_review off the coordinator. It returns what
// the worker is told.
func (e *Engine) awaitReview(it *state.Item) string {
	auto := e.Cfg.Policy.AutoReview || it.Priority
	if why := e.reviewWait(it); why != "" {
		it.ReviewAskDue = !auto
		return "it is not reviewed yet: " + why
	}
	if auto {
		e.Kick()
		return "a reviewer will be assigned"
	}
	e.askReview(it)
	return "the coordinator decides when it is reviewed (auto_review is off)"
}

// askReview asks the coordinator to start a reviewer (auto_review is off).
func (e *Engine) askReview(it *state.Item) {
	e.msg(state.MsgQuestion, "supervisor", it.ID, fmt.Sprintf("PR #%d is ready for review. Start a reviewer with `sup spawn reviewer --pr %d` (auto_review is off).", it.PR, it.PR), true)
}

func (e *Engine) finish(ctx context.Context, it *state.Item) {
	if e.sweepLeftovers(ctx, it) {
		return
	}
	note := "Work finished."
	if it.PR > 0 {
		note = fmt.Sprintf("Work finished: PR #%d.", it.PR)
	}
	if it.Foreign == nil {
		e.releaseIssueClaim(ctx, it, note)
	}
	it.Phase = state.PhaseDone
	it.WorkerParked = false
	if it.KeptWorktree != "" {
		// a checkout kept for a successor that never came: it goes now, but
		// only if that loses nothing (see Leftover.Careful)
		inUse := false
		for _, a := range e.St.Agents {
			inUse = inUse || a.Worktree == it.KeptWorktree
		}
		if !inUse {
			e.removeAsync(state.Leftover{Agent: it.ID, Worktree: it.KeptWorktree, Branch: it.KeptBranch, MergedSHA: it.MergedSHA, Careful: true, Since: e.Now()})
		}
		it.KeptWorktree, it.KeptBranch = "", ""
	}
	it.Closed = e.Now()
	it.Updated = it.Closed
	if rv := e.St.Agents[it.Reviewer]; rv != nil {
		e.release(ctx, rv, "item done")
	}
	it.Reviewer = ""
	e.settleRecords(it)
	if !e.draining {
		done := *it
		e.wg.Add(1) // under the lock that checked draining
		go func() {
			defer e.wg.Done()
			e.settleShots(context.WithoutCancel(ctx), done)
		}()
	}
	e.logf("item %s done", it.ID)
	e.Kick()
}

// release closes a worker's pane and removes its worktree.
func (e *Engine) release(ctx context.Context, a *state.Agent, why string) {
	if a == nil {
		return
	}
	e.logf("release %s (%s)", a.Name, why)
	a.Releasing = true
	// keep a branch worktree while its item still needs work: a replacement reuses it
	keep := false
	if it := e.itemOf(a); it != nil && it.Active() && it.Phase != state.PhaseCleanup && a.Branch != "" {
		keep = true
	}
	e.closePane(ctx, a.Name, a.PaneID, a.Terminal)
	if it := e.itemOf(a); it != nil {
		if it.Worker == a.Name {
			workerLeft(it)
		}
		if it.Reviewer == a.Name {
			it.Reviewer = ""
		}
	}
	e.forgetAgent(a, !keep)
}

// Ask handles `sup ask` from a worker.
func (e *Engine) Ask(ctx context.Context, agent, text string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	a := e.St.Agents[agent]
	if a == nil {
		return "", ErrUnknownAgent
	}
	a.Expecting = false
	a.Nudges = 0
	m := e.msg(state.MsgQuestion, agent, a.ItemID, text, true)
	e.workerAsked(ctx, a, m)
	return fmt.Sprintf("question #%d sent to the coordinator. End your turn now; the answer will arrive as a [supervisor] prompt.", m.ID), nil
}

// Answer forwards the coordinator's answer to the asking worker.
func (e *Engine) Answer(ctx context.Context, id int, text string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	m := e.St.Message(id)
	if m == nil {
		return "", fmt.Errorf("no message #%d", id)
	}
	if err := humansOnly(m); err != nil {
		return "", err
	}
	a := e.St.Agents[m.From]
	if a == nil {
		m.Closed, m.Resolution = e.Now(), "answered (no live agent): "+text
		e.questionClosed(m)
		if it := e.St.Items[m.ItemID]; it != nil && it.Held && (m.Kind == state.MsgDied || m.Kind == state.MsgFailed) {
			return fmt.Sprintf("message #%d closed. Item %s is held; use `sup unhold %s` to get a fresh worker.", id, it.ID, it.ID), nil
		}
		return fmt.Sprintf("message #%d closed (sender %q is not a live worker)", id, m.From), nil
	}
	if a.Status == "blocked" {
		return "", fmt.Errorf("%s is blocked in a dialog. Answer it with `sup keys %s <keys>` (see `sup read %s`)", a.Name, a.Name, a.Name)
	}
	it := e.St.Items[m.ItemID]
	turn := m.HoldsReview && it != nil && it.Active() && reviewable(it) && it.Worker == a.Name
	next := "Continue your work."
	if turn {
		next = fmt.Sprintf("If it changes PR #%d, make the changes, push them and run `sup report pushed --pr %d -m \"...\"`. "+
			"Otherwise just end your turn: the PR is reviewed then.", it.PR, it.PR)
	}
	if err := e.prompt(ctx, a, fmt.Sprintf("[supervisor] Coordinator's answer to your question #%d:\n%s\n\n%s", id, text, next)); err != nil {
		return "", err
	}
	a.Failed = time.Time{}
	if turn {
		it.AnswerTurn = a.Name
	}
	m.Closed, m.Resolution = e.Now(), text
	e.questionClosed(m)
	return fmt.Sprintf("answer delivered to %s", a.Name), nil
}

// Tell sends an ad-hoc instruction to a worker.
func (e *Engine) Tell(ctx context.Context, agent, text string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	a := e.St.Agents[agent]
	if a == nil {
		return "", fmt.Errorf("no worker %q", agent)
	}
	if err := e.prompt(ctx, a, "[supervisor] Message from the coordinator:\n"+text); err != nil {
		return "", err
	}
	a.Failed = time.Time{}
	e.closeMsgsFrom(agent, "coordinator told: "+oneLine(text, 120))
	return "delivered to " + agent, nil
}

func (e *Engine) closeMsgsFrom(agent, why string) {
	for _, m := range e.St.OpenMessages() {
		if m.From == agent && m.NeedsReply && m.Kind != state.MsgQuestion {
			m.Closed, m.Resolution = e.Now(), why
		}
	}
}

// Keys presses keys in a worker's (blocked) UI.
func (e *Engine) Keys(ctx context.Context, agent string, keys []string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	a := e.St.Agents[agent]
	if a == nil {
		return "", fmt.Errorf("no worker %q", agent)
	}
	if err := e.Herdr.AgentSendKeys(ctx, a.Name, keys); err != nil {
		return "", err
	}
	a.BlockedSeq = 0
	a.Expecting = true
	a.LastPrompt = e.Now()
	for _, m := range e.St.OpenMessages() {
		if m.From == agent && m.Kind == state.MsgBlocked {
			m.Closed, m.Resolution = e.Now(), "keys: "+strings.Join(keys, " ")
		}
	}
	return "keys sent to " + agent, nil
}

// Read returns the tail of a worker's (or the coordinator's) screen.
func (e *Engine) Read(ctx context.Context, agent string, lines int) (string, error) {
	e.mu.Lock()
	pane, ok := "", false
	if a := e.St.Agents[agent]; a != nil {
		pane, ok = a.PaneID, true // copied under the lock: Poll may move it
	}
	e.mu.Unlock()
	if !ok {
		return "", fmt.Errorf("no worker %q", agent)
	}
	if lines <= 0 {
		lines = 80
	}
	return e.Herdr.PaneRead(ctx, pane, lines)
}

// SpawnReq is a coordinator request to start a worker.
type SpawnReq struct {
	Role  string `json:"role"`
	Issue string `json:"issue,omitempty"`
	PR    int    `json:"pr,omitempty"`
	Task  string `json:"task,omitempty"`
	Keep  bool   `json:"keep,omitempty"`
	// QA: an acceptance target, "all" or "milestone:<title>" (`--all`, `--milestone`)
	QA string `json:"qa,omitempty"`
}

// Spawn registers coordinator-requested work; the reconcile loop starts the worker.
func (e *Engine) Spawn(ctx context.Context, r SpawnReq) (string, error) {
	if _, ok := e.Roles[r.Role]; !ok || r.Role == "coordinator" {
		return "", fmt.Errorf("unknown role %q", r.Role)
	}
	if r.Role == retroRole {
		return "", errRetroOwn
	}
	var issue tracker.Issue
	issueKnown := false
	if r.Issue != "" {
		if is, err := e.Tracker.GetIssue(ctx, r.Issue); err == nil {
			issue, issueKnown = is, true
		}
	}
	var prTitle, prURL, prBase string
	if r.PR > 0 {
		if p, err := e.Tracker.GetPR(ctx, r.PR); err == nil {
			prTitle, prURL, prBase = p.Title, p.URL, p.BaseRef
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	defer e.Kick()
	now := e.Now()
	switch {
	case r.QA != "":
		if ms, ok := qaMilestone(r.QA); (!ok && r.QA != qaAll) || (ok && strings.TrimSpace(ms) == "") {
			return "", fmt.Errorf("acceptance target %q: want --all or --milestone <title>", r.QA)
		}
		if r.Issue != "" || r.PR > 0 {
			return "", fmt.Errorf("--all / --milestone go without --issue or --pr")
		}
		if e.prFlow(r.Role) {
			return "", fmt.Errorf("a %s ships changes through a PR; acceptance needs a role that checks without changing the repository, such as qa", r.Role)
		}
		if cur := e.qaActive(r.QA); cur != nil {
			if cur.Phase == state.PhaseQueued && cur.Worker == "" && (cur.Held || !cur.Priority) {
				// an automatic round waiting (round cap): start it now
				cur.Held, cur.HeldWhy, cur.Priority, cur.Role, cur.Updated = false, "", true, r.Role, now
				if strings.TrimSpace(r.Task) != "" {
					cur.Task += "\nExtra instructions from the coordinator: " + strings.TrimSpace(r.Task)
				}
				return fmt.Sprintf("%s: the waiting acceptance of %s starts now (round %d)", cur.ID, qaLabel(r.QA), cur.QARound), nil
			}
			return "", fmt.Errorf("acceptance of %s is already %s (%s)", qaLabel(r.QA), cur.Phase, cur.ID)
		}
		it := e.newQA(r.QA, r.Task, true)
		it.Role = r.Role
		return fmt.Sprintf("%s queued: acceptance of %s by a %s (round %d)", it.ID, qaLabel(r.QA), r.Role, it.QARound), nil
	case r.Issue != "":
		id := "issue-" + r.Issue
		it := e.St.Items[id]
		if it != nil && it.Active() && (it.Worker != "" || it.Reviewer != "") {
			return "", fmt.Errorf("%s already has workers (%s %s); use sup tell/release", id, it.Worker, it.Reviewer)
		}
		if it != nil && it.Active() && it.Phase == state.PhaseChoosing {
			return "", errWaitsForPick(it)
		}
		if it != nil && it.Active() && r.Role == "reviewer" && nextRole(it) == "reviewer" {
			if why := e.reviewWait(it); why != "" {
				return "", errReviewWaits(it, why)
			}
		}
		if it != nil && it.Active() && it.Phase != state.PhaseQueued {
			// under way (a PR, fixes, cleanup): its next step stays what it
			// is; the request only lets it go on now, and only with the role
			// that step needs
			next := nextRole(it)
			if r.Role != next {
				return "", fmt.Errorf("%s is %s: its next step needs a %s, not a %s; use `sup spawn %s --issue %s`, or release and re-queue it",
					id, it.Phase, next, r.Role, next, r.Issue)
			}
			note := ""
			switch {
			case r.Task != "" && it.Phase == state.PhaseFixing:
				it.Findings = r.Task
			case r.Task != "":
				note += fmt.Sprintf(" -m was not used: a %s step takes no new task text (use `sup tell` once it runs).", it.Phase)
			}
			if r.Keep {
				it.KeepAgent = true
			}
			it.Held, it.HeldWhy, it.Priority, it.Updated = false, "", true, now
			return fmt.Sprintf("%s (%s) goes on with a %s.%s", id, it.Phase, next, note), nil
		}
		if it == nil || !it.Active() {
			it = &state.Item{ID: id, Kind: state.KindIssue, Key: r.Issue, Created: now}
			e.St.Items[id] = it
		}
		if issueKnown { // a failed lookup keeps what is known
			it.Title, it.URL = issue.Title, issue.URL
			e.applyBase(it, issue)
		}
		it.Role, it.RoleChosen, it.Task, it.KeepAgent = r.Role, true, r.Task, r.Keep
		it.Phase, it.Held, it.HeldWhy, it.Updated = state.PhaseQueued, false, "", now
		it.Priority = true
		return fmt.Sprintf("%s queued for a %s (starts when capacity allows)", id, r.Role), nil

	case r.PR > 0:
		// existing item tracking this PR?
		for _, it := range e.St.Items {
			if it.PR == r.PR && it.Active() {
				if it.Phase == state.PhaseChoosing {
					return "", errWaitsForPick(it)
				}
				if why := e.reviewWait(it); why != "" && r.Role == "reviewer" {
					return "", errReviewWaits(it, why)
				}
				// validate first: a refused request must not unhold the item
				if r.Role == "reviewer" && it.Reviewer != "" {
					return "", fmt.Errorf("PR #%d already has reviewer %s", r.PR, it.Reviewer)
				}
				if r.Role != "reviewer" && it.Worker != "" {
					return "", fmt.Errorf("PR #%d already has worker %s", r.PR, it.Worker)
				}
				// an explicit request: dispatch even when auto_review/auto_dispatch is off
				it.Held, it.HeldWhy, it.Priority = false, "", true
				if r.Role == "reviewer" {
					it.Phase = state.PhasePROpen
				} else {
					it.Phase = state.PhaseFixing
					if r.Task != "" {
						it.Findings = r.Task
					}
				}
				it.Updated = now
				return fmt.Sprintf("%s: %s requested for PR #%d", it.ID, r.Role, r.PR), nil
			}
		}
		id := "pr-" + strconv.Itoa(r.PR)
		it := &state.Item{ID: id, Kind: state.KindPR, Key: strconv.Itoa(r.PR), PR: r.PR, Title: prTitle, URL: prURL, Base: e.ownBase(prBase),
			Role: "coder", Created: now, Updated: now, Task: r.Task, Priority: true}
		if r.Role == "reviewer" {
			it.Phase = state.PhasePROpen
		} else {
			it.Phase, it.Findings = state.PhaseFixing, r.Task
		}
		e.St.Items[id] = it
		return fmt.Sprintf("%s: %s requested for PR #%d", id, r.Role, r.PR), nil

	default:
		if strings.TrimSpace(r.Task) == "" {
			return "", fmt.Errorf("need --issue, --pr, or -m \"task\"")
		}
		key := strconv.Itoa(e.St.NextTask)
		e.St.NextTask++
		id := "task-" + key
		e.St.Items[id] = &state.Item{ID: id, Kind: state.KindTask, Key: key, Role: r.Role, Task: r.Task, KeepAgent: r.Keep,
			Phase: state.PhaseQueued, Created: now, Updated: now, Priority: true}
		return fmt.Sprintf("%s queued for a %s", id, r.Role), nil
	}
}

// nextRole: the role an item under way needs next.
func nextRole(it *state.Item) string {
	switch it.Phase {
	case state.PhasePROpen, state.PhaseReviewing:
		return "reviewer"
	}
	if it.Role != "" && it.Kind != state.KindPR {
		return it.Role
	}
	return "coder"
}

// Assign changes the role for a queued issue.
func (e *Engine) Assign(key, role string) (string, error) {
	if _, ok := e.Roles[role]; !ok || role == "coordinator" {
		return "", fmt.Errorf("unknown role %q", role)
	}
	if role == retroRole {
		return "", errRetroOwn
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	it := e.findItem(key)
	if it == nil {
		return "", fmt.Errorf("no item %q", key)
	}
	if it.Phase != state.PhaseQueued {
		return "", fmt.Errorf("%s is already %s; release its worker first", it.ID, it.Phase)
	}
	it.Role, it.RoleChosen = role, true
	e.Kick()
	return fmt.Sprintf("%s will be handled by a %s", it.ID, role), nil
}

func (e *Engine) findItem(key string) *state.Item {
	if it := e.St.Items[key]; it != nil {
		return it
	}
	if it := e.St.Items["issue-"+strings.TrimPrefix(key, "#")]; it != nil {
		return it
	}
	return e.St.Items["pr-"+strings.TrimPrefix(key, "#")]
}

// Hold / Unhold an item.
func (e *Engine) Hold(ctx context.Context, key string, hold bool, why string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	it := e.findItem(key)
	if it == nil {
		return "", fmt.Errorf("no item %q", key)
	}
	it.Held = hold
	it.HeldWhy = why
	if hold {
		e.noteFact(it, workerRole(it), state.FactHeld, "the coordinator held it: "+why)
	}
	if !hold {
		it.HeldWhy = ""
		it.Respawns = 0
		still := ""
		for _, m := range e.St.OpenMessages() {
			switch {
			case m.ItemID == it.ID && m.HoldsReview && m.NeedsReply:
				// only an answer or an ack settles a worker's question; the
				// coordinator is reminded of it again, not the human
				m.Escalated = false
				still += fmt.Sprintf(" Question #%d from its worker still waits: pass on the answer with `sup answer %d \"...\"` (or `sup ack %d`).", m.ID, m.ID, m.ID)
			case m.ItemID == it.ID && (m.Kind == state.MsgLoop || m.Kind == state.MsgDied || m.Escalated) && !strings.HasPrefix(m.Text, pickAsk):
				m.Closed, m.Resolution = e.Now(), "unheld"
			}
		}
		e.Kick()
		return it.ID + " resumed." + still, nil
	}
	if a := e.failedIdle(it); a != nil {
		// it waits for instructions that holding does not give: let it go,
		// its worktree stays for the next worker
		e.release(ctx, a, "held after it reported it cannot continue")
		return fmt.Sprintf("%s held; %s, which reported it cannot continue and was told nothing since, is released (its work stays for the next worker).", it.ID, a.Name), nil
	}
	return it.ID + " held", nil
}

// failedIdle is the agent of it that reported it cannot continue and has
// not been told anything since, or nil.
func (e *Engine) failedIdle(it *state.Item) *state.Agent {
	for _, n := range []string{it.Worker, it.Reviewer} {
		if a := e.St.Agents[n]; a != nil && !a.Failed.IsZero() && !a.Expecting && a.Status != "working" {
			return a
		}
	}
	return nil
}

// Release closes a worker on the coordinator's request; its item is held.
func (e *Engine) Release(ctx context.Context, agent string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	a := e.St.Agents[agent]
	if a == nil {
		return "", fmt.Errorf("no worker %q", agent)
	}
	it := e.itemOf(a)
	worker := it != nil && it.Worker == agent
	e.release(ctx, a, "coordinator")
	if it == nil || !it.Active() {
		return agent + " released", nil
	}
	if it.Retro {
		e.endRetro(ctx, it, "released by coordinator")
		return fmt.Sprintf("%s released; the retro ends, and the next one reads what it was shown.", agent), nil
	}
	if worker && !it.Held {
		if deps := e.waitsNow(ctx, it); len(deps) > 0 {
			return fmt.Sprintf("%s released; %s waits for %s, and a new worker takes over once those are closed.", agent, it.ID, strings.Join(deps, ", ")), nil
		}
	}
	it.Held, it.HeldWhy = true, "worker released by coordinator"
	return fmt.Sprintf("%s released; %s is now held. Run `sup unhold %s` to get a fresh worker.", agent, it.ID, it.ID), nil
}

// waitsNow reads the dependencies of an issue whose worker just went and
// returns the open ones: then it waits for them instead of being held.
func (e *Engine) waitsNow(ctx context.Context, it *state.Item) []string {
	dr, ok := e.Tracker.(tracker.DepReader)
	if !ok || !depStage(it) || !e.depGated(it) || !e.depsOn() {
		return nil
	}
	anyOpen := map[string]bool{}
	for _, o := range e.lastOpen {
		anyOpen[o.Key] = true
	}
	e.readDeps(ctx, dr, it, anyOpen)
	if it.DepFails > 0 {
		return nil
	}
	return it.BlockedBy
}

// Escalate notifies the human; the rest of the team keeps working.
func (e *Engine) Escalate(ctx context.Context, ref, text string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	var it *state.Item
	byMsg := false
	if id, err := strconv.Atoi(ref); err == nil {
		if m := e.St.Message(id); m != nil {
			// a message: its item, if it has one, and nothing else (the
			// same number is no issue number then)
			byMsg = true
			m.Escalated = true
			it = e.St.Items[m.ItemID]
		}
	}
	if !byMsg {
		it = e.findItem(ref)
	}
	if it != nil {
		it.Held, it.HeldWhy = true, "escalated to human: "+oneLine(text, 80)
		e.noteFact(it, workerRole(it), state.FactEscalated, "the coordinator asked the human: "+text)
	}
	m := e.msg(state.MsgQuestion, "coordinator", itemID(it), "ESCALATED TO HUMAN: "+text, true)
	m.Escalated = true
	m.Delivered = e.Now()
	title := fmt.Sprintf("[%s] needs your decision", e.Cfg.Team)
	e.St.Notices["human-escalated"] = e.Now()
	if err := e.notify(ctx, title, oneLine(text, 200)); err != nil {
		return fmt.Sprintf("WARNING: the desktop notification failed (%v). Tell the human directly in your chat now. "+
			"Other work continues. Once they decide, run `sup unhold <item>` / `sup answer`.", err), nil
	}
	return "human notified; other work continues. Once they decide: `sup unhold <item>` / `sup answer`.", nil
}

func itemID(it *state.Item) string {
	if it == nil {
		return ""
	}
	return it.ID
}

// Ack closes a message without action.
func (e *Engine) Ack(id int) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	m := e.St.Message(id)
	if m == nil {
		return "", fmt.Errorf("no message #%d", id)
	}
	if err := humansOnly(m); err != nil {
		return "", err
	}
	m.Closed, m.Resolution = e.Now(), "ack"
	e.questionClosed(m)
	if a := e.St.Agents[m.From]; m.Kind == state.MsgFailed && a != nil && !a.Failed.IsZero() && !a.Expecting {
		return fmt.Sprintf("#%d closed. %s still waits for instructions: `sup tell %s \"...\"` to go on, or `sup release %s`.", id, a.Name, a.Name, a.Name), nil
	}
	return fmt.Sprintf("#%d closed", id), nil
}

// Pause stops dispatching new items (in-flight work continues).
func (e *Engine) Pause(p bool) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	e.St.Paused = p
	if p {
		return "team paused: no new items will be dispatched"
	}
	e.Kick()
	return "team resumed"
}

// Inbox returns open messages.
func (e *Engine) Inbox() []*state.Message {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.St.OpenMessagesCopy()
}
