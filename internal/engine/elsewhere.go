package engine

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

const (
	claimReadTries = 3
	// a claim comment can land after we stopped waiting for it
	prClaimLanding = 10 * time.Minute
)

// trackerBudget bounds each batch of tracker calls: Poll and the heartbeats
// wait for the pass they run in.
var trackerBudget = 20 * time.Second

// claimReading is what the claims said on an issue that is no work of ours,
// but that an open PR or a dependency of ours points at.
type claimReading struct {
	pr    int // the PR it was read for: another one is reason to read again
	at    time.Time
	read  bool
	fails int
	other *tracker.Claim // another sup's claim, nil if there is none
}

// unknown: not read yet. An issue that stays unreadable may not exist.
func (r claimReading) unknown() bool { return !r.read && r.fails < claimReadTries }

func issueOfBranch(p tracker.PR) (string, bool) {
	if p.CrossRepo {
		return "", false
	}
	return strings.CutPrefix(p.HeadRef, "sup/issue-")
}

func (e *Engine) activeIssue(key string) *state.Item {
	if it := e.St.Items["issue-"+key]; it != nil && it.Active() {
		return it
	}
	return nil
}

// yields reports whether an external PR's item goes away once another sup
// turns out to work on its issue. One started by hand stays.
func yields(it *state.Item) bool {
	return it.Kind == state.KindPR && !it.Priority && it.Worker == ""
}

// unclearIssues returns the issues whose claims matter to us though they are
// no work of ours, each with the open PR that points at it (0: a dependency).
func (e *Engine) unclearIssues(prs []tracker.PR) map[string]int {
	keys, ours := map[string]int{}, map[int]bool{}
	for _, it := range e.St.Items {
		if !it.Active() {
			continue
		}
		if it.PR > 0 && !yields(it) {
			ours[it.PR] = true
		}
		for _, ref := range it.BlockedBy {
			if key, here := strings.CutPrefix(ref, "#"); here && e.activeIssue(key) == nil {
				keys[key] = 0
			}
		}
	}
	for _, p := range prs {
		key, ok := issueOfBranch(p)
		if !ok || p.Draft || ours[p.Number] || e.St.SeenPRs[prKey(p.Number)] {
			continue
		}
		if it := e.activeIssue(key); it == nil || it.Foreign == nil && it.Worker == "" {
			keys[key] = p.Number
		}
	}
	return keys
}

func (e *Engine) stillOnline(gen int) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return !e.offlineLocked() && e.offlineGen == gen
}

// readOtherClaims reads the tracker, so it runs without e.mu.
func (e *Engine) readOtherClaims(ctx context.Context, prs []tracker.PR) {
	cl := e.claimer()
	if cl == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, trackerBudget)
	defer cancel()
	e.mu.Lock()
	now, gen, self, known := e.Now(), e.offlineGen, e.St.Instance, e.login != ""
	readings := map[string]claimReading{}
	var due []string
	for key, pr := range e.unclearIssues(prs) {
		r, ok := e.otherClaims[key]
		if ok && pr != 0 && r.pr != pr {
			r, ok = claimReading{}, false
		}
		if ok {
			readings[key] = r
		}
		if !ok || r.unknown() || now.Sub(r.at) >= e.Cfg.Timing.OwnerCheck.Duration {
			r.pr = pr
			readings[key] = r
			due = append(due, key)
		}
	}
	e.mu.Unlock()
	slices.SortFunc(due, keyOrder)
	for _, key := range due {
		if !known || ctx.Err() != nil || !e.stillOnline(gen) {
			break
		}
		claims, _, err := e.issueClaims(ctx, cl, key)
		if ctx.Err() != nil {
			e.logf("reading the claims on issue #%s: out of time (next pass)", key)
			break
		}
		r := readings[key]
		r.at = now
		if err != nil {
			e.logf("reading the claims on issue #%s: %v", key, err)
			r.fails++
		} else {
			r.read, r.fails, r.other = true, 0, nil
			if owner, ok := tracker.Owner(claims, tracker.WorkerRole); ok && owner.Instance != self {
				r.other = &owner
			}
		}
		readings[key] = r
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.offlineLocked() && e.offlineGen == gen {
		e.otherClaims = readings
	}
}

func (e *Engine) claimAlive(beat, claimed time.Time) bool {
	if beat.IsZero() { // written by a version without heartbeats
		return e.Now().Sub(claimed) < e.Cfg.Timing.StaleClaim.Duration
	}
	return e.Now().Sub(beat) <= e.Cfg.Timing.HeartbeatTimeout.Duration
}

func (e *Engine) workedElsewhere(key string) bool {
	if it := e.activeIssue(key); it != nil {
		return it.Foreign != nil && e.claimAlive(it.Foreign.Beat, it.Foreign.At)
	}
	other := e.otherClaims[key].other
	return other != nil && e.claimAlive(other.BeatAt, other.At)
}

// prElsewhere reports whether an open PR no item of ours holds belongs to an
// issue another sup works on, or whether that is not known yet.
func (e *Engine) prElsewhere(p tracker.PR) bool {
	key, ok := issueOfBranch(p)
	if !ok || e.claimer() == nil || e.St.SeenPRs[prKey(p.Number)] {
		return false
	}
	r := e.otherClaims[key]
	it := e.activeIssue(key)
	switch {
	case it == nil:
		return r.unknown() || e.workedElsewhere(key)
	case it.Foreign != nil:
		return true // a claim that goes stale is asked about on the issue
	case it.Worker != "" || it.PR != 0 || it.Phase != state.PhaseQueued || it.Takeover != "" || e.login == "":
		return false
	case !r.read: // it is on the open list, so it can be read: wait
		e.adoptWait[it.ID] = p.Number
		return true
	case r.other != nil && e.claimAlive(r.other.BeatAt, r.other.At):
		e.leaveTo(it, *r.other)
		return true
	}
	return false
}

// yieldExternal drops an external PR's item if another sup works on its issue.
func (e *Engine) yieldExternal(ctx context.Context, it *state.Item) bool {
	if it.ForIssue == "" || !yields(it) || !e.workedElsewhere(it.ForIssue) {
		return false
	}
	e.logf("%s: issue #%s is claimed by another sup; leaving the PR to it", it.ID, it.ForIssue)
	if rv := e.St.Agents[it.Reviewer]; rv != nil {
		e.release(ctx, rv, "issue claimed by another sup")
		e.msg(state.MsgFYI, "supervisor", "", fmt.Sprintf("PR #%d belongs to issue #%s, which another supervisor has claimed. Our reviewer on it was released.", it.PR, it.ForIssue), false)
	}
	e.closeMsgs("another sup works on it", func(m *state.Message) bool { return m.ItemID == it.ID && m.NeedsReply })
	delete(e.St.Items, it.ID)
	return true
}

// checkExternal reads the claims again right before a reviewer starts on an
// external PR, and reports whether the start goes on.
func (e *Engine) checkExternal(ctx context.Context, p spawnPlan, prevPhase string) bool {
	key := p.item.ForIssue
	claims, _, err := e.issueClaims(ctx, e.claimer(), key)
	e.mu.Lock()
	r := e.otherClaims[key]
	if err == nil {
		r = claimReading{pr: p.item.PR, at: e.Now(), read: true}
		if owner, ok := tracker.Owner(claims, tracker.WorkerRole); ok && owner.Instance != e.St.Instance {
			r.other = &owner
		}
		if e.otherClaims == nil {
			e.otherClaims = map[string]claimReading{}
		}
		e.otherClaims[key] = r
	}
	elsewhere := e.workedElsewhere(key)
	e.mu.Unlock()
	switch {
	case elsewhere:
		e.deferSpawn(p.name, prevPhase, "")
		e.mu.Lock()
		if it := e.St.Items[p.item.ID]; it != nil {
			e.yieldExternal(ctx, it)
		}
		e.save()
		e.mu.Unlock()
		return false
	case err != nil && (r.read || r.unknown()):
		e.deferSpawn(p.name, prevPhase, "claim check failed: "+err.Error())
		return false
	}
	return true
}

// holdIssue makes sure the issue is ours before a reviewer starts on its PR.
// A PR can be ours to review without a claim: adopted by its branch name, or
// taken over.
func (e *Engine) holdIssue(ctx context.Context, p spawnPlan) (held bool, owner tracker.Claim, err error) {
	e.mu.Lock()
	known := e.login != ""
	e.mu.Unlock()
	if !known {
		return false, tracker.Claim{}, errNoLogin
	}
	claims, is, err := e.issueClaims(ctx, e.claimer(), p.item.Key)
	if err != nil {
		return false, tracker.Claim{}, err
	}
	owner, owned := tracker.Owner(claims, tracker.WorkerRole)
	switch {
	case owned && owner.Instance == e.St.Instance:
		e.mu.Lock()
		if it := e.St.Items[p.item.ID]; it != nil && it.ClaimComment == 0 {
			it.ClaimComment, it.ClaimAgent, it.ClaimRole, it.ClaimSession, it.ClaimSynced = owner.CommentID, owner.Agent, owner.Role, owner.Session, false
		}
		e.mu.Unlock()
		return true, owner, nil
	case owned && owner.Instance != p.item.Takeover:
		return false, owner, nil
	case is.State == "closed":
		return true, tracker.Claim{}, nil
	}
	w := who{p.name, cmp.Or(p.item.Role, "coder"), p.session, p.kind, p.model, p.effort}
	won, owner, mine, err := e.claimIssue(ctx, p.item.Key, w, p.item.Takeover, true)
	if won {
		e.recordClaim(p.item.ID, w, mine, p.item.Takeover)
		e.mu.Lock()
		if it := e.St.Items[p.item.ID]; it != nil {
			it.Takeover = ""
		}
		e.mu.Unlock()
	}
	return won, owner, err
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

func (e *Engine) lostReview(ctx context.Context, name, prevPhase, itemID string, owner tracker.Claim) {
	e.logf("spawn %s cancelled: issue claimed by session %s (%s@%s)", name, owner.Session, owner.Team, owner.Host)
	e.deferSpawn(name, prevPhase, "")
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	it := e.St.Items[itemID]
	if it == nil || !it.Active() || it.Foreign != nil {
		return
	}
	if it.Worker != "" || it.WorkerParked || len(it.WorkerSessions) > 0 {
		e.supersededBy(ctx, it, owner)
		return
	}
	// their PR, adopted by its branch name: linked again if the issue comes back to us
	it.PR, it.Phase = 0, state.PhaseQueued
	e.leaveTo(it, owner)
}

// startPRClaim records a reviewer's claim before it is posted. It stays "in
// flight" until the post returned: until then nobody can tell from the
// comments whether there is a claim to take back.
func (e *Engine) startPRClaim(pr int, w who, note string) (tracker.Claim, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.wantedLocked(w.name, "reviewer") {
		return tracker.Claim{}, false
	}
	if e.St.PRClaims == nil {
		e.St.PRClaims = map[string]state.PRClaim{}
	}
	if e.prClaiming == nil {
		e.prClaiming = map[string]bool{}
	}
	e.St.PRClaims[w.name], e.prClaiming[w.name] = state.PRClaim{PR: pr, Session: w.session, At: e.Now()}, true
	e.save()
	return e.claimWith(w, "active", note, ""), true
}

func (e *Engine) prClaimPosted(agent string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.prClaiming, agent)
}

// settlePRClaims takes back the claims of reviewers that are gone. An entry
// goes only once a read shows its claim released. It runs without e.mu.
func (e *Engine) settlePRClaims(ctx context.Context) {
	cl := e.claimer()
	if cl == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, trackerBudget)
	defer cancel()
	e.mu.Lock()
	gen, login, due := e.offlineGen, e.codeLogin, map[string]state.PRClaim{}
	for agent, c := range e.St.PRClaims {
		if e.St.Agents[agent] == nil && !e.prClaiming[agent] {
			due[agent] = c
		}
	}
	e.mu.Unlock()
	for agent, c := range due {
		if ctx.Err() != nil || !e.stillOnline(gen) {
			return
		}
		settled, err := e.settlePRClaim(ctx, cl, c, login, gen)
		if err != nil {
			e.logf("settle claim of %s on PR #%d: %v (next time)", agent, c.PR, err)
		}
		if settled {
			e.mu.Lock()
			delete(e.St.PRClaims, agent)
			e.save()
			e.mu.Unlock()
		}
	}
}

func (e *Engine) settlePRClaim(ctx context.Context, cl tracker.Claimer, rec state.PRClaim, login string, gen int) (settled bool, err error) {
	key := prKey(rec.PR)
	cs, err := cl.Comments(ctx, "pr", key)
	if err != nil {
		return false, err
	}
	for _, cm := range cs {
		claims := tracker.ParseClaims([]tracker.Comment{cm})
		if len(claims) == 0 || login != "" && cm.Author != "" && !strings.EqualFold(cm.Author, login) {
			continue
		}
		c := claims[0]
		if c.Instance != e.St.Instance || c.Role != "reviewer" || c.Session != rec.Session {
			continue
		}
		released := c
		released.State, released.Note = "released", "This review session has ended."
		body, ours := tracker.ReplaceClaim(cm.Body, c, released)
		switch {
		case !ours:
			continue
		case c.State == "released":
			return true, nil
		case !e.stillOnline(gen):
			return false, nil
		}
		return false, cl.EditComment(ctx, "pr", key, cm.ID, body)
	}
	return e.Now().Sub(rec.At) > prClaimLanding, nil
}
