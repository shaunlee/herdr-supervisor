package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/registry"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

const (
	whoamiRetry  = time.Minute
	beatChoosing = "choosing"
)

var (
	errNoLogin      = errors.New("own tracker login unknown (whoami failed); claims cannot be verified yet")
	claimRetryDelay = 2 * time.Second
)

type who struct {
	name, role, session string
	cli, model, effort  string
}

type assignedError struct{ who string }
type unconfirmedError struct{ err error }
type assignError struct {
	what string
	err  error
}

func (a *assignedError) Error() string { return "issue is assigned to " + a.who }
func (u *unconfirmedError) Error() string {
	return fmt.Sprintf("claim posted but not confirmed: %v", u.err)
}
func (a *assignError) Error() string {
	return fmt.Sprintf("could not assign %s to this account: %v", a.what, a.err)
}

func (e *Engine) claimer() tracker.Claimer {
	if !e.Cfg.Policy.Claims {
		return nil
	}
	c, _ := e.Tracker.(tracker.Claimer)
	return c
}

func (e *Engine) claimFor(agent, role, session, st, note, supersedes string) tracker.Claim {
	return tracker.Claim{Instance: e.St.Instance, Host: e.Host, Team: e.Cfg.Team, Agent: agent, Role: role,
		Session: session, State: st, Note: note, Supersedes: supersedes}
}

func (e *Engine) claimWith(w who, st, note, supersedes string) tracker.Claim {
	c := e.claimFor(w.name, w.role, w.session, st, note, supersedes)
	c.CLI, c.Model, c.Effort = w.cli, w.model, w.effort
	return c
}

func (e *Engine) issueClaims(ctx context.Context, cl tracker.Claimer, key string) ([]tracker.Claim, tracker.Issue, error) {
	for {
		e.mu.Lock()
		if e.St.Offline {
			e.mu.Unlock()
			return nil, tracker.Issue{}, errSpawnCancelled
		}
		ticket, gen := e.startOwnerRead(key)
		e.mu.Unlock()
		claims, is, err := e.fetchClaims(ctx, cl, key)
		e.mu.Lock()
		online, current := e.offlineGen == gen, e.recordOwner(key, ticket, gen, claims, err)
		e.mu.Unlock()
		switch {
		case !online:
			return nil, tracker.Issue{}, errSpawnCancelled
		case err != nil || current:
			return claims, is, err
		} // a read that started later has finished: this one is out of date
	}
}

func (e *Engine) fetchClaims(ctx context.Context, cl tracker.Claimer, key string) ([]tracker.Claim, tracker.Issue, error) {
	var (
		cs   []tracker.Comment
		cerr error
		is   tracker.Issue
		ierr error
		wg   sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		cs, cerr = cl.Comments(ctx, "issue", key)
	}()
	go func() {
		defer wg.Done()
		is, ierr = e.Tracker.GetIssue(ctx, key)
	}()
	wg.Wait()
	if cerr != nil {
		return nil, tracker.Issue{}, cerr
	}
	if ierr != nil {
		return nil, tracker.Issue{}, ierr
	}
	e.mu.Lock()
	login, self := e.login, e.St.Instance
	e.mu.Unlock()
	trusted := map[string]bool{}
	for _, a := range e.Cfg.Tracker.ClaimAuthors {
		trusted[strings.ToLower(a)] = true
	}
	if login != "" {
		for _, a := range is.Assignees {
			trusted[strings.ToLower(a)] = true
		}
	}
	return tracker.TrustClaims(tracker.ParseClaims(cs), self, login, func(l string) bool { return trusted[strings.ToLower(l)] }), is, nil
}

func (e *Engine) whoami(ctx context.Context) {
	w, ok := e.Tracker.(interface {
		Whoami(context.Context) (string, error)
	})
	if !ok {
		return
	}
	e.mu.Lock()
	needLogin, needCode := e.claimer() != nil && e.login == "", e.codeLogin == ""
	due := (needLogin || needCode) && (e.lastWhoami.IsZero() || e.Now().Sub(e.lastWhoami) >= whoamiRetry)
	if due {
		e.lastWhoami = e.Now()
	}
	e.mu.Unlock()
	if !due {
		return
	}
	login, code := "", ""
	ch, jira := e.Tracker.(interface {
		CodeWhoami(context.Context) (string, error)
	})
	if needLogin || (needCode && !jira) {
		if l, err := w.Whoami(ctx); err != nil {
			e.logf("whoami: %v", err)
		} else {
			if needLogin {
				login = l
			}
			if !jira {
				code = l
			}
		}
	}
	if needCode && jira {
		c, err := ch.CodeWhoami(ctx)
		if err != nil {
			e.logf("code host whoami: %v (retrying in %s)", err, whoamiRetry)
		}
		code = c
	}
	e.mu.Lock()
	e.login, e.codeLogin = cmp.Or(login, e.login), cmp.Or(code, e.codeLogin)
	e.mu.Unlock()
}

func (e *Engine) foreignPR(p tracker.PR, strict bool) string {
	switch {
	case p.CrossRepo:
		return fmt.Sprintf("PR #%d comes from a fork", p.Number)
	case e.codeLogin != "" && p.Author != "" && !strings.EqualFold(p.Author, e.codeLogin):
		return fmt.Sprintf("PR #%d was opened by %s, not by this account (%s)", p.Number, p.Author, e.codeLogin)
	case strict && (e.codeLogin == "" || p.Author == ""):
		return fmt.Sprintf("PR #%d: its author cannot be verified (own login unknown)", p.Number)
	}
	return ""
}

func (e *Engine) claimIssue(ctx context.Context, key string, w who, supersedes string, explicit bool) (bool, tracker.Claim, int64, error) {
	cl := e.claimer()
	if cl == nil {
		return true, tracker.Claim{}, 0, nil
	}
	e.mu.Lock()
	known, gen := e.login != "", e.offlineGen
	e.mu.Unlock()
	if !known {
		return false, tracker.Claim{}, 0, errNoLogin
	}
	claims, is, err := e.issueClaims(ctx, cl, key)
	if err != nil {
		return false, tracker.Claim{}, 0, err
	}
	if is.State == "closed" {
		return false, tracker.Claim{}, 0, errSpawnCancelled
	}
	if owner, ok := tracker.Owner(claims, tracker.WorkerRole); ok && owner.Instance != e.St.Instance && owner.Instance != supersedes {
		return false, owner, 0, nil
	}
	if !explicit {
		e.mu.Lock()
		busy, who := e.assignedElsewhere(is)
		e.mu.Unlock()
		if busy {
			return false, tracker.Claim{}, 0, &assignedError{who}
		}
	}
	if !e.stillAssigned(w.name) {
		return false, tracker.Claim{}, 0, errSpawnCancelled
	}
	if err := cl.Assign(ctx, "issue", key); err != nil {
		return false, tracker.Claim{}, 0, &assignError{"issue #" + key, err}
	}
	e.mu.Lock()
	c := e.claimWith(w, "active", "", supersedes)
	c.Beat, c.Status = e.Now().UTC().Format(time.RFC3339), "working"
	e.mu.Unlock()
	if !e.stillAssigned(w.name) {
		return false, tracker.Claim{}, 0, errSpawnCancelled
	}
	e.mu.Lock()
	e.settleLater(key, "")
	e.save()
	e.mu.Unlock()
	if err := cl.Comment(ctx, "issue", key, tracker.FormatClaim(c)); err != nil {
		return false, tracker.Claim{}, 0, err
	}
	var lastErr error
	for try := 0; try < 3; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return false, tracker.Claim{}, 0, ctx.Err()
			case <-time.After(claimRetryDelay):
			}
		}
		if e.sameNetwork(gen) {
			claims, is, err = e.issueClaims(ctx, cl, key)
		}
		if !e.sameNetwork(gen) { // our claim is settled once sup is online
			return false, tracker.Claim{}, 0, errSpawnCancelled
		}
		if err != nil {
			lastErr = err
			continue
		}
		if is.State == "closed" {
			return false, tracker.Claim{}, 0, errSpawnCancelled
		}
		if owner, ok := tracker.Owner(claims, tracker.WorkerRole); ok && owner.Instance != e.St.Instance {
			rel := e.claimFor(w.name, w.role, w.session, "released", fmt.Sprintf("Lost a simultaneous claim to session `%s`; backing off.", owner.Session), "")
			_ = cl.Comment(ctx, "issue", key, tracker.FormatClaim(rel))
			return false, owner, 0, nil
		}
		for _, x := range claims {
			if x.Instance == e.St.Instance && x.Session == w.session && x.CommentID != 0 {
				return true, tracker.Claim{}, x.CommentID, nil
			}
		}
		lastErr = fmt.Errorf("our claim comment is not listed yet")
	}
	return false, tracker.Claim{}, 0, &unconfirmedError{lastErr}
}

type heartbeat struct {
	itemID, key    string
	id             int64
	claim          tracker.Claim
	sync           bool
	prevBeat, beat time.Time
}

func underWay(status string) bool { return status == "working" || status == beatChoosing }

func (e *Engine) Heartbeats(ctx context.Context) {
	e.mu.Lock()
	off := e.offlineLocked()
	e.mu.Unlock()
	if !off {
		e.heartbeats(ctx)
	}
}

func (e *Engine) heartbeats(ctx context.Context) {
	cl := e.claimer()
	if cl == nil {
		return
	}
	e.mu.Lock()
	now, gen := e.Now(), e.offlineGen
	var hbs []heartbeat
	for _, it := range e.St.SortedItems() {
		if it.Kind != state.KindIssue || !it.Active() || it.Foreign != nil || it.ClaimComment == 0 ||
			now.Sub(it.LastBeat) < e.Cfg.Timing.Heartbeat.Duration || e.St.OwnerWait[it.ID] {
			continue
		}
		status := "waiting"
		if a := e.St.Agents[it.Worker]; a != nil && a.Ready {
			status = "working"
		} else if a := e.St.Agents[it.Reviewer]; a != nil && a.Ready {
			status = "working"
		}
		if it.Phase == state.PhaseChoosing {
			status = beatChoosing
		}
		if it.Held {
			status = "held"
		}
		c := e.claimWith(who{it.ClaimAgent, it.ClaimRole, it.ClaimSession, it.ClaimCLI, it.ClaimModel, it.ClaimEffort}, "active", "", it.ClaimSupersede)
		c.Beat, c.Status = now.UTC().Format(time.RFC3339), status
		hbs = append(hbs, heartbeat{it.ID, it.Key, it.ClaimComment, c, !it.ClaimSynced, it.LastBeat, now})
		it.LastBeat = now
	}
	e.mu.Unlock()
	for _, hb := range hbs {
		if hb.sync && !e.syncClaim(ctx, cl, &hb) {
			continue
		}
		if m := sessionModel(hb.claim.Session); m != "" && m != hb.claim.Model {
			hb.claim.Model = m
			e.mu.Lock()
			if it := e.St.Items[hb.itemID]; it != nil {
				it.ClaimModel = m
			}
			e.mu.Unlock()
		}
		e.mu.Lock()
		it := e.St.Items[hb.itemID]
		skip := e.St.Offline || e.offlineGen != gen || e.St.OwnerWait[hb.itemID] ||
			it == nil || !it.Active() || it.Foreign != nil || it.ClaimComment != hb.id
		if skip && it != nil && it.LastBeat.Equal(hb.beat) {
			it.LastBeat = hb.prevBeat
		}
		e.mu.Unlock()
		if !skip {
			if err := cl.EditComment(ctx, "issue", hb.key, hb.id, tracker.FormatClaim(hb.claim)); err != nil {
				e.logf("heartbeat issue #%s: %v", hb.key, err)
			}
		}
	}
}

func (e *Engine) syncClaim(ctx context.Context, cl tracker.Claimer, hb *heartbeat) bool {
	cs, err := cl.Comments(ctx, "issue", hb.key)
	if err != nil {
		e.logf("heartbeat issue #%s: reading our claim: %v (retrying later)", hb.key, err)
		return false
	}
	var cur *tracker.Claim
	for _, c := range tracker.ParseClaims(cs) {
		if c.CommentID == hb.id {
			cur = &c
		}
	}
	if cur == nil || cur.Instance != e.St.Instance {
		e.logf("heartbeat issue #%s: claim comment %d is not ours any more; not editing it", hb.key, hb.id)
		e.mu.Lock()
		if it := e.St.Items[hb.itemID]; it != nil && it.ClaimComment == hb.id {
			it.ClaimComment = 0
		}
		e.mu.Unlock()
		return false
	}
	hb.claim.Supersedes = cmp.Or(hb.claim.Supersedes, cur.Supersedes)
	hb.claim.Model = cmp.Or(hb.claim.Model, cur.Model)
	hb.claim.CLI = cmp.Or(hb.claim.CLI, cur.CLI)
	hb.claim.Effort = cmp.Or(hb.claim.Effort, cur.Effort)
	e.mu.Lock()
	if it := e.St.Items[hb.itemID]; it != nil && it.ClaimComment == hb.id {
		it.ClaimSupersede, it.ClaimModel, it.ClaimSynced = hb.claim.Supersedes, hb.claim.Model, true
		it.ClaimCLI, it.ClaimEffort = hb.claim.CLI, hb.claim.Effort
	}
	e.mu.Unlock()
	return true
}

func prKey(pr int) string { return strconv.Itoa(pr) }

func (e *Engine) claimPR(ctx context.Context, pr int, w who, note string) error {
	cl := e.claimer()
	if cl == nil || pr <= 0 {
		return nil
	}
	key := prKey(pr)
	if !e.stillWanted(w.name, "reviewer") {
		return errSpawnCancelled
	}
	if err := cl.Assign(ctx, "pr", key); err != nil {
		return &assignError{"PR #" + key, err}
	}
	w.model = claimModel(w.session, w.model)
	c, ok := e.startPRClaim(pr, w, note)
	if !ok {
		return errSpawnCancelled
	}
	defer e.prClaimPosted(w.name)
	if err := cl.Comment(ctx, "pr", key, tracker.FormatClaim(c)); err != nil {
		return fmt.Errorf("claim comment on PR #%d: %v", pr, err)
	}
	return nil
}

func (e *Engine) releaseIssueClaim(ctx context.Context, it *state.Item, note string) {
	cl := e.claimer()
	if cl == nil || it.Kind != state.KindIssue {
		return
	}
	e.settleLater(it.Key, note)
	c := e.claimFor("supervisor", "coordinator", "", "released", note, "")
	if err := cl.Comment(ctx, "issue", it.Key, tracker.FormatClaim(c)); err != nil {
		e.logf("release claim issue #%s: %v (settled later)", it.Key, err)
	}
}

func (e *Engine) settleLater(key, note string) {
	if e.St.ClaimSettle == nil {
		e.St.ClaimSettle = map[string]string{}
	}
	if _, ok := e.St.ClaimSettle[key]; !ok || note != "" {
		e.St.ClaimSettle[key] = note
	}
}

func (e *Engine) settleClaims(ctx context.Context) {
	cl := e.claimer()
	if cl == nil || len(e.St.ClaimSettle) == 0 {
		return
	}
	oursKeys := make(map[string]bool, len(e.St.Items))
	for _, it := range e.St.Items {
		if it.Kind == state.KindIssue && it.Active() && it.Foreign == nil {
			oursKeys[it.Key] = true
		}
	}
	for _, key := range slices.Sorted(maps.Keys(e.St.ClaimSettle)) {
		if oursKeys[key] {
			continue
		}
		cs, err := cl.Comments(ctx, "issue", key)
		if err != nil {
			e.logf("settle claim issue #%s: %v (next time)", key, err)
			continue
		}
		var mine *tracker.Claim
		for _, c := range tracker.ParseClaims(cs) {
			if c.Instance == e.St.Instance && tracker.WorkerRole(c.Role) {
				c := c
				mine = &c
			}
		}
		if mine == nil || mine.State != "active" {
			delete(e.St.ClaimSettle, key)
			continue
		}
		rel := e.claimFor("supervisor", "coordinator", "", "released", cmp.Or(e.St.ClaimSettle[key], "This team no longer works on this issue."), "")
		if err := cl.Comment(ctx, "issue", key, tracker.FormatClaim(rel)); err != nil {
			e.logf("settle claim issue #%s: release: %v (next time)", key, err)
			continue
		}
		e.logf("claim on issue #%s still read active: released (checked again next time)", key)
	}
}

func toForeign(c tracker.Claim, now time.Time) *state.ForeignClaim {
	return &state.ForeignClaim{Instance: c.Instance, Host: c.Host, Team: c.Team, Login: c.Login, Agent: c.Agent,
		Session: c.Session, At: c.At, Beat: c.BeatAt, Status: c.Status, Since: now}
}

func describeForeign(f *state.ForeignClaim) string {
	return fmt.Sprintf("agent `%s` (session %s) of team %s on host %s, account %s, claimed %s",
		f.Agent, f.Session, f.Team, f.Host, f.Login, f.At.Format(time.RFC3339))
}

func (e *Engine) assignedElsewhere(is tracker.Issue) (bool, string) {
	if len(is.Assignees) == 0 || e.claimer() == nil {
		return false, ""
	}
	if e.login == "" {
		return true, strings.Join(is.Assignees, ",") + " (own login unknown)"
	}
	for _, a := range is.Assignees {
		if !strings.EqualFold(a, e.login) {
			return true, a
		}
	}
	return false, ""
}

type claimCheck struct {
	itemID, key           string
	foreign               bool
	wasForeign, wasWorker string
	updated               time.Time
	err                   error
}

func (e *Engine) ClaimChecks(ctx context.Context) {
	e.mu.Lock()
	off := e.offlineLocked()
	e.mu.Unlock()
	if !off {
		e.claimChecks(ctx)
	}
}

func (e *Engine) claimChecks(ctx context.Context) (verified map[string]bool, why string) {
	verified = map[string]bool{}
	cl := e.claimer()
	if cl == nil {
		return verified, ""
	}
	e.mu.Lock()
	if e.login == "" {
		e.mu.Unlock()
		return verified, "the tracker login is not known yet"
	}
	now, gen := e.Now(), e.offlineGen
	var checks []*claimCheck
	for _, it := range e.St.SortedItems() {
		key := issueToReview(it)
		if key == "" || !it.Active() {
			continue
		}
		switch {
		case it.Foreign != nil && now.Sub(it.OwnerChecked) >= time.Minute:
			checks = append(checks, &claimCheck{itemID: it.ID, key: it.Key, foreign: true, wasForeign: it.Foreign.Instance})
			it.OwnerChecked = now
		case it.Foreign == nil && now.Sub(it.OwnerChecked) >= e.Cfg.Timing.OwnerCheck.Duration && (e.workingOn(it) || e.St.OwnerWait[it.ID]):
			checks = append(checks, &claimCheck{itemID: it.ID, key: key, wasWorker: it.Worker + "\x00" + it.Reviewer})
			it.OwnerChecked = now
		}
	}
	e.mu.Unlock()
	if len(checks) == 0 {
		return verified, ""
	}
	for _, c := range checks {
		if !e.sameNetwork(gen) {
			break
		}
		_, is, err := e.issueClaims(ctx, cl, c.key)
		if err != nil {
			c.err, why = err, err.Error()
			continue
		}
		c.updated = is.Updated
	}
	var teams []registry.Team
	if e.Teams != nil {
		teams = e.Teams()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	if e.offlineGen != gen {
		return verified, "sup went offline meanwhile"
	}
	for _, c := range checks {
		it := e.St.Items[c.itemID]
		if it == nil || c.err != nil || !it.Active() || (c.foreign && (it.Foreign == nil || it.Foreign.Instance != c.wasForeign)) {
			continue
		}
		if !c.foreign && (it.Foreign != nil || it.Worker+"\x00"+it.Reviewer != c.wasWorker) {
			it.OwnerChecked = time.Time{}
			continue
		}
		holder, owner := e.ownerOf(c.key)
		if holder == ownerUnknown {
			continue
		}
		verified[c.itemID] = true
		delete(e.St.OwnerWait, c.itemID)
		if !c.foreign {
			if holder == ownerOther && it.Kind == state.KindPR {
				e.leaveExternal(ctx, it)
			} else if holder == ownerOther {
				e.supersededBy(ctx, it, owner)
			}
			continue
		}
		if holder != ownerOther {
			it.Foreign = nil
			e.msg(state.MsgFYI, "supervisor", it.ID, fmt.Sprintf("The other claim on issue #%s was released; dispatching it here.", it.Key), false)
			e.Kick()
			continue
		}
		if it.Foreign.Instance != owner.Instance {
			it.Foreign = toForeign(owner, now)
		}
		it.Foreign.Beat, it.Foreign.Status = owner.BeatAt, owner.Status
		e.judgeForeign(it, owner, c.updated, teams, now)
	}
	return verified, why
}

func (e *Engine) workingOn(it *state.Item) bool {
	for _, n := range []string{it.Worker, it.Reviewer} {
		if a := e.St.Agents[n]; a != nil && a.Ready {
			return true
		}
	}
	return it.WorkerParked && it.Worker == "" && it.Reviewer == ""
}

func (e *Engine) supersededBy(ctx context.Context, it *state.Item, owner tracker.Claim) {
	e.logf("%s taken over by %s@%s (%s)", it.ID, owner.Team, owner.Host, owner.Instance)
	e.handOverRecords(it)
	for _, n := range []string{it.Worker, it.Reviewer} {
		if a := e.St.Agents[n]; a != nil {
			e.release(ctx, a, "claim superseded")
		}
	}
	it.Worker, it.Reviewer, it.WorkerParked, it.Phase, it.Foreign = "", "", false, state.PhaseQueued, toForeign(owner, e.Now())
	e.msg(state.MsgFYI, "supervisor", it.ID, fmt.Sprintf(
		"Issue #%s was taken over by %s. Our workers on it were released (the branch is kept). It stays with them unless their claim goes stale.",
		it.Key, describeForeign(it.Foreign)), false)
}

func (e *Engine) judgeForeign(it *state.Item, owner tracker.Claim, updated time.Time, teams []registry.Team, now time.Time) {
	f := it.Foreign
	var peer *registry.Team
	for i := range teams {
		if teams[i].Instance == owner.Instance {
			peer = &teams[i]
		}
	}
	if peer != nil && peer.Alive && slices.Contains(peer.Working, it.ID) {
		f.Since = now
		return
	}
	sameAccount := owner.Login == "" || e.login == "" || strings.EqualFold(owner.Login, e.login)
	ownAccount := owner.Login != "" && e.login != "" && strings.EqualFold(owner.Login, e.login)
	hbTimeout := e.Cfg.Timing.HeartbeatTimeout.Duration
	freshWorking := !owner.BeatAt.IsZero() && now.Sub(owner.BeatAt) <= hbTimeout && underWay(owner.Status)
	if owner.Host == e.Host && peer == nil && ownAccount && !freshWorking {
		it.Takeover, it.Foreign, it.Priority = owner.Instance, nil, true
		e.msg(state.MsgFYI, "supervisor", it.ID, fmt.Sprintf(
			"Issue #%s was claimed by %s, but that sup instance is not running on this host. Taking it over (the new claim supersedes the old one).",
			it.Key, describeForeign(toForeign(owner, now))), false)
		e.Kick()
		return
	}
	key, who := "foreign-"+it.ID, "the same account on another machine"
	if !sameAccount {
		who = "another person (" + owner.Login + ")"
	}
	advice := fmt.Sprintf("If that work is abandoned, take it over with `sup takeover %s \"reason\"`; otherwise `sup ack <this id>`.", it.ID)
	if e.Cfg.Policy.Mode == "team" && !sameAccount {
		advice = fmt.Sprintf("This is another person's claim in team mode: check with them (or escalate) before `sup takeover %s`.", it.ID)
	}
	stale := e.Cfg.Timing.StaleClaim.Duration
	if !owner.BeatAt.IsZero() {
		age := now.Sub(owner.BeatAt)
		switch {
		case age <= hbTimeout && underWay(owner.Status):
			f.Since = now
			delete(e.St.Notices, key)
		case age <= hbTimeout:
			if now.Sub(f.Since) >= stale {
				e.notice(key, stale, state.MsgQuestion, it.ID, fmt.Sprintf(
					"Issue #%s is claimed by %s (%s). Its sup is alive (heartbeat %s ago) but reports %q, with no agent working on it for %s. %s",
					it.Key, describeForeign(f), who, age.Round(time.Minute), owner.Status, now.Sub(f.Since).Round(time.Minute), advice), true)
			}
		default:
			e.notice(key, stale, state.MsgQuestion, it.ID, fmt.Sprintf(
				"Issue #%s is claimed by %s (%s), but its heartbeat stopped %s ago (expected every %s). That machine or its sup is probably down. %s",
				it.Key, describeForeign(f), who, age.Round(time.Minute), e.Cfg.Timing.Heartbeat.Duration, advice), true)
		}
		return
	}
	last := owner.At
	if updated.After(last) {
		last = updated
	}
	if idleFor := now.Sub(last); idleFor >= stale {
		e.notice(key, stale, state.MsgQuestion, it.ID, fmt.Sprintf(
			"Issue #%s is claimed by %s (%s) without heartbeats, and has had no activity for %s (last %s). %s",
			it.Key, describeForeign(f), who, idleFor.Round(time.Minute), last.Format(time.RFC3339), advice), true)
	}
}

func (e *Engine) Takeover(ctx context.Context, key, reason string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	it := e.findItem(key)
	if it == nil {
		k := strings.TrimPrefix(strings.TrimPrefix(key, "issue-"), "#")
		is, err := e.Tracker.GetIssue(ctx, k)
		if err != nil {
			return "", fmt.Errorf("no item %q and issue lookup failed: %v", key, err)
		}
		if is.State != "open" {
			return "", fmt.Errorf("issue #%s is %s", k, is.State)
		}
		it = &state.Item{ID: "issue-" + is.Key, Kind: state.KindIssue, Key: is.Key, Title: is.Title, URL: is.URL,
			Role: e.roleFor(is.Labels), Phase: state.PhaseQueued, Created: e.Now(), Updated: e.Now()}
		e.St.Items[it.ID] = it
	}
	if who, owner := e.ownerOf(it.Key); it.Foreign != nil {
		it.Takeover = it.Foreign.Instance
	} else if it.Kind == state.KindIssue && who == ownerOther {
		it.Takeover = owner.Instance
	}
	it.Foreign, it.Held, it.HeldWhy, it.Priority = nil, false, "", true
	if it.Worker == "" && it.Phase != state.PhaseQueued && it.PR == 0 {
		it.Phase = state.PhaseQueued
	}
	e.closeMsgs("takeover: "+reason, func(m *state.Message) bool {
		return m.ItemID == it.ID && m.Kind == state.MsgQuestion && m.From == "supervisor"
	})
	delete(e.St.Notices, "foreign-"+it.ID)
	delete(e.St.Notices, "assigned-"+it.ID)
	e.logf("takeover %s: %s", it.ID, reason)
	e.Kick()
	return fmt.Sprintf("%s will be claimed here (superseding the previous claim) and dispatched next.", it.ID), nil
}
