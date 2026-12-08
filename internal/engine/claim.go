package engine

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shaun/supervisor/internal/registry"
	"github.com/shaun/supervisor/internal/state"
	"github.com/shaun/supervisor/internal/tracker"
)

// Claims make ownership explicit on the tracker: every implementer assigns
// the issue to the logged-in account and posts a claim comment naming its
// agent + session; PRs get the same for the coder and the reviewer. Other
// sup instances (another machine, another person) read those claims and stay
// away, and stale claims are offered for takeover.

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

// who identifies the agent a claim is made for.
type who struct {
	name, role, session string
	cli, model, effort  string
}

// claimWith is claimFor plus the agent's CLI, model and thinking level.
func (e *Engine) claimWith(w who, st, note, supersedes string) tracker.Claim {
	c := e.claimFor(w.name, w.role, w.session, st, note, supersedes)
	c.CLI, c.Model, c.Effort = w.cli, w.model, w.effort
	return c
}

// issueClaims reads the claims on an issue, keeping only trustworthy ones
// (see tracker.TrustClaims). Trusted authors: our login, tracker.claim_authors,
// and the issue's current assignees. Network calls; run without e.mu.
func (e *Engine) issueClaims(ctx context.Context, cl tracker.Claimer, key string) ([]tracker.Claim, tracker.Issue, error) {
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
		// without the assignees a teammate's claim would look untrusted (and
		// "released"): no verdict this round
		return nil, tracker.Issue{}, ierr
	}
	e.mu.Lock()
	login, self := e.login, e.St.Instance
	e.mu.Unlock()
	trusted := map[string]bool{}
	for _, a := range e.Cfg.Tracker.ClaimAuthors {
		trusted[strings.ToLower(a)] = true
	}
	if login != "" { // unknown login: only the configured claim_authors count
		for _, a := range is.Assignees {
			trusted[strings.ToLower(a)] = true
		}
	}
	claims := tracker.TrustClaims(tracker.ParseClaims(cs), self, login, func(l string) bool { return trusted[strings.ToLower(l)] })
	return claims, is, nil
}

// whoamiRetry: how often a failed identity lookup is tried again.
const whoamiRetry = time.Minute

// whoami learns who we are. The issue-tracker login (claims, assignees) is
// looked up only with claims on; the code-host login (who opened a PR, needed
// to re-link our own PRs) always. A failed lookup is retried every few
// minutes, each part on its own (Jira: account id ok, code host down).
func (e *Engine) whoami(ctx context.Context) {
	w, ok := e.Tracker.(interface {
		Whoami(context.Context) (string, error)
	})
	if !ok {
		return
	}
	e.mu.Lock()
	needLogin := e.claimer() != nil && e.login == ""
	needCode := e.codeLogin == ""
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
		l, err := w.Whoami(ctx)
		if err != nil {
			e.logf("whoami: %v", err)
		} else {
			if needLogin {
				login = l
			}
			if !jira {
				code = l // the tracker is the code host
			}
		}
	}
	if needCode && jira {
		// Jira's account id is no code-host login: PR authors are checked
		// against the code host's own identity
		c, err := ch.CodeWhoami(ctx)
		if err != nil {
			e.logf("code host whoami: %v (retrying in %s)", err, whoamiRetry)
		}
		code = c
	}
	e.mu.Lock()
	if login != "" {
		e.login = login
	}
	if code != "" {
		e.codeLogin = code
	}
	e.mu.Unlock()
}

// foreignPR says why a PR must not be treated as the team's own work for an
// item ("" = it may be): fork PRs never are, and with a known login neither
// are PRs opened by another account. strict also refuses when our login is
// unknown (adopting a PR by its branch name alone, nothing else vouches for it).
func (e *Engine) foreignPR(p tracker.PR, strict bool) string {
	if p.CrossRepo {
		return fmt.Sprintf("PR #%d comes from a fork", p.Number)
	}
	switch {
	case e.codeLogin != "" && p.Author != "" && !strings.EqualFold(p.Author, e.codeLogin):
		return fmt.Sprintf("PR #%d was opened by %s, not by this account (%s)", p.Number, p.Author, e.codeLogin)
	case strict && (e.codeLogin == "" || p.Author == ""):
		return fmt.Sprintf("PR #%d: its author cannot be verified (own login unknown)", p.Number)
	}
	return ""
}

// errNoLogin: claims cannot be judged before we know who we are.
var errNoLogin = errors.New("own tracker login unknown (whoami failed); claims cannot be verified yet")

// claimIssue claims an issue for an implementer before its agent starts.
// It returns won=false with the current owner if another instance holds it
// (also after a lost race: the first active claim wins).
// assignedError: the issue is assigned to another account.
type assignedError struct{ who string }

func (a *assignedError) Error() string { return "issue is assigned to " + a.who }

func (e *Engine) claimIssue(ctx context.Context, key string, w who, supersedes string, explicit bool) (bool, tracker.Claim, int64, error) {
	agent, role, session := w.name, w.role, w.session
	cl := e.claimer()
	if cl == nil {
		return true, tracker.Claim{}, 0, nil
	}
	e.mu.Lock()
	known := e.login != ""
	e.mu.Unlock()
	if !known {
		return false, tracker.Claim{}, 0, errNoLogin
	}
	claims, is, err := e.issueClaims(ctx, cl, key)
	if err != nil {
		return false, tracker.Claim{}, 0, err
	}
	if is.State == "closed" {
		return false, tracker.Claim{}, 0, errSpawnCancelled // closed meanwhile: reconcile finishes it
	}
	if owner, ok := tracker.Owner(claims, tracker.WorkerRole); ok && owner.Instance != e.St.Instance && owner.Instance != supersedes {
		return false, owner, 0, nil
	}
	// assigned to someone else since it was queued: an explicit request
	// (spawn, takeover) may proceed, automatic dispatch may not
	if !explicit {
		e.mu.Lock()
		busy, who := e.assignedElsewhere(is)
		e.mu.Unlock()
		if busy {
			return false, tracker.Claim{}, 0, &assignedError{who}
		}
	}
	// the coder works only on an issue assigned to this account
	if !e.stillWanted(agent, "worker") {
		return false, tracker.Claim{}, 0, errSpawnCancelled
	}
	if err := cl.Assign(ctx, "issue", key); err != nil {
		return false, tracker.Claim{}, 0, &assignError{"issue #" + key, err}
	}
	e.mu.Lock()
	c := e.claimWith(w, "active", "", supersedes)
	c.Beat, c.Status = e.Now().UTC().Format(time.RFC3339), "working"
	e.mu.Unlock()
	if !e.stillWanted(agent, "worker") {
		return false, tracker.Claim{}, 0, errSpawnCancelled
	}
	// on record (saved) before the claim goes out: whatever happens to it
	// (it lands after a release, the issue closes meanwhile, this process
	// dies), settleClaims brings it in line later
	e.mu.Lock()
	e.settleLater(key, "")
	e.save()
	e.mu.Unlock()
	if err := cl.Comment(ctx, "issue", key, tracker.FormatClaim(c)); err != nil {
		return false, tracker.Claim{}, 0, err
	}
	// Re-read: two instances may have claimed at the same time, and the
	// heartbeat needs our comment's id. Without both confirmed the claim is
	// not won: a worker without a heartbeat looks abandoned to other machines.
	var lastErr error
	for try := 0; try < 3; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return false, tracker.Claim{}, 0, ctx.Err()
			case <-time.After(claimRetryDelay):
			}
		}
		claims, is, err = e.issueClaims(ctx, cl, key)
		if err != nil {
			lastErr = err
			continue
		}
		if is.State == "closed" {
			// closed while the claim was being made: no task for it (the
			// claim is released by settleClaims)
			return false, tracker.Claim{}, 0, errSpawnCancelled
		}
		owner, ok := tracker.Owner(claims, tracker.WorkerRole)
		if ok && owner.Instance != e.St.Instance {
			rel := e.claimFor(agent, role, session, "released", fmt.Sprintf("Lost a simultaneous claim to session `%s`; backing off.", owner.Session), "")
			_ = cl.Comment(ctx, "issue", key, tracker.FormatClaim(rel))
			return false, owner, 0, nil
		}
		for _, x := range claims {
			if x.Instance == e.St.Instance && x.Session == session && x.CommentID != 0 {
				return true, tracker.Claim{}, x.CommentID, nil
			}
		}
		lastErr = fmt.Errorf("our claim comment is not listed yet")
	}
	return false, tracker.Claim{}, 0, &unconfirmedError{lastErr}
}

// claimRetryDelay spaces re-reads of a just-posted claim.
var claimRetryDelay = 2 * time.Second

// unconfirmedError: our claim was posted but could not be read back.
type unconfirmedError struct{ err error }

func (u *unconfirmedError) Error() string {
	return fmt.Sprintf("claim posted but not confirmed: %v", u.err)
}

// heartbeat is one claim comment refresh.
type heartbeat struct {
	itemID, key string
	id          int64
	claim       tracker.Claim
	sync        bool      // state predates ClaimSynced: merge from the existing comment first
	prevBeat    time.Time // LastBeat before this batch: put back when the edit is not made
	beat        time.Time // the LastBeat this batch set
}

// Heartbeats rewrites our active claim comments so other machines can tell a
// long-running task (tests for hours) from an abandoned claim.
// beatChoosing: the claim's item waits for a human to pick its design
// direction. Like "working", that is no abandoned claim, however long.
const beatChoosing = "choosing"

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
	now := e.Now()
	// offline is judged by `sup offline` calls, not by e.resuming: `sup
	// online` renews the confirmed claims itself while still resuming
	gen := e.offlineGen
	var hbs []heartbeat
	for _, it := range e.St.SortedItems() {
		if it.Kind != state.KindIssue || !it.Active() || it.Foreign != nil || it.ClaimComment == 0 ||
			now.Sub(it.LastBeat) < e.Cfg.Timing.Heartbeat.Duration {
			continue
		}
		if e.St.OwnerWait[it.ID] {
			continue // not renewed while another supervisor may hold it now: the check decides first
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
		// keep Supersedes: dropping it would revive the claim we took over
		c := e.claimWith(who{it.ClaimAgent, it.ClaimRole, it.ClaimSession, it.ClaimCLI, it.ClaimModel, it.ClaimEffort}, "active", "", it.ClaimSupersede)
		c.Beat, c.Status = now.UTC().Format(time.RFC3339), status
		hbs = append(hbs, heartbeat{it.ID, it.Key, it.ClaimComment, c, !it.ClaimSynced, it.LastBeat, now})
		it.LastBeat = now
	}
	e.mu.Unlock()
	for _, hb := range hbs {
		if hb.sync && !e.syncClaim(ctx, cl, &hb) {
			continue // could not read our comment: never rewrite it blind
		}
		if m := sessionModel(hb.claim.Session); m != "" && m != hb.claim.Model {
			hb.claim.Model = m
			e.mu.Lock()
			if it := e.St.Items[hb.itemID]; it != nil {
				it.ClaimModel = m
			}
			e.mu.Unlock()
		}
		// what was true when the batch was made may not be now: an item put
		// on hold, closed, given up or claimed anew meanwhile (or the team
		// gone offline) is not written. Its beat is not counted as done
		// either, so the next round renews it once that clears.
		e.mu.Lock()
		it := e.St.Items[hb.itemID]
		skip := e.St.Offline || e.offlineGen != gen || e.St.OwnerWait[hb.itemID] ||
			it == nil || !it.Active() || it.Foreign != nil || it.ClaimComment != hb.id
		if skip && it != nil && it.LastBeat.Equal(hb.beat) {
			it.LastBeat = hb.prevBeat
		}
		e.mu.Unlock()
		if skip {
			continue
		}
		if err := cl.EditComment(ctx, "issue", hb.key, hb.id, tracker.FormatClaim(hb.claim)); err != nil {
			e.logf("heartbeat issue #%s: %v", hb.key, err)
		}
	}
}

// syncClaim fills fields an older sup kept only in the claim comment (state
// files written before ClaimSupersede/ClaimModel existed), so a heartbeat
// edit cannot drop them; above all Supersedes, which ends a taken-over claim.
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
	if hb.claim.Supersedes == "" {
		hb.claim.Supersedes = cur.Supersedes
	}
	if hb.claim.Model == "" {
		hb.claim.Model = cur.Model
	}
	if hb.claim.CLI == "" {
		hb.claim.CLI = cur.CLI
	}
	if hb.claim.Effort == "" {
		hb.claim.Effort = cur.Effort
	}
	e.mu.Lock()
	if it := e.St.Items[hb.itemID]; it != nil && it.ClaimComment == hb.id {
		it.ClaimSupersede, it.ClaimModel, it.ClaimSynced = hb.claim.Supersedes, hb.claim.Model, true
		it.ClaimCLI, it.ClaimEffort = hb.claim.CLI, hb.claim.Effort
	}
	e.mu.Unlock()
	return true
}

// claimPR records who works on a PR (coder or reviewer). Best effort.
func (e *Engine) claimPR(ctx context.Context, pr int, w who, note string) error {
	cl := e.claimer()
	if cl == nil || pr <= 0 {
		return nil
	}
	key := fmt.Sprint(pr)
	// the reviewer works only on a PR assigned to this account, with its
	// session on record
	if !e.stillWanted(w.name, "reviewer") {
		return errSpawnCancelled
	}
	if err := cl.Assign(ctx, "pr", key); err != nil {
		return &assignError{"PR #" + key, err}
	}
	w.model = claimModel(w.session, w.model)
	e.mu.Lock()
	c := e.claimWith(w, "active", note, "")
	e.mu.Unlock()
	if !e.stillWanted(w.name, "reviewer") {
		return errSpawnCancelled
	}
	if err := cl.Comment(ctx, "pr", key, tracker.FormatClaim(c)); err != nil {
		return fmt.Errorf("claim comment on PR #%d: %v", pr, err)
	}
	return nil
}

// assignError: the issue or PR could not be assigned to this account, so
// nobody starts on it (a claim is assign + comment).
type assignError struct {
	what string
	err  error
}

func (a *assignError) Error() string {
	return fmt.Sprintf("could not assign %s to this account: %v", a.what, a.err)
}

// releaseIssueClaim marks our claim released (item finished/retired) and
// has settleClaims make sure it reads so. Caller holds e.mu.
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

// settleLater puts issue key on the list settleClaims checks; a note given
// replaces the one there. Caller holds e.mu.
func (e *Engine) settleLater(key, note string) {
	if e.St.ClaimSettle == nil {
		e.St.ClaimSettle = map[string]string{}
	}
	if _, ok := e.St.ClaimSettle[key]; !ok || note != "" {
		e.St.ClaimSettle[key] = note
	}
}

// settleClaims brings our claim comments in line with what this instance
// does: for each issue on the list that is not ours in progress (finished,
// dropped, closed, or someone else's now), it reads the claims, releases
// ours when its latest still says active, and drops the issue from the list
// once a read shows it does not. Every write was checked against our state
// when made; this catches what slipped between: a claim that landed after
// its release, a release the tracker refused, a claim posted for an issue
// closed meanwhile. Caller holds e.mu (tracker reachable, online).
func (e *Engine) settleClaims(ctx context.Context) {
	cl := e.claimer()
	if cl == nil || len(e.St.ClaimSettle) == 0 {
		return
	}
	oursKeys := make(map[string]bool, len(e.St.Items))
	for _, it := range e.St.Items {
		if it.Kind == state.KindIssue && it.Active() && it.Foreign == nil {
			oursKeys[it.Key] = true // in progress here: its own steps (heartbeat, finish) speak for it
		}
	}
	keys := make([]string, 0, len(e.St.ClaimSettle))
	for k := range e.St.ClaimSettle {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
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
		note := e.St.ClaimSettle[key]
		if note == "" {
			note = "This team no longer works on this issue."
		}
		rel := e.claimFor("supervisor", "coordinator", "", "released", note, "")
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

// assignedElsewhere decides whether a new issue must be left alone because
// of its assignees: only other accounts block, in solo and team mode alike.
// An issue assigned to your own account with no agent of this team on it is
// yours to staff (the mode only matters for other people's work).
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
	itemID, key string
	foreign     bool
	// what the item looked like when the check started; the result is
	// dropped if it changed meanwhile (takeover, release, new worker)
	wasForeign, wasWorker string
	owner                 tracker.Claim
	hasOwner              bool
	updated               time.Time
	err                   error
}

// ClaimChecks re-verifies our claims (were we taken over?) and re-evaluates
// foreign claims (released? stale → take over?). Network calls run unlocked.
func (e *Engine) ClaimChecks(ctx context.Context) {
	e.mu.Lock()
	off := e.offlineLocked()
	e.mu.Unlock()
	if !off {
		e.claimChecks(ctx)
	}
}

// claimChecks does the work of ClaimChecks (also for `sup online`, which runs
// it while the run loop's is still held back). verified lists the items whose
// owner was read; why says why none could be (empty: claims are off or the
// checks ran).
func (e *Engine) claimChecks(ctx context.Context) (verified map[string]bool, why string) {
	verified = map[string]bool{}
	cl := e.claimer()
	if cl == nil {
		return verified, ""
	}
	e.mu.Lock()
	if e.login == "" { // cannot tell trusted claims from forged ones
		e.mu.Unlock()
		return verified, "the tracker login is not known yet"
	}
	now := e.Now()
	var checks []*claimCheck
	for _, it := range e.St.SortedItems() {
		if it.Kind != state.KindIssue || !it.Active() {
			continue
		}
		switch {
		case it.Foreign != nil && now.Sub(it.OwnerChecked) >= time.Minute:
			checks = append(checks, &claimCheck{itemID: it.ID, key: it.Key, foreign: true, wasForeign: it.Foreign.Instance})
			it.OwnerChecked = now
		case it.Foreign == nil && now.Sub(it.OwnerChecked) >= e.Cfg.Timing.OwnerCheck.Duration && (e.workingOn(it) || e.St.OwnerWait[it.ID]):
			checks = append(checks, &claimCheck{itemID: it.ID, key: it.Key, wasWorker: it.Worker + "\x00" + it.Reviewer})
			it.OwnerChecked = now
		}
	}
	e.mu.Unlock()
	if len(checks) == 0 {
		return verified, ""
	}
	for _, c := range checks {
		claims, is, err := e.issueClaims(ctx, cl, c.key)
		if err != nil {
			c.err = err
			why = err.Error()
			continue
		}
		c.owner, c.hasOwner = tracker.Owner(claims, tracker.WorkerRole)
		c.updated = is.Updated
	}
	var teams []registry.Team
	if e.Teams != nil {
		teams = e.Teams()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	for _, c := range checks {
		it := e.St.Items[c.itemID]
		if it == nil || c.err != nil || !it.Active() {
			continue
		}
		if c.foreign && (it.Foreign == nil || it.Foreign.Instance != c.wasForeign) {
			continue // taken over / re-judged while we were reading
		}
		if !c.foreign && (it.Foreign != nil || it.Worker+"\x00"+it.Reviewer != c.wasWorker) {
			// changed while we were reading: this result says nothing about
			// it now. Its hold stays; check again at the next reconcile.
			it.OwnerChecked = time.Time{}
			continue
		}
		// only a result that applies confirms the owner
		verified[c.itemID] = true
		delete(e.St.OwnerWait, c.itemID) // prompts held since `sup online` may go out
		if !c.foreign {
			if c.hasOwner && c.owner.Instance != e.St.Instance {
				e.supersededBy(ctx, it, c.owner)
			}
			continue
		}
		if !c.hasOwner || c.owner.Instance == e.St.Instance {
			it.Foreign = nil
			e.msg(state.MsgFYI, "supervisor", it.ID, fmt.Sprintf("The other claim on issue #%s was released; dispatching it here.", it.Key), false)
			e.Kick()
			continue
		}
		if it.Foreign.Instance != c.owner.Instance {
			it.Foreign = toForeign(c.owner, now)
		}
		it.Foreign.Beat, it.Foreign.Status = c.owner.BeatAt, c.owner.Status
		e.judgeForeign(it, c.owner, c.updated, teams, now)
	}
	return verified, why
}

// workingOn: we hold this item's claim and act on it — a ready worker or
// reviewer, or a coder parked for capacity (its reviewer may be starting).
// Those are what a takeover by another instance must stop. Caller holds e.mu.
func (e *Engine) workingOn(it *state.Item) bool {
	for _, n := range []string{it.Worker, it.Reviewer} {
		if a := e.St.Agents[n]; a != nil && a.Ready {
			return true
		}
	}
	return it.WorkerParked && it.Worker == "" && it.Reviewer == ""
}

// supersededBy handles another instance taking over an item we were working on.
func (e *Engine) supersededBy(ctx context.Context, it *state.Item, owner tracker.Claim) {
	e.logf("%s taken over by %s@%s (%s)", it.ID, owner.Team, owner.Host, owner.Instance)
	for _, n := range []string{it.Worker, it.Reviewer} {
		if a := e.St.Agents[n]; a != nil {
			e.release(ctx, a, "claim superseded")
		}
	}
	it.Worker, it.Reviewer = "", ""
	it.WorkerParked = false
	it.Phase = state.PhaseQueued
	it.Foreign = toForeign(owner, e.Now())
	e.msg(state.MsgFYI, "supervisor", it.ID, fmt.Sprintf(
		"Issue #%s was taken over by %s. Our workers on it were released (the branch is kept). It stays with them unless their claim goes stale.",
		it.Key, describeForeign(it.Foreign)), false)
}

// judgeForeign decides what to do about a claim held by another instance
// with no visible progress: take over automatically when the evidence is
// unambiguous (solo mode, same host, that daemon is not running), otherwise
// ask the coordinator with the evidence.
func (e *Engine) judgeForeign(it *state.Item, owner tracker.Claim, updated time.Time, teams []registry.Team, now time.Time) {
	f := it.Foreign
	var peer *registry.Team
	for i := range teams {
		if teams[i].Instance == owner.Instance {
			peer = &teams[i]
		}
	}
	working := false
	if peer != nil && peer.Alive {
		for _, k := range peer.Working {
			if k == it.ID {
				working = true
			}
		}
	}
	if working {
		f.Since = now // visibly busy: reset the clock
		return
	}
	sameAccount := owner.Login == "" || e.login == "" || strings.EqualFold(owner.Login, e.login)
	local := owner.Host == e.Host
	solo := e.Cfg.Policy.Mode != "team"
	hbTimeout := e.Cfg.Timing.HeartbeatTimeout.Duration
	freshWorking := !owner.BeatAt.IsZero() && now.Sub(owner.BeatAt) <= hbTimeout && underWay(owner.Status)
	ownAccount := owner.Login != "" && e.login != "" && strings.EqualFold(owner.Login, e.login)

	// Unambiguous only when that sup's process is gone: the registry drops
	// entries of dead PIDs, so no entry at all. A stale entry (peer != nil,
	// !Alive) is a busy daemon, e.g. a slow tracker call, and is judged by
	// its heartbeat below. Our own account only: another OS user on this host
	// has its own registry, so its daemon is never visible here. A fresh
	// "working" heartbeat always wins.
	if local && peer == nil && ownAccount && !freshWorking {
		it.Takeover, it.Foreign, it.Priority = owner.Instance, nil, true
		e.msg(state.MsgFYI, "supervisor", it.ID, fmt.Sprintf(
			"Issue #%s was claimed by %s, but that sup instance is not running on this host. Taking it over (the new claim supersedes the old one).",
			it.Key, describeForeign(toForeign(owner, now))), false)
		e.Kick()
		return
	}

	// Remote (or not visible in the local registry): judge by heartbeat.
	// A fresh "working" heartbeat means the task is running, however long.
	key := "foreign-" + it.ID
	who := "the same account on another machine"
	if !sameAccount {
		who = "another person (" + owner.Login + ")"
	}
	advice := fmt.Sprintf("If that work is abandoned, take it over with `sup takeover %s \"reason\"`; otherwise `sup ack <this id>`.", it.ID)
	if !solo && !sameAccount {
		advice = fmt.Sprintf("This is another person's claim in team mode: check with them (or escalate) before `sup takeover %s`.", it.ID)
	}
	stale := e.Cfg.Timing.StaleClaim.Duration
	if !owner.BeatAt.IsZero() {
		age := now.Sub(owner.BeatAt)
		switch {
		case age <= hbTimeout && underWay(owner.Status):
			f.Since = now // alive and working: never stale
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
	// claim without heartbeats (older sup): fall back to tracker activity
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

// Takeover lets the coordinator take an item from another instance/person.
func (e *Engine) Takeover(ctx context.Context, key, reason string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	it := e.findItem(key)
	if it == nil {
		// e.g. an issue skipped because it is assigned elsewhere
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
	if it.Foreign != nil {
		it.Takeover = it.Foreign.Instance
	}
	it.Foreign, it.Held, it.HeldWhy, it.Priority = nil, false, "", true
	if it.Worker == "" && it.Phase != state.PhaseQueued && it.PR == 0 {
		it.Phase = state.PhaseQueued
	}
	for _, m := range e.St.OpenMessages() {
		if m.ItemID == it.ID && m.Kind == state.MsgQuestion && m.From == "supervisor" {
			m.Closed, m.Resolution = e.Now(), "takeover: "+reason
		}
	}
	delete(e.St.Notices, "foreign-"+it.ID)
	delete(e.St.Notices, "assigned-"+it.ID)
	e.logf("takeover %s: %s", it.ID, reason)
	e.Kick()
	return fmt.Sprintf("%s will be claimed here (superseding the previous claim) and dispatched next.", it.ID), nil
}
