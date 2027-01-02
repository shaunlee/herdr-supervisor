package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// Who works on an issue has one answer: ownerOf. It comes from the last read
// of the issue's claims, and issueClaims is the only place that records one.
// Adopting a PR, starting a reviewer, giving work up, asking about a PR and
// waiting for a dependency all go by it.

type ownership int

const (
	ownerUnknown ownership = iota
	ownerNone
	ownerUs
	ownerOther
)

const claimReadTries = 3

// Poll and the heartbeats wait for the pass these reads run in: each read and
// the whole batch are bounded.
var (
	claimReadLimit = 10 * time.Second
	trackerBudget  = 20 * time.Second
)

type ownerRecord struct {
	ticket int // of the last read tried
	done   int // of the read this came from: one started earlier does not overwrite it
	tried  time.Time
	read   bool
	fails  int
	err    error
	owner  *tracker.Claim
	prs    map[int]bool // the open PRs of its branch when it was read
}

func (e *Engine) ownerRec(key string) *ownerRecord {
	r := e.owners[key]
	if r == nil {
		if e.owners == nil {
			e.owners = map[string]*ownerRecord{}
		}
		r = &ownerRecord{}
		e.owners[key] = r
	}
	return r
}

func (e *Engine) startOwnerRead(key string) (ticket, gen int) {
	e.ownerTicket++
	r := e.ownerRec(key)
	r.ticket, r.tried = e.ownerTicket, e.Now()
	return e.ownerTicket, e.offlineGen
}

// recordOwner keeps what a read of the claims said. It returns false for one
// that no longer counts: sup went offline, or a later read has finished.
func (e *Engine) recordOwner(key string, ticket, gen int, claims []tracker.Claim, err error) bool {
	r := e.ownerRec(key)
	if e.offlineGen != gen || ticket <= r.done {
		return false
	}
	r.done = ticket
	if err != nil {
		r.fails, r.err = r.fails+1, err
		return true
	}
	r.read, r.fails, r.err, r.owner = true, 0, nil, nil
	if owner, ok := tracker.Owner(claims, tracker.WorkerRole); ok {
		r.owner = &owner
	}
	e.settleUnreadable(key, "the claims can be read again")
	return true
}

func (e *Engine) ownerOf(key string) (ownership, tracker.Claim) {
	r := e.owners[key]
	if r == nil || !r.read {
		if it := e.activeIssue(key); it != nil && it.Foreign != nil { // known from before a restart
			return ownerOther, tracker.Claim{Instance: it.Foreign.Instance, At: it.Foreign.At, BeatAt: it.Foreign.Beat}
		}
		return ownerUnknown, tracker.Claim{}
	}
	switch {
	case r.owner == nil:
		return ownerNone, tracker.Claim{}
	case r.owner.Instance == e.St.Instance:
		return ownerUs, *r.owner
	}
	return ownerOther, *r.owner
}

func (e *Engine) claimAlive(c tracker.Claim) bool {
	if c.BeatAt.IsZero() { // written by a version without heartbeats
		return e.Now().Sub(c.At) < e.Cfg.Timing.StaleClaim.Duration
	}
	return e.Now().Sub(c.BeatAt) <= e.Cfg.Timing.HeartbeatTimeout.Duration
}

func (e *Engine) workedElsewhere(key string) bool {
	who, c := e.ownerOf(key)
	return who == ownerOther && e.claimAlive(c)
}

func issueOfBranch(p tracker.PR) (string, bool) {
	key, ok := strings.CutPrefix(p.HeadRef, "sup/issue-")
	if !ok || key == "" || p.CrossRepo {
		return "", false
	}
	return key, true
}

func (e *Engine) activeIssue(key string) *state.Item {
	if it := e.St.Items["issue-"+key]; it != nil && it.Active() {
		return it
	}
	return nil
}

// issueToReview names the issue whose owner decides about a reviewer for this
// item: none for an external PR a human started a reviewer on.
func issueToReview(it *state.Item) string {
	switch {
	case it.Kind == state.KindIssue:
		return it.Key
	case yields(it):
		return it.ForIssue
	}
	return ""
}

func yields(it *state.Item) bool {
	return it.Kind == state.KindPR && it.ForIssue != "" && !it.Priority && it.Worker == ""
}

// ---- reading ----

// issuesToRead returns the issues whose owner matters though claimChecks does
// not look at them, with the open PRs of their branch.
func (e *Engine) issuesToRead(prs []tracker.PR) map[string][]int {
	keys := map[string][]int{}
	for _, it := range e.St.Items {
		if !it.Active() {
			continue
		}
		for _, ref := range it.BlockedBy {
			if key, here := strings.CutPrefix(ref, "#"); here && e.activeIssue(key) == nil {
				keys[key] = nil
			}
		}
	}
	for _, p := range prs {
		key, ok := issueOfBranch(p)
		if !ok || p.Draft {
			continue
		}
		if it := e.activeIssue(key); it == nil || it.Foreign == nil && it.PR != p.Number {
			keys[key] = append(keys[key], p.Number)
		}
	}
	return keys
}

func (e *Engine) ownerReadDue(r *ownerRecord, prs []int) bool {
	if r == nil || r.tried.IsZero() || e.Now().Sub(r.tried) >= e.Cfg.Timing.OwnerCheck.Duration {
		return true
	}
	if !r.read {
		return r.fails < claimReadTries
	}
	return slices.ContainsFunc(prs, func(n int) bool { return !r.prs[n] })
}

// sameNetwork reports whether sup has not gone offline since gen. It holds
// while sup comes back online too, when claims are checked already.
func (e *Engine) sameNetwork(gen int) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return !e.St.Offline && e.offlineGen == gen
}

func (e *Engine) stillOnline(gen int) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return !e.offlineLocked() && e.offlineGen == gen
}

// readOwners reads the tracker, so it runs without e.mu. The issue tried
// longest ago goes first: one that never answers does not starve the others.
func (e *Engine) readOwners(ctx context.Context, prs []tracker.PR) {
	cl := e.claimer()
	if cl == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, trackerBudget)
	defer cancel()
	e.mu.Lock()
	keys, gen, known := e.issuesToRead(prs), e.offlineGen, e.login != ""
	for key := range e.owners {
		if _, needed := keys[key]; !needed && e.activeIssue(key) == nil {
			delete(e.owners, key)
		}
	}
	var due []string
	tickets := map[string]int{}
	for key, open := range keys {
		r := e.owners[key]
		if !e.ownerReadDue(r, open) {
			continue
		}
		if r != nil {
			tickets[key] = r.ticket
			if slices.ContainsFunc(open, func(n int) bool { return !r.prs[n] }) {
				r.read = false // what it said before this PR was opened does not count
			}
		}
		due = append(due, key)
	}
	e.mu.Unlock()
	if !known {
		return
	}
	slices.SortFunc(due, func(a, b string) int { return cmp.Or(cmp.Compare(tickets[a], tickets[b]), keyOrder(a, b)) })
	for _, key := range due {
		if ctx.Err() != nil || !e.stillOnline(gen) {
			return
		}
		one, done := context.WithTimeout(ctx, claimReadLimit)
		_, _, err := e.issueClaims(one, cl, key)
		done()
		if err != nil {
			e.logf("reading the claims on issue #%s: %v", key, err)
			continue
		}
		e.mu.Lock()
		if r := e.owners[key]; r != nil && r.read {
			r.prs = map[int]bool{}
			for _, n := range keys[key] {
				r.prs[n] = true
			}
		}
		e.mu.Unlock()
	}
}

// ---- acting on it ----

func unlinkedExternal(it *state.Item) bool {
	return it.Active() && it.Kind == state.KindPR && it.ForIssue == "" && !it.Priority && it.Worker == ""
}

func prOpen(p tracker.PR) bool { return p.State != "closed" && p.State != "merged" }

// lookUpPRs gets the PRs one by one, the one tried longest ago first. One it
// could not get is left out.
func (e *Engine) lookUpPRs(ctx context.Context, numbers []int, gen int) map[int]tracker.PR {
	ctx, cancel := context.WithTimeout(ctx, trackerBudget)
	defer cancel()
	e.mu.Lock()
	tried := map[int]int{}
	for _, n := range numbers {
		tried[n] = e.prTried[n]
	}
	e.prTried = tried
	order := maps.Clone(tried)
	e.mu.Unlock()
	numbers = slices.SortedFunc(maps.Keys(order), func(a, b int) int { return cmp.Or(cmp.Compare(order[a], order[b]), cmp.Compare(a, b)) })
	found := map[int]tracker.PR{}
	for _, n := range numbers {
		if ctx.Err() != nil || !e.sameNetwork(gen) {
			break
		}
		e.mu.Lock()
		e.ownerTicket++
		tried[n] = e.ownerTicket
		e.mu.Unlock()
		one, done := context.WithTimeout(ctx, claimReadLimit)
		p, err := e.Tracker.GetPR(one, n)
		done()
		if err != nil {
			e.logf("looking up PR #%d: %v", n, err)
			continue
		}
		p.Number = n
		found[n] = p
	}
	return found
}

// prsOfPass is the one answer of a reconcile to which PRs are open. A PR
// missing from the tracker's list can be closed, or past the list's limit.
type prsOfPass struct {
	open    []tracker.PR
	ended   map[int]tracker.PR // looked up: closed or merged
	unknown map[int]bool       // not listed, and could not be looked up
}

// completePRs looks up the PRs something here waits for that are not listed.
func (e *Engine) completePRs(ctx context.Context, listed []tracker.PR, gen int) prsOfPass {
	v := prsOfPass{open: listed, ended: map[int]tracker.PR{}, unknown: map[int]bool{}}
	if e.claimer() == nil {
		return v
	}
	e.mu.Lock()
	missing := []int{}
	for _, it := range e.St.Items {
		if it.Active() && it.Kind == state.KindPR {
			missing = append(missing, it.PR)
		}
	}
	for _, q := range e.St.UnreadableMsgs {
		missing = append(missing, q.PR)
	}
	for _, pr := range e.St.AdoptWait {
		missing = append(missing, pr)
	}
	e.mu.Unlock()
	missing = slices.DeleteFunc(missing, func(n int) bool {
		return slices.ContainsFunc(listed, func(p tracker.PR) bool { return p.Number == n })
	})
	found := e.lookUpPRs(ctx, missing, gen)
	v.open = slices.Clone(listed)
	for _, n := range slices.Compact(slices.Sorted(slices.Values(missing))) {
		switch p, ok := found[n]; {
		case !ok:
			v.unknown[n] = true
		case prOpen(p):
			v.open = append(v.open, p)
		default:
			v.ended[n] = p
		}
	}
	return v
}

// followPRs brings what we keep about open PRs up to date: the issue each
// external PR's branch names, and the questions about unreadable claims.
func (e *Engine) followPRs(v prsOfPass) {
	if e.claimer() == nil {
		e.keepWaiting(v)
		return
	}
	for _, p := range v.open {
		if it := e.St.Items["pr-"+prKey(p.Number)]; it != nil && it.Kind == state.KindPR {
			if it.ForIssue, _ = issueOfBranch(p); it.ForIssue == "" {
				delete(e.St.OwnerWait, it.ID) // no issue, no owner to wait for
			}
		}
	}
	for n := range v.ended {
		if it := e.St.Items["pr-"+prKey(n)]; it != nil && it.Kind == state.KindPR {
			delete(e.St.OwnerWait, it.ID)
		}
	}
	e.keepWaiting(v)
	for key, q := range e.St.UnreadableMsgs {
		if _, ended := v.ended[q.PR]; ended {
			e.settleUnreadable(key, "the PR is no longer open")
		}
	}
}

// keepWaiting drops every wait for a PR but those for one whose state is
// unknown; syncPRs waits again for the open ones where it has to.
func (e *Engine) keepWaiting(v prsOfPass) {
	waits := map[string]int{}
	for id, pr := range e.St.AdoptWait {
		if v.unknown[pr] {
			waits[id] = pr
		}
	}
	for _, it := range e.St.Items {
		if it.Active() && it.Kind == state.KindPR && it.ForIssue != "" && v.unknown[it.PR] {
			waits["issue-"+it.ForIssue] = it.PR
		}
	}
	for key, q := range e.St.UnreadableMsgs {
		if v.unknown[q.PR] {
			waits["issue-"+key] = q.PR
		}
	}
	e.St.AdoptWait = waits
}

// linkBeforeOnline finds the issue of external reviews that do not name one,
// before anyone is told to go on. A review whose PR is closed or could not be
// looked up is held; followPRs takes it from there.
func (e *Engine) linkBeforeOnline(ctx context.Context) {
	if e.claimer() == nil {
		return
	}
	var numbers []int
	e.mu.Lock()
	gen := e.offlineGen
	for _, it := range e.St.Items {
		if unlinkedExternal(it) && it.Reviewer != "" {
			numbers = append(numbers, it.PR)
		}
	}
	e.mu.Unlock()
	found := e.lookUpPRs(ctx, numbers, gen)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.offlineGen != gen {
		return
	}
	for _, n := range numbers {
		it := e.St.Items["pr-"+prKey(n)]
		if it == nil {
			continue
		}
		if p, ok := found[n]; ok && prOpen(p) {
			it.ForIssue, _ = issueOfBranch(p)
			continue
		}
		if e.St.OwnerWait == nil {
			e.St.OwnerWait = map[string]bool{}
		}
		e.St.OwnerWait[it.ID] = true
	}
}

// giveUpOthersWork leaves every item whose issue turned out to be another
// sup's. claimChecks does the same for the items it reads itself.
func (e *Engine) giveUpOthersWork(ctx context.Context) {
	if e.claimer() == nil {
		return
	}
	for _, it := range e.St.SortedItems() {
		key := issueToReview(it)
		if key == "" || !it.Active() || it.Foreign != nil || it.Phase == state.PhaseCleanup || e.St.OwnerWait[it.ID] {
			continue
		}
		who, owner := e.ownerOf(key)
		switch {
		case who != ownerOther || owner.Instance == it.Takeover:
		case it.Kind == state.KindPR:
			e.leaveExternal(ctx, it)
		case it.Worker != "" || it.Reviewer != "" || it.WorkerParked || len(it.WorkerSessions) > 0:
			e.supersededBy(ctx, it, owner)
		default:
			// their PR, if it was adopted by its branch name: linked again if the issue comes back
			it.PR, it.Phase = 0, state.PhaseQueued
			e.leaveTo(it, owner)
		}
	}
}

func (e *Engine) leaveExternal(ctx context.Context, it *state.Item) {
	e.logf("%s: issue #%s is claimed by another sup; leaving the PR to it", it.ID, it.ForIssue)
	e.handOverRecords(it)
	if rv := e.St.Agents[it.Reviewer]; rv != nil {
		e.release(ctx, rv, "issue claimed by another sup")
		e.msg(state.MsgFYI, "supervisor", "", fmt.Sprintf("PR #%d belongs to issue #%s, which another supervisor has claimed. Our reviewer on it was released.", it.PR, it.ForIssue), false)
	}
	e.closeMsgs("another sup works on it", func(m *state.Message) bool { return m.ItemID == it.ID && m.NeedsReply })
	delete(e.St.Items, it.ID)
}

type prVerdict int

const (
	prHandle prVerdict = iota // like any other PR
	prLeave
	prAsk
)

// judgePR decides about an open PR no item of ours holds.
func (e *Engine) judgePR(p tracker.PR) prVerdict {
	key, ok := issueOfBranch(p)
	if !ok || e.claimer() == nil {
		return prHandle
	}
	it := e.activeIssue(key)
	who, owner := e.ownerOf(key)
	switch {
	case it != nil && it.Foreign != nil:
		return prLeave // a claim that goes stale is asked about on the issue
	case it != nil && (e.login == "" || it.Takeover != ""):
		return prHandle
	case who == ownerUnknown:
		if it != nil && it.Worker == "" {
			e.St.AdoptWait[it.ID] = p.Number
		}
		e.askUnreadable(key, p.Number)
		return prLeave
	case who != ownerOther:
		return prHandle
	case e.claimAlive(owner):
		return prLeave
	}
	return prAsk
}

// askUnreadable asks once per outage about a PR that waits because the claims
// on its issue cannot be read.
func (e *Engine) askUnreadable(key string, pr int) {
	r := e.owners[key]
	if _, asked := e.St.UnreadableMsgs[key]; asked || r == nil || r.fails < claimReadTries {
		return
	}
	if e.St.UnreadableMsgs == nil {
		e.St.UnreadableMsgs = map[string]state.UnreadableMsg{}
	}
	m := e.msg(state.MsgQuestion, "supervisor", "", fmt.Sprintf(
		"The claims on issue #%s cannot be read (%v), so nobody here starts on its open PR #%d: another sup may be working on it. It is tried again by itself. "+
			"If that issue does not exist, start a review with `sup spawn reviewer --pr %d` or close the PR, then `sup ack <this id>`.",
		key, r.err, pr, pr), true)
	e.St.UnreadableMsgs[key] = state.UnreadableMsg{ID: m.ID, PR: pr}
}

func (e *Engine) settleUnreadable(key, why string) {
	q, ok := e.St.UnreadableMsgs[key]
	if !ok {
		return
	}
	delete(e.St.UnreadableMsgs, key)
	e.closeMsgs(why, func(m *state.Message) bool { return m.ID == q.ID })
}

// readBackoff: the claims failed to be read several times in a row, so a
// reviewer that waits for them is not tried on every pass.
func (e *Engine) readBackoff(key string) bool {
	r := e.owners[key]
	return r != nil && r.fails >= claimReadTries && e.Now().Sub(r.tried) < e.Cfg.Timing.OwnerCheck.Duration
}

// mayReview reads the claims once more right before a reviewer starts. The
// issue of an item of ours is claimed first if nobody holds it, or if it is
// being taken over. errSpawnCancelled: the issue is another sup's.
func (e *Engine) mayReview(ctx context.Context, p spawnPlan) error {
	key := issueToReview(&p.item)
	if key == "" {
		return nil
	}
	e.mu.Lock()
	known := e.login != ""
	e.mu.Unlock()
	if !known {
		return errNoLogin
	}
	_, is, err := e.issueClaims(ctx, e.claimer(), key)
	if err != nil {
		e.mu.Lock()
		e.askUnreadable(key, p.item.PR)
		e.mu.Unlock()
		return err
	}
	e.mu.Lock()
	holder, owner := e.ownerOf(key)
	wanted := e.wantedLocked(p.name, "reviewer")
	if it := e.St.Items[p.item.ID]; holder == ownerUs && it != nil && it.Kind == state.KindIssue && it.ClaimComment == 0 {
		it.ClaimComment, it.ClaimAgent, it.ClaimRole, it.ClaimSession, it.ClaimSynced = owner.CommentID, owner.Agent, owner.Role, owner.Session, false
	}
	e.mu.Unlock()
	switch {
	case !wanted:
		return errSpawnCancelled
	case holder == ownerUnknown:
		return errors.New("the claims on issue #" + key + " are not known")
	case holder == ownerOther && (p.item.Takeover == "" || owner.Instance != p.item.Takeover):
		e.logf("%s does not start: issue #%s is claimed by session %s (%s@%s)", p.name, key, owner.Session, owner.Team, owner.Host)
		return errSpawnCancelled
	case holder == ownerUs || p.item.Kind == state.KindPR || is.State == "closed":
		return nil
	}
	w := reviewClaimant(p)
	won, _, mine, err := e.claimIssue(ctx, key, w, p.item.Takeover, true)
	if err != nil {
		return err
	}
	if !won {
		return errSpawnCancelled
	}
	e.recordClaim(p.item.ID, w, mine, p.item.Takeover)
	e.mu.Lock()
	defer e.mu.Unlock()
	if it := e.St.Items[p.item.ID]; it != nil {
		it.Takeover = ""
	}
	return nil
}

func reviewClaimant(p spawnPlan) who {
	return who{p.name, cmp.Or(p.item.Role, "coder"), p.session, p.kind, p.model, p.effort}
}

func (e *Engine) recordClaim(itemID string, w who, comment int64, supersedes string) {
	if comment <= 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if it := e.St.Items[itemID]; it != nil {
		it.ClaimComment, it.ClaimAgent, it.ClaimRole, it.ClaimSession, it.LastBeat = comment, w.name, w.role, w.session, e.Now()
		it.ClaimSupersede, it.ClaimModel, it.ClaimSynced, it.ClaimCLI, it.ClaimEffort = supersedes, w.model, true, w.cli, w.effort
	}
}
