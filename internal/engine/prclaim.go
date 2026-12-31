package engine

import (
	"context"
	"strings"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// A claim comment can land after we stopped waiting for it.
const prClaimLanding = 10 * time.Minute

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
		e.mu.Lock()
		if settled && !e.offlineLocked() && e.offlineGen == gen && e.St.PRClaims[agent] == c {
			delete(e.St.PRClaims, agent)
			e.save()
		}
		e.mu.Unlock()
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
