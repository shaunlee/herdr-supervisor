package engine

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

const claimReadTries = 3

// claimReading is what the claims said on an issue that is no work of ours,
// but that an open PR or a dependency of ours points at.
type claimReading struct {
	at    time.Time
	fails int
	other *tracker.Claim // another sup's claim, nil if there is none
}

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

func (e *Engine) unclearIssues(prs []tracker.PR) map[string]bool {
	keys, linked := map[string]bool{}, map[int]bool{}
	for _, it := range e.St.Items {
		if !it.Active() {
			continue
		}
		linked[it.PR] = true
		for _, ref := range it.BlockedBy {
			if key, here := strings.CutPrefix(ref, "#"); here && e.activeIssue(key) == nil {
				keys[key] = true
			}
		}
	}
	for _, p := range prs {
		key, ok := issueOfBranch(p)
		if !ok || p.Draft || linked[p.Number] || e.St.SeenPRs[prKey(p.Number)] {
			continue
		}
		if it := e.activeIssue(key); it == nil || it.Foreign == nil && it.Worker == "" {
			keys[key] = true
		}
	}
	return keys
}

// readOtherClaims reads the tracker, so it runs without e.mu.
func (e *Engine) readOtherClaims(ctx context.Context, prs []tracker.PR) {
	cl := e.claimer()
	if cl == nil {
		return
	}
	e.mu.Lock()
	now, self, keys := e.Now(), e.St.Instance, e.unclearIssues(prs)
	readings := map[string]claimReading{}
	var due []string
	for key := range keys {
		r, ok := e.otherClaims[key]
		if ok {
			readings[key] = r
		}
		if !ok || r.fails > 0 || now.Sub(r.at) >= e.Cfg.Timing.OwnerCheck.Duration {
			due = append(due, key)
		}
	}
	known := e.login != ""
	e.mu.Unlock()
	slices.SortFunc(due, keyOrder)
	for _, key := range due {
		if !known {
			break
		}
		claims, _, err := e.issueClaims(ctx, cl, key)
		if err != nil {
			e.logf("reading the claims on issue #%s: %v", key, err)
			r := readings[key]
			r.fails++
			readings[key] = r
			continue
		}
		r := claimReading{at: now}
		if owner, ok := tracker.Owner(claims, tracker.WorkerRole); ok && owner.Instance != self {
			r.other = &owner
		}
		readings[key] = r
	}
	e.mu.Lock()
	e.otherClaims = readings
	e.mu.Unlock()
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

// prElsewhere reports whether an open PR belongs to an issue another sup works
// on, or whether that is not known yet.
func (e *Engine) prElsewhere(p tracker.PR) bool {
	key, ok := issueOfBranch(p)
	if !ok || e.claimer() == nil || e.St.SeenPRs[prKey(p.Number)] {
		return false
	}
	r, read := e.otherClaims[key]
	it := e.activeIssue(key)
	if it == nil {
		if !read || r.at.IsZero() && r.fails < claimReadTries {
			return true
		}
		return e.workedElsewhere(key)
	}
	if it.Foreign != nil {
		return true // a claim that goes stale is asked about on the issue
	}
	if r.other == nil || !e.claimAlive(r.other.BeatAt, r.other.At) || it.Takeover == r.other.Instance ||
		it.Worker != "" || it.PR != 0 || it.Phase != state.PhaseQueued {
		return false
	}
	e.leaveTo(it, *r.other)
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

// settlePRClaims takes back our claims on PRs no reviewer of ours is on any
// more. An entry goes only once a later read shows no active claim.
func (e *Engine) settlePRClaims(ctx context.Context) {
	cl := e.claimer()
	if cl == nil || len(e.St.PRClaims) == 0 {
		return
	}
	reviewed := map[int]bool{}
	for _, it := range e.St.Items {
		if e.St.Agents[it.Reviewer] != nil {
			reviewed[it.PR] = true
		}
	}
	for pr := range e.St.PRClaims {
		if reviewed[pr] {
			continue
		}
		key := prKey(pr)
		cs, err := cl.Comments(ctx, "pr", key)
		if err != nil {
			e.logf("settle claim PR #%d: %v (next time)", pr, err)
			continue
		}
		active := false
		for _, c := range tracker.ParseClaims(cs) {
			if c.Instance != e.St.Instance || c.Role != "reviewer" || c.State != "active" ||
				e.codeLogin != "" && c.Login != "" && !strings.EqualFold(c.Login, e.codeLogin) {
				continue
			}
			active = true
			c.State, c.Note = "released", "This review session has ended."
			if err := cl.EditComment(ctx, "pr", key, c.CommentID, tracker.FormatClaim(c)); err != nil {
				e.logf("settle claim PR #%d: release: %v (next time)", pr, err)
			}
		}
		if !active {
			delete(e.St.PRClaims, pr)
		}
	}
}
