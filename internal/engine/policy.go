package engine

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/capacity"
	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

func (e *Engine) closeMsgs(why string, match func(*state.Message) bool) {
	now := e.Now()
	for _, m := range e.St.OpenMessages() {
		if match(m) {
			m.Closed, m.Resolution = now, why
		}
	}
}

func (e *Engine) baseOf(it *state.Item) string {
	if it != nil && it.Base != "" {
		return it.Base
	}
	return e.WT.BaseBranch()
}

func (e *Engine) baseRefOf(it *state.Item) string {
	if it == nil {
		return e.WT.BaseRef()
	}
	return e.WT.BaseRefOf(it.Base)
}

func (e *Engine) bases() []string {
	if !tracker.IssueBranches(e.Tracker.Name()) {
		return nil
	}
	return e.Cfg.Tracker.Bases
}

func (e *Engine) otherBases() []string {
	var out []string
	for _, it := range e.St.SortedItems() {
		if it.Active() && it.Base != "" && !slices.Contains(out, it.Base) {
			out = append(out, it.Base)
		}
	}
	return out
}

func (e *Engine) basesText() string {
	if b := e.bases(); len(b) > 1 {
		return backticked(b)
	}
	return ""
}

func (e *Engine) ownBase(branch string) string {
	if branch == e.WT.BaseBranch() {
		return ""
	}
	return branch
}

func (e *Engine) issueBase(is tracker.Issue) (base, why string) {
	ref, bases := strings.TrimSpace(is.Ref), e.bases()
	if rest, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		ref = rest
	} else if strings.HasPrefix(ref, "refs/") {
		return "", fmt.Sprintf("its ref `%s` is not a branch", ref)
	}
	if rk, ok := e.Tracker.(interface{ RefsKnown() bool }); ok && !rk.RefsKnown() && len(bases) > 1 {
		return "", fmt.Sprintf("the %s CLI does not report an issue's branch (ref): upgrade it", e.Tracker.Name())
	}
	switch {
	case ref == "" && len(bases) > 1:
		return "", "it names no branch (ref), and this repository works on " + backticked(bases)
	case ref != "" && len(bases) > 0 && !slices.Contains(bases, ref):
		return "", fmt.Sprintf("its branch `%s` is not one of tracker.bases (%s)", ref, backticked(bases))
	}
	return e.ownBase(ref), ""
}

func branched(it *state.Item) bool {
	return it.Worker != "" || it.PR > 0 || len(it.WorkerSessions) > 0 || it.KeptBranch != ""
}

func (e *Engine) applyBase(it *state.Item, is tracker.Issue) {
	base, why := e.issueBase(is)
	if !branched(it) {
		it.Base, it.BaseWhy = base, why
		return
	}
	switch {
	case why == "" && base == it.Base:
		it.BaseWhy = ""
	case why == "":
		it.BaseWhy = fmt.Sprintf("its branch changed to `%s` after work on it started from `%s`", cmp.Or(base, e.WT.BaseBranch()), e.baseOf(it))
	default:
		it.BaseWhy = fmt.Sprintf("%s; work on it started from `%s`", why, e.baseOf(it))
	}
}

func (e *Engine) baseDo(it *state.Item) string {
	if branched(it) {
		return fmt.Sprintf("set its branch back (`gt issue edit %s --ref %s`), or close it and file one for the other branch", it.Key, e.baseOf(it))
	}
	return fmt.Sprintf("give it the branch its work merges into: `gt issue edit %s --ref <branch>`", it.Key)
}

func (e *Engine) reviewWait(it *state.Item) string {
	if m := e.reviewQuestion(it); m != nil {
		return fmt.Sprintf("question #%d from its worker waits for an answer", m.ID)
	}
	if e.answerTurn(it) != nil {
		return fmt.Sprintf("its worker %s is acting on the answer to its question", it.AnswerTurn)
	}
	return ""
}

func reviewable(it *state.Item) bool {
	return it.PR > 0 && conflictPhases[it.Phase]
}

func (e *Engine) reviewQuestion(it *state.Item) *state.Message {
	for _, m := range e.St.OpenMessages() {
		if m.ItemID == it.ID && m.HoldsReview && m.NeedsReply {
			return m
		}
	}
	return nil
}

func (e *Engine) answerTurn(it *state.Item) *state.Agent { return e.St.Agents[it.AnswerTurn] }

func (e *Engine) answerTurnOver(a *state.Agent, now time.Time) {
	it := e.itemOf(a)
	grace := e.Cfg.Timing.IdleGrace.Duration
	if it == nil || it.AnswerTurn != a.Name || now.Sub(a.StatusSince) < grace || now.Sub(a.LastPrompt) < grace {
		return
	}
	it.AnswerTurn = ""
	if it.Phase == state.PhasePROpen || it.Phase == state.PhaseReviewing {
		a.Expecting = false
	}
	e.logf("%s: %s ended its turn after the answer; PR #%d may be reviewed", it.ID, a.Name, it.PR)
	e.Kick()
}

func (e *Engine) workerAsked(ctx context.Context, a *state.Agent, m *state.Message) {
	it := e.St.Items[a.ItemID]
	if it == nil || !it.Active() || it.Worker != a.Name {
		return
	}
	m.HoldsReview = true
	if !reviewable(it) {
		return
	}
	note := fmt.Sprintf("PR #%d is not reviewed until you answer this (`sup answer %d`) or close it (`sup ack %d`)", it.PR, m.ID, m.ID)
	if it.Phase != state.PhaseFixing {
		if gone := e.stopReview(ctx, it, m); gone != "" {
			note += fmt.Sprintf("; its reviewer %s was released, and the review goes on after that", gone)
		}
	}
	m.Text += "\n\n(" + note + ": the answer may change it.)"
}

func (e *Engine) stopReview(ctx context.Context, it *state.Item, m *state.Message) string {
	rv := e.St.Agents[it.Reviewer]
	switch {
	case it.Reviewer == "":
	case rv == nil || !rv.Ready:
		it.Reviewer = ""
		e.logf("%s: the reviewer being started is not wanted: the PR waits for the answer to #%d", it.ID, m.ID)
	default:
		e.release(ctx, rv, fmt.Sprintf("PR #%d waits for the answer to #%d from its worker", it.PR, m.ID))
		return rv.Name
	}
	return ""
}

func (e *Engine) askDueReviews() {
	for _, it := range e.St.SortedItems() {
		if !it.ReviewAskDue || e.reviewWait(it) != "" || it.Held {
			continue
		}
		it.ReviewAskDue = false
		if it.Active() && it.Phase == state.PhasePROpen && it.Reviewer == "" && !e.Cfg.Policy.AutoReview && !it.Priority && !e.directionMissing(it) {
			e.askReview(it)
		}
	}
}

func (e *Engine) questionClosed(m *state.Message) {
	if m.HoldsReview {
		e.Kick()
	}
}

func errReviewWaits(it *state.Item, why string) error {
	return fmt.Errorf("PR #%d of %s is not reviewed yet: %s (the answer may change the PR). "+
		"A waiting question: answer it (`sup answer <id> \"...\"`) or close it (`sup ack <id>`); a reviewer can start once it is settled", it.PR, it.ID, why)
}

type slotBudget struct {
	e                *Engine
	newLeft, anyLeft int
	dNew, dAny       capacity.Decision
	running, taken   map[string]int
}

type wait int

const (
	startNow wait = iota
	waitRole
	waitSlot
	waitDeps
)

type depState int

const (
	depsReady depState = iota
	depsUnread
	depsBlocked
)

func (e *Engine) depState(it *state.Item) depState {
	switch {
	case !e.depWait(it):
		return depsReady
	case len(it.BlockedBy) > 0 && it.DepFails == 0:
		return depsBlocked
	}
	return depsUnread
}

func (e *Engine) budget(sample capacity.Sample) *slotBudget {
	b, l := e.roleBudget(), e.Cfg.Limits
	lim := capacity.Limits{MaxAgents: l.MaxAgents, MaxLoad: l.MaxLoad, MaxMem: l.MaxMem, AgentMemMB: l.AgentMemMB}
	b.dNew = capacity.Decide(sample, lim, len(e.St.Agents))
	lim.MaxAgents = 1 << 20
	b.dAny = capacity.Decide(sample, lim, len(e.St.Agents))
	b.newLeft, b.anyLeft = b.dNew.Slots, b.dAny.Slots
	return b
}

func (e *Engine) roleBudget() *slotBudget {
	b := &slotBudget{e: e, newLeft: 1 << 30, anyLeft: 1 << 30, running: map[string]int{}, taken: map[string]int{}}
	for _, a := range e.St.Agents {
		b.running[a.Role]++
	}
	return b
}

func (b *slotBudget) room(nd need) wait {
	if limit := b.e.Cfg.RoleCap(nd.role); limit > 0 && !b.e.rejoinsReview(nd) && b.running[nd.role]+b.taken[nd.role] >= limit {
		return waitRole
	}
	if b.anyLeft <= 0 || !nd.inFlight && b.newLeft <= 0 {
		return waitSlot
	}
	return startNow
}

func (b *slotBudget) take(nd need) { b.anyLeft--; b.newLeft--; b.taken[nd.role]++ }

func (b *slotBudget) admit(nd need) wait {
	if nd.deps == depsBlocked {
		return waitDeps
	}
	w := b.room(nd)
	if nd.deps == depsUnread && w != waitRole {
		return waitDeps
	}
	if w == startNow {
		b.take(nd)
	}
	return w
}

func (b *slotBudget) slotReason() string {
	if b.anyLeft <= 0 {
		return b.dAny.Reason
	}
	return b.dNew.Reason
}

func (e *Engine) rejoinsReview(nd need) bool {
	return nd.slot == "worker" && nd.it.Reviewer != "" && e.St.Agents[nd.it.Reviewer] != nil
}

func (e *Engine) roleWaits() (start int, capped []need) {
	b := e.roleBudget()
	for _, nd := range e.needs() {
		switch b.admit(nd) {
		case startNow:
			start++
		case waitRole:
			capped = append(capped, nd)
		}
	}
	return start, capped
}

func (e *Engine) logRoleWaits(waiting map[string]int) {
	for _, role := range slices.Sorted(maps.Keys(waiting)) {
		if n := waiting[role]; n != e.roleWaitLogged[role] {
			e.logf("capacity: %d %s need(s) waiting (roles.%s.max_agents=%d)", n, role, role, e.Cfg.RoleCap(role))
		}
	}
	e.roleWaitLogged = waiting
}

var (
	conflictScanEvery = 5 * time.Minute
	conflictPhases    = phases(state.PhasePROpen, state.PhaseReviewing, state.PhaseFixing)
)

type conflictCheck struct {
	id, phase, reviewSHA string
	pr                   int
	headRef, head        string
}

func (e *Engine) conflictCandidates() []conflictCheck {
	base := e.WT.BaseBranch()
	byPR := make(map[int][]*state.Item, len(e.St.Items))
	for _, it := range e.St.Items {
		if it.PR > 0 && e.conflictWatched(it) {
			byPR[it.PR] = append(byPR[it.PR], it)
		}
	}
	if len(byPR) == 0 {
		return nil
	}
	out := make([]conflictCheck, 0, len(byPR))
	for _, p := range e.lastPRs {
		if p.HeadSHA == "" || (p.BaseRef != "" && p.BaseRef != base) {
			continue
		}
		for _, it := range byPR[p.Number] {
			out = append(out, conflictCheck{it.ID, it.Phase, it.ReviewSHA, p.Number, p.HeadRef, p.HeadSHA})
		}
	}
	return out
}

func (e *Engine) conflictWatched(it *state.Item) bool {
	return it.Active() && it.PR > 0 && conflictPhases[it.Phase] && !it.Held && it.Foreign == nil && !e.St.OwnerWait[it.ID]
}

func (e *Engine) startConflictScan(ctx context.Context, now time.Time) {
	if e.conflictScanning || e.draining || e.offlineLocked() {
		return
	}
	cs := e.conflictCandidates()
	if len(cs) == 0 {
		return
	}
	due := e.conflictDue || now.Sub(e.lastConflictScan) >= conflictScanEvery
	for _, c := range cs {
		due = due || (headOf(e.St.Items[c.id].ConflictSeen) != c.head && e.conflictTried[c.id] != c.head)
	}
	if !due {
		return
	}
	e.conflictDue, e.lastConflictScan, e.conflictScanning = false, now, true
	for _, c := range cs {
		e.conflictTried[c.id] = c.head
	}
	e.wg.Add(1)
	go func() { defer e.wg.Done(); e.runConflictScan(ctx, cs) }()
}

type conflictResult struct {
	conflictCheck
	base  string
	files []string
	err   error
}

func (e *Engine) runConflictScan(ctx context.Context, cs []conflictCheck) {
	defer func() { e.mu.Lock(); e.conflictScanning = false; e.mu.Unlock() }()
	base, err := e.WT.FetchBase(ctx)
	e.mu.Lock()
	if err != nil {
		if why := err.Error(); e.conflictLog[""] != why {
			e.conflictLog[""] = why
			e.logf("conflict check: %v", err)
		}
		e.mu.Unlock()
		return
	}
	delete(e.conflictLog, "")
	e.mu.Unlock()
	rs := make([]conflictResult, len(cs))
	checkOne := func(c conflictCheck) conflictResult {
		r := conflictResult{conflictCheck: c}
		if head, err := e.WT.PRCommit(ctx, c.pr, c.headRef, c.head); err == nil {
			r.base, r.files, r.err = e.WT.Conflicts(ctx, base, head)
		} else {
			r.err = err
		}
		return r
	}
	if len(cs) <= 1 {
		for i, c := range cs {
			rs[i] = checkOne(c)
		}
	} else {
		sem := make(chan struct{}, 4)
		var wg sync.WaitGroup
		for i, c := range cs {
			wg.Add(1)
			go func(idx int, c conflictCheck) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				rs[idx] = checkOne(c)
			}(i, c)
		}
		wg.Wait()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	for _, r := range rs {
		e.applyConflict(ctx, r)
	}
}

func (e *Engine) applyConflict(ctx context.Context, r conflictResult) {
	it := e.St.Items[r.id]
	if it == nil || it.PR != r.pr || it.Phase != r.phase || it.ReviewSHA != r.reviewSHA || !e.conflictWatched(it) || e.offlineLocked() {
		return
	}
	if r.err != nil {
		if why := r.err.Error(); e.conflictLog[it.ID] != why {
			e.conflictLog[it.ID] = why
			e.logf("%s: PR #%d not checked for conflicts with the base: %v", it.ID, it.PR, r.err)
		}
		return
	}
	delete(e.conflictLog, it.ID)
	key := r.base + ".." + r.head
	it.ConflictSeen, it.Conflicts = key, r.files
	if len(r.files) == 0 || headOf(it.ConflictTold) == r.head {
		return
	}
	cd := e.St.Agents[it.Worker]
	switch {
	case it.Phase == state.PhasePROpen && it.Reviewer == "":
		it.ConflictTold, it.Phase, it.Findings, it.Tally, it.Updated = key, state.PhaseFixing, "", "", e.Now()
		note := ""
		if cd != nil && cd.Ready {
			note = e.handoff(ctx, cd, "[supervisor] "+e.conflictText(it, true))
		}
		e.msg(state.MsgFYI, "supervisor", it.ID, fmt.Sprintf("PR #%d conflicts with %s (%s): sent back to the coder before review%s.",
			it.PR, e.WT.BaseRef(), strings.Join(r.files, ", "), note), false)
	case it.Phase == state.PhaseFixing:
		it.ConflictTold = key
		if cd != nil && cd.Ready {
			e.handoff(ctx, cd, "[supervisor] The base branch moved while you fix the findings. "+e.conflictText(it, false))
		}
	}
}

func (e *Engine) conflictText(it *state.Item, report bool) string {
	ref := e.WT.BaseRef()
	how := fmt.Sprintf("`git fetch origin`, then `git rebase %s` or `git merge %s`", ref, ref)
	if it.Rounds > 0 || it.ReviewedSHA != "" {
		how = fmt.Sprintf("`git fetch origin`, then `git merge %s` (not a rebase: that rewrites the commits already reviewed)", ref)
	}
	s := fmt.Sprintf("PR #%d no longer merges into %s: these files conflict: %s. Bring the base in with %s, resolve the conflicts, and run the affected tests.",
		it.PR, ref, strings.Join(it.Conflicts, ", "), how)
	if len(it.Conflicts) == 0 {
		s = fmt.Sprintf("PR #%d was sent back because it did not merge into %s. The latest check finds that it merges now, "+
			"so it may already be resolved: confirm with %s (nothing to merge is fine), and run the affected tests.", it.PR, ref, how)
	}
	if report {
		return s + fmt.Sprintf(" Push to the same branch, then run `sup report pushed --pr %d -m \"<how you resolved them>\"`.", it.PR)
	}
	return s + " Do it before you push this round's fixes."
}

func headOf(pair string) string {
	if i := strings.LastIndex(pair, ".."); i >= 0 {
		return pair[i+2:]
	}
	return ""
}

func conflictFor(it *state.Item, head string) bool {
	return head != "" && len(it.Conflicts) > 0 && strings.HasSuffix(it.ConflictSeen, ".."+head)
}

func (e *Engine) mergeCheck(ctx context.Context, it *state.Item, p tracker.PR, head string) bool {
	if head == "" || (p.BaseRef != "" && p.BaseRef != e.WT.BaseBranch()) {
		return false
	}
	base, files, err := e.WT.Conflicts(ctx, e.WT.BaseRef(), head)
	if err != nil {
		e.logf("%s: PR #%d at %s not checked for conflicts with the base: %v", it.ID, it.PR, short(head), err)
		return false
	}
	it.ConflictSeen, it.Conflicts = base+".."+head, files
	return len(files) > 0
}

const pickAsk = "PICK A DESIGN DIRECTION: "

func (e *Engine) directionMissing(it *state.Item) bool {
	return it.Direction == "" && it.Kind == state.KindIssue && e.prFlow(it.Role) && e.Cfg.PicksDirection(it.Role)
}

func (e *Engine) awaitPick(ctx context.Context, it *state.Item, what string) {
	it.Phase, it.Updated = state.PhaseChoosing, e.Now()
	if a := e.St.Agents[it.Worker]; a != nil {
		e.release(ctx, a, "waits for a human to pick the direction")
	}
	e.closeMsgs("asked again", func(m *state.Message) bool { return m.ItemID == it.ID && strings.HasPrefix(m.Text, pickAsk) })
	where, keep := "", "close the issue"
	if it.URL != "" {
		where = " (" + it.URL + ")"
	}
	if it.PR > 0 {
		keep = fmt.Sprintf("close the issue and PR #%d", it.PR)
	}
	text := fmt.Sprintf(pickAsk+"%s%s: %s\n"+
		"Show this to the human and pass on only their answer: `sup pick %s \"<the option they chose, and any changes>\"`, "+
		"or `sup pick %s --again \"<what they want instead>\"` for a new round. Never pick yourself, however long it waits. "+
		"To keep the current design, %s.", e.itemLabel(it), where, what, it.ID, it.ID, keep)
	e.St.Notices["human-escalated"] = e.Now()
	told := e.notify(ctx, fmt.Sprintf("[%s] pick a design direction", e.Cfg.Team), oneLine(e.itemLabel(it)+where+": "+what, 200)) == nil
	if !told {
		text += "\nThe human could not be notified (desktop notifications fail): tell them in your chat now."
	}
	e.msg(state.MsgQuestion, "supervisor", it.ID, text, true).Escalated = told
	e.logf("%s waits for a human to pick its direction", it.ID)
}

func (e *Engine) gateDirections(ctx context.Context) {
	for _, it := range e.St.SortedItems() {
		if it.Active() && it.PR > 0 && (it.Phase == state.PhasePROpen || it.Phase == state.PhaseReviewing) &&
			it.Reviewer == "" && !it.Held && it.Foreign == nil && !e.St.OwnerWait[it.ID] && e.directionMissing(it) {
			e.awaitPick(ctx, it, fmt.Sprintf("PR #%d is open, but nobody picked its design direction. Its before/after screenshots are the option: "+
				"pick it as it is, or ask for changes with --again.", it.PR))
		}
	}
}

func (e *Engine) Pick(ctx context.Context, key, text string, again bool) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	it := e.findItem(key)
	switch {
	case it == nil:
		return "", fmt.Errorf("no item %q", key)
	case strings.TrimSpace(text) == "":
		return "", fmt.Errorf("say what the human picked (or, with --again, what they want instead)")
	case !it.Active():
		return "", fmt.Errorf("%s is finished", it.ID)
	case !e.prFlow(it.Role) || !e.Cfg.PicksDirection(it.Role) || it.Kind != state.KindIssue:
		return "", fmt.Errorf("%s (%s) does not pick a direction ([roles.%s] pick_direction)", it.ID, it.Role, it.Role)
	}
	done := func(out string) (string, error) {
		if it.Held {
			out += fmt.Sprintf(" It is on hold, so nothing starts until `sup unhold %s`.", it.ID)
		}
		return out, nil
	}
	if it.Phase != state.PhaseChoosing {
		if again || it.PR > 0 || it.Phase != state.PhaseQueued && it.Phase != state.PhaseWorking {
			return "", fmt.Errorf("%s does not wait for a pick (phase %s)", it.ID, it.Phase)
		}
		return done(it.ID + ": " + e.presetDirection(ctx, it, text) + ".")
	}
	e.closeMsgs("picked: "+oneLine(text, 120), func(m *state.Message) bool { return m.ItemID == it.ID && strings.HasPrefix(m.Text, pickAsk) })
	it.Updated = e.Now()
	switch {
	case again && it.PR == 0:
		it.Redo, it.Phase = text, state.PhaseWorking
		e.Kick()
		return done(fmt.Sprintf("%s: a designer makes new options.", it.ID))
	case again:
		it.Findings, it.Tally, it.Phase = "The human looked at the PR's before/after and wants changes:\n"+text, "", state.PhaseFixing
		e.Kick()
		return done(fmt.Sprintf("%s: a designer changes PR #%d; the human looks at it again.", it.ID, it.PR))
	}
	it.Direction, it.Redo, it.SpelledOut = text, "", false
	if it.PR == 0 {
		it.Phase = state.PhaseWorking
		e.Kick()
		return done(fmt.Sprintf("%s: direction recorded; a designer builds it.", it.ID))
	}
	it.Phase = state.PhasePROpen
	return done(fmt.Sprintf("%s: direction recorded; PR #%d %s.", it.ID, it.PR, e.awaitReview(it)))
}

func (e *Engine) presetDirection(ctx context.Context, it *state.Item, text string) string {
	it.Direction, it.Redo, it.SpelledOut, it.Updated = text, "", false, e.Now()
	if a := e.St.Agents[it.Worker]; a != nil && a.Ready {
		note := e.handoff(ctx, a, "[supervisor] The design direction is already given, so skip the options."+directionText(it, e.Tracker.Name(), e.Cfg.RunDir()))
		return fmt.Sprintf("direction recorded and passed to %s%s", a.Name, note)
	}
	return "direction recorded; it is built without options"
}

func (e *Engine) fixLabelDirection(it *state.Item, labels []string) {
	if it.Phase != state.PhaseQueued || it.Worker != "" || !anyFold(labels, []string{config.FixLabel}) || !e.directionMissing(it) {
		return
	}
	it.Direction, it.SpelledOut = "as the issue describes", true
	e.logf("%s: label %s: built as the issue describes, without options", it.ID, config.FixLabel)
}

func errWaitsForPick(it *state.Item) error {
	return fmt.Errorf("%s waits for a human to pick its design direction: pass on their answer with `sup pick %s \"...\"` (or `--again`)", it.ID, it.ID)
}

func optionsText(it *state.Item, trackerName, shots string) string {
	s := "\nA human picks the design direction first. Do not implement anything or open a PR yet. " +
		"Capture the screens the issue touches as they are now (before), then make 2 or 3 clearly different options as images " +
		"(mockups, or screenshots of a prototype built in a new directory of your scratch, `mktemp -d \"$SUP_SCRATCH/proto.XXXX\"`, " +
		"which the supervisor deletes when you are released: don't delete it yourself). Save every image under " + shots + "/options/ " +
		"(the before ones under " + shots + "/before/), and never delete or empty anything there. " +
		"Post one comment on the issue that shows the before and every option as images, each option named (A, B, C) with a sentence or two " +
		"on its idea and what it costs, and the images' paths. Images: " + tracker.Images(trackerName, it.ID) + ". " +
		"Leave your worktree as you found it (no commits, no changed or untracked files): the designer that builds the pick starts from it. " +
		"Stop the servers and browsers you started, by the PID or name you recorded (protocol rule 3): nobody cleans up after this run. " +
		"Then run `sup report options -F <file>`: the comment's link and one line per option. You are released then, " +
		"and a designer builds the direction the human picks."
	if it.Redo != "" {
		s += "\nThe human looked at the earlier options (on the issue) and wants a new round: " + it.Redo +
			"\nFirst post that on the issue as a comment (\"The human asked for a new round: ...\") so it is on record."
	}
	return s
}

func directionText(it *state.Item, trackerName, runDir string) string {
	images := "Show the before and after screenshots in the PR as images (" + tracker.Images(trackerName, it.ID) + "), and give their paths too."
	switch {
	case it.SpelledOut:
		return "\nThe issue spells out the fix: build exactly what it describes. There are no design options for it, and no human picked one. " + images
	case it.OptionsAt == 0:
		return "\nThe human gave this design direction (there were no options): " + it.Direction + "\n" +
			"First post it on the issue as a comment (\"Direction given by the human: ...\") so it is on record, then build exactly that. " + images
	}
	return "\nThe human picked this design direction: " + it.Direction + "\n" +
		"The options are on the issue, their images also under " + runDir + "/*-shots/: look at the picked one before you start. " +
		"First post the pick on the issue as a comment (\"Direction picked by the human: ...\") so it is on record, then build exactly that. " + images
}

func reviewDirectionText(it *state.Item, runDir string) string {
	const differs = "what visibly differs from it is a [P1] finding.\n"
	switch {
	case it.SpelledOut:
		return "\nThe issue spells out this fix (no design options, no human pick): compare the PR's after screenshots, " +
			"and the screens themselves where you can run them, with what the issue describes; " + differs
	case it.OptionsAt == 0:
		return "\nThe human gave this design direction (there were no options): " + it.Direction + "\n" +
			"Compare the PR's after screenshots, and the screens themselves where you can run them, with it; " + differs
	}
	return "\nThe human picked this design direction: " + it.Direction + "\n" +
		"The options are on the issue, their images also under " + runDir + "/*-shots/. Compare the PR's after screenshots with the picked one, " +
		"and the screens themselves where you can run them; " + differs
}

func (e *Engine) offlineLocked() bool { return e.St.Offline || e.resuming }

func trackerBound(event string, it *state.Item) bool {
	switch event {
	case EvPR, EvPushed, EvFindings, EvMerged:
		return true
	case EvDone:
		return it.Kind == state.KindIssue || it.QATarget != ""
	case EvCleaned:
		return it.Kind == state.KindIssue
	}
	return false
}

func workflowEvent(event string) bool {
	switch event {
	case EvPR, EvPushed, EvFindings, EvMerged, EvDone, EvCleaned, EvOptions:
		return true
	}
	return false
}

func (e *Engine) holdPrompt(a *state.Agent) string {
	switch {
	case e.offlineLocked():
		return "the supervisor is offline"
	case a != nil && e.St.OwnerWait[a.ItemID]:
		return "who owns its item is not confirmed since the network came back"
	case a != nil:
		return e.doubted(a)
	}
	return ""
}

func (e *Engine) IsOffline() bool { e.mu.Lock(); defer e.mu.Unlock(); return e.St.Offline }

func (e *Engine) GoOffline() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.offlineGen++
	if e.St.Offline {
		if e.resuming {
			return fmt.Sprintf("%s: staying offline (the running `sup online` is cancelled)", e.Cfg.Team)
		}
		return fmt.Sprintf("%s: already offline since %s", e.Cfg.Team, e.St.OfflineSince.Local().Format("15:04"))
	}
	defer e.save()
	e.St.Offline, e.St.OfflineSince = true, e.Now().Round(0)
	e.logf("offline: tracker, claims, sync and dispatch stopped; agents are not prodded")
	return fmt.Sprintf("%s: offline. Tracker, claims, base sync and dispatch are stopped; agents keep running and are not nudged. Run `sup online` when the network is back.", e.Cfg.Team)
}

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
	since, gen := e.St.OfflineSince, e.offlineGen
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
	e.St.Offline, e.St.OfflineSince, e.lastWhoami, e.lastBaseSync = false, time.Time{}, time.Time{}, time.Time{}
	e.holdUnconfirmed(nil)
	e.restartClocks(now)
	e.save()
	e.mu.Unlock()

	e.whoami(ctx)
	e.linkBeforeOnline(ctx)
	verified, why := e.claimChecks(ctx)
	e.heartbeats(ctx)

	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	e.resuming, done = false, true
	if e.offlineGen != gen {
		if !e.St.Offline {
			e.St.Offline, e.St.OfflineSince = true, e.Now().Round(0)
		}
		return "", fmt.Errorf("%s: `sup offline` came in meanwhile: offline again", e.Cfg.Team)
	}
	claims, checked, told, unsure := e.claimer() != nil, len(verified), 0, 0
	if claims {
		e.holdUnconfirmed(verified)
	}
	for _, a := range e.St.SortedAgents() {
		if !a.Ready || a.Releasing || !a.Expecting || a.Status == "working" || a.Status == "blocked" {
			continue
		}
		it := e.itemOf(a)
		if it != nil && e.St.OwnerWait[it.ID] {
			unsure++
			continue
		}
		if e.prompt(ctx, a, fmt.Sprintf("[supervisor] The network is back (this machine was offline for %s). "+
			"If a command, push, or API call failed meanwhile, retry it. Then continue working on: %s. "+
			"When your step is done, run the matching `sup report <event>`.", away, e.itemLabel(it))) == nil {
			told++
		}
	}
	e.logf("online after %s; %d item(s) ownership checked, %d agent(s) told to continue, %d not (unchecked: %s)", away, checked, told, unsure, why)
	e.Kick()
	own := fmt.Sprintf("Ownership checked for %d item(s). ", checked)
	if !claims {
		own = "Claims are off: no ownership to check. "
	}
	if unsure > 0 {
		own += fmt.Sprintf("%d agent(s) were NOT told to continue: their item's owner could not be checked (%s); the regular checks retry every reconcile and the usual nudges follow. ", unsure, cmp.Or(why, "not read"))
	}
	return fmt.Sprintf("%s: online (offline for %s). %s%d agent(s) told to continue, dispatch resumed.%s", e.Cfg.Team, away, own, told, note), nil
}

func (e *Engine) holdUnconfirmed(verified map[string]bool) {
	if e.claimer() == nil {
		return
	}
	for _, it := range e.St.Items {
		if issueToReview(it) != "" && it.Active() && it.Foreign == nil && (it.Worker != "" || it.Reviewer != "") && !verified[it.ID] {
			if e.St.OwnerWait == nil {
				e.St.OwnerWait = map[string]bool{}
			}
			e.St.OwnerWait[it.ID] = true
		}
	}
}

func (e *Engine) restartClocks(now time.Time) {
	for _, a := range e.St.Agents {
		a.StatusSince, a.ScreenAt, a.Nudges, a.StallAlerted = now, now, 0, false
		if a.Expecting {
			a.LastPrompt = now
		}
	}
	clear(e.screenCheck)
	for _, it := range e.St.Items {
		it.Stuck, it.OwnerChecked = time.Time{}, time.Time{}
	}
	if e.St.Notices == nil {
		e.St.Notices = map[string]time.Time{}
	}
	e.St.Notices["human-stale"], e.St.Notices["coord-blocked"] = now, now
}
