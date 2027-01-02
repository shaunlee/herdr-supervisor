package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/capacity"
	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/roles"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

var (
	changesNothing    = map[string]bool{"researcher": true, "ux-audit": true, retroRole: true}
	shortRole         = map[string]string{"coder": "dev", "reviewer": "rev", "researcher": "res", "writer": "wri", "designer": "des", "ux-audit": "ux"}
	branchSafe        = regexp.MustCompile(`[^A-Za-z0-9._/-]+`)
	errSpawnCancelled = errors.New("spawn cancelled: the item no longer needs this agent")
	resumeArgs        = map[string]bool{"--resume": true, "-r": true, "--continue": true, "--fork-session": true, "resume": true,
		"fork": true, "--fork": true, "--session": true, "--conversation": true, "--last": true}
	firstPromptRetry = time.Second
	startRetry       = 2 * time.Second
)

func (e *Engine) agentName(role string) string {
	r := shortRole[role]
	if r == "" {
		r = config.TeamName(role)
		if len(r) > 8 {
			r = r[:8]
		}
	}
	e.St.NextAgent[role]++
	name := fmt.Sprintf("%s-%s-%d", e.Cfg.Team, r, e.St.NextAgent[role])
	if len(name) > 32 {
		name = strings.TrimLeft(name[len(name)-32:], "-0123456789")
	}
	return name
}

func itemBranch(it *state.Item) string { return "sup/" + branchSafe.ReplaceAllString(it.ID, "-") }

func (e *Engine) startSpawn(ctx context.Context, nd need, ws string) {
	if e.Roles[nd.role] == nil {
		e.logf("spawn: unknown role %q for %s", nd.role, nd.it.ID)
		nd.it.Held, nd.it.HeldWhy = true, "unknown role "+nd.role
		return
	}
	name, now, pk, it := e.agentName(nd.role), e.Now(), e.pick(nd.role), nd.it
	e.St.Agents[name] = &state.Agent{Name: name, Role: nd.role, Kind: pk.Agent, Effort: pk.Effort, ItemID: it.ID, Started: now, Status: "starting", StatusSince: now, Token: state.NewID()}
	prevPhase := it.Phase
	if nd.slot == "reviewer" {
		it.Reviewer, it.Phase = name, state.PhaseReviewing
	} else {
		it.Worker = name
		if it.Phase == state.PhaseQueued {
			it.Phase = state.PhaseWorking
		}
	}
	it.Updated = now
	e.spawning++
	if it.Retro {
		if e.retroSpawns == nil {
			e.retroSpawns = map[string]bool{}
		}
		e.retroSpawns[name] = true
	}
	e.wg.Add(1)
	e.logf("spawn %s (%s) for %s", name, nd.role, it.ID)
	go e.runSpawn(name, nd.slot, prevPhase, ws)
}

type spawnPlan struct {
	qa                                             state.QATrack
	book                                           *state.Book
	name, role, slot, kind, session, model, effort string
	item                                           state.Item
	r                                              *roles.Role
	tabID, ws, roleText, head, token               string
}

func (e *Engine) runSpawn(name, slot, prevPhase, ws string) {
	defer e.wg.Done()
	e.spawnMu.Lock()
	defer e.spawnMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	if e.Admit != nil {
		e.mu.Lock()
		ok, reason, err := e.Admit()
		itemID := ""
		if a := e.St.Agents[name]; a != nil {
			itemID, a.Admitted = a.ItemID, ok
		}
		e.mu.Unlock()
		if err != nil {
			e.logf("admission check: %v (allowing)", err)
		}
		if !ok {
			e.deferSpawn(name, prevPhase, reason)
			if capacity.IsTotalCap(reason) {
				e.parkPartner(slot, itemID)
			}
			return
		}
	} else {
		e.mu.Lock()
		if a := e.St.Agents[name]; a != nil {
			a.Admitted = true
		}
		e.mu.Unlock()
	}

	e.mu.Lock()
	a := e.St.Agents[name]
	if a == nil {
		e.spawning--
		delete(e.retroSpawns, name)
		e.mu.Unlock()
		return
	}
	it := e.St.Items[a.ItemID]
	p := spawnPlan{name: name, role: a.Role, slot: slot, kind: a.Kind, r: e.Roles[a.Role], tabID: e.St.Tabs[a.Role], ws: ws, token: a.Token}
	if it != nil {
		p.item = *it
	}
	for p.session = state.NewID(); contains(p.item.WorkerSessions, p.session); p.session = state.NewID() {
	}
	a.Session = p.session
	if p.r != nil {
		pk := e.pick(a.Role)
		pk.Agent = p.kind
		p.model, p.effort = e.launchModel(p.kind, e.agentArgs(pk, p.r.Args)), pk.Effort
	}
	a.Model = p.model
	text, rerr := p.r.Render(e.vars(name, a.Role, it))
	p.roleText = text
	e.mu.Unlock()

	if slot == "worker" && p.item.Kind == state.KindIssue && p.item.Phase != state.PhaseCleanup && e.claimer() != nil {
		w := who{name, p.role, p.session, p.kind, p.model, p.effort}
		won, owner, mine, err := e.claimIssue(ctx, p.item.Key, w, p.item.Takeover, p.item.Priority || p.item.Takeover != "")
		if won {
			e.recordClaim(p.item.ID, w, mine, p.item.Takeover)
		}
		var ae *assignedError
		var ue *unconfirmedError
		var asg *assignError
		switch {
		case errors.Is(err, errSpawnCancelled):
			e.deferSpawn(name, prevPhase, "")
			e.logf("spawn %s cancelled before claiming: its item is on hold, offline or no longer needs it", name)
			return
		case errors.As(err, &ue):
			e.deferSpawn(name, prevPhase, err.Error())
			return
		case errors.As(err, &ae):
			e.deferSpawn(name, prevPhase, "")
			e.logf("spawn %s cancelled: %v (the next sync drops it from the queue)", name, err)
			return
		case err != nil && (e.Cfg.Policy.Mode == "team" || errors.Is(err, errNoLogin)):
			e.deferSpawn(name, prevPhase, "claim failed: "+err.Error())
			return
		case errors.As(err, &asg):
			e.deferSpawn(name, prevPhase, err.Error())
			return
		case err != nil:
			e.logf("claim issue #%s: %v (solo mode: continuing)", p.item.Key, err)
		case !won:
			e.lostClaim(name, prevPhase, p.item.ID, owner)
			return
		}
	}
	if slot == "reviewer" && e.claimer() != nil {
		if err := e.mayReview(ctx, p); err != nil {
			reason := ""
			if !errors.Is(err, errSpawnCancelled) {
				reason = "claim check failed: " + err.Error()
			}
			e.deferSpawn(name, prevPhase, reason)
			return
		}
	}
	if slot == "reviewer" && p.item.PR > 0 && e.claimer() != nil {
		note := fmt.Sprintf("Implementer session(s): %s. This review runs in a separate session (enforced by the supervisor).", strings.Join(p.item.WorkerSessions, ", "))
		if err := e.claimPR(ctx, p.item.PR, who{name, p.role, p.session, p.kind, p.model, p.effort}, note); err != nil {
			reason := err.Error()
			if errors.Is(err, errSpawnCancelled) {
				reason = ""
			}
			e.deferSpawn(name, prevPhase, reason)
			return
		}
	}

	postponeIfBusy := func(path, branch string, claim bool) bool {
		e.mu.Lock()
		busy := e.removalPending(path)
		heldPane, heldBy := e.paneHeld(path)
		if claim && !busy && heldPane == "" {
			if a := e.St.Agents[name]; a != nil {
				a.Worktree, a.Branch = path, branch
			}
		}
		if heldPane != "" {
			msg := fmt.Sprintf("%s waits: its checkout %s is where %s may still be working (pane %s could not be closed or identified). Close that pane; the work starts once it is gone and the checkout is cleaned up.", p.item.ID, path, heldBy, heldPane)
			if claim {
				msg = fmt.Sprintf("%s waits: its branch %s is checked out at %s, where %s may still be working (pane %s could not be closed or identified). Close that pane; the work starts once it is gone and the checkout is cleaned up.", p.item.ID, branch, path, heldBy, heldPane)
			}
			if l, _ := e.holding(path); l.HoldsFrom == state.HoldsUnread {
				msg = fmt.Sprintf("%s waits: herdr does not say where %s worked, whose pane %s was left open, so no earlier checkout is used again meanwhile. It is asked again by itself; closing that pane ends it at once.", p.item.ID, heldBy, heldPane)
			}
			e.notice("pane-wt-"+path, time.Hour, state.MsgFailed, p.item.ID, msg, true)
		}
		e.mu.Unlock()
		if !busy && heldPane == "" {
			return false
		}
		switch {
		case !claim && heldPane != "":
			e.logf("spawn %s postponed: its checkout path %s may still be in use by %s (pane %s)", name, path, heldBy, heldPane)
		case !claim:
			e.logf("spawn %s postponed: its checkout path is still being removed", name)
		case busy:
			e.logf("spawn %s postponed: its worktree %s is still being removed", name, path)
		default:
			e.logf("spawn %s postponed: worktree %s may still be in use by an earlier agent", name, path)
		}
		e.deferSpawn(name, prevPhase, "")
		return true
	}

	var paneID, tabID, term, wtPath, branch string
	var pane state.Leftover
	err := rerr
	if path := e.WT.Path(name); err == nil {
		defer e.noteNewCheckout(path)()
	}
	if err == nil && postponeIfBusy(e.WT.Path(name), "", false) {
		return
	}
	if err == nil {
		wtPath, branch, p.head, err = e.prepareWorktree(ctx, p)
	}
	if err == nil && postponeIfBusy(wtPath, branch, true) {
		return
	}
	if err == nil {
		if paneID, tabID, term, err = e.placePane(ctx, p, wtPath); err == nil {
			pane = state.Leftover{Agent: name, Pane: paneID, Terminal: term, Session: p.session, Holds: e.ownCheckouts(wtPath)}
			pane.Shell, err = e.confirmPane(ctx, pane)
			pane.NoLabel = err != nil
		}
		if err == nil {
			e.mu.Lock()
			if a := e.St.Agents[name]; a != nil {
				a.PaneID, a.TabID, a.Terminal, a.Shell, a.Worktree, a.Branch = paneID, tabID, term, pane.Shell, wtPath, branch
				e.recordSession(p.session, p.kind, wtPath)
				if tabID != "" {
					e.St.Tabs[p.role] = tabID
				}
				e.save()
			}
			e.mu.Unlock()
		}
	}
	if err == nil {
		if sess, lerr := e.launch(ctx, p, pane); lerr != nil {
			err = lerr
		} else if sess != "" {
			p.session = sess
			e.mu.Lock()
			e.recordSession(sess, p.kind, wtPath)
			e.save()
			e.mu.Unlock()
		}
	}
	mark := int64(-1)
	if err == nil && slot == "reviewer" {
		mark = e.inlineMark(ctx, p.item.PR)
	}
	if err == nil {
		err = e.firstPrompt(ctx, pane, func() (string, error) {
			e.mu.Lock()
			if !e.wantedLocked(name, slot) {
				e.mu.Unlock()
				return "", errSpawnCancelled
			}
			if it := e.St.Items[p.item.ID]; it != nil {
				p.item = *it
			}
			if t := e.St.QA[p.item.QATarget]; t != nil {
				p.qa = *t
			}
			p.book = e.Book.Copy()
			e.mu.Unlock()
			text := e.taskPrompt(p, wtPath, branch)
			if !e.stillWanted(name, slot) {
				return "", errSpawnCancelled
			}
			return text, nil
		})
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	e.spawning--
	delete(e.retroSpawns, name)
	a = e.St.Agents[name]
	if err == nil && !e.wantedLocked(name, slot) {
		err = errSpawnCancelled
	}
	if errors.Is(err, errSpawnCancelled) {
		e.logf("spawn %s cancelled: its item no longer needs it", name)
		e.leaveBehind(e.itemLabel(&p.item), name) // it may have had its prompt already
		pane.Session, pane.Since = p.session, e.Now()
		e.closePane(ctx, pane)
		if wtPath != "" {
			e.removeWorktree(name, wtPath, "", false, "")
		}
		delete(e.St.Agents, name)
		if it := e.St.Items[p.item.ID]; it != nil {
			if it.Worker == name {
				it.Worker = ""
			}
			if it.Reviewer == name {
				it.Reviewer = ""
			}
		}
		return
	}
	if err != nil || a == nil {
		if err == nil {
			err = fmt.Errorf("agent record vanished during spawn")
		}
		e.logf("spawn %s failed: %v", name, err)
		e.leaveBehind(e.itemLabel(&p.item), name)
		pane.Session, pane.Since = p.session, e.Now()
		e.closePane(ctx, pane)
		if wtPath != "" && branch == "" {
			e.removeWorktree(name, wtPath, "", false, "")
		}
		delete(e.St.Agents, name)
		if it := e.St.Items[p.item.ID]; it != nil {
			releaseSlot(it, name, prevPhase)
			if it.Active() && it.LeftoverSweep {
				e.logf("%s: the sweep agent could not start (%v): done without it", it.ID, err)
				e.finish(ctx, it)
				return
			}
			if it.Active() {
				it.Held, it.HeldWhy = true, "spawn failed"
				e.msg(state.MsgFailed, "supervisor", it.ID, fmt.Sprintf("Could not start a %s for %s: %v\nFix the cause, then `sup unhold %s`.", p.role, e.itemLabel(it), err, it.ID), true)
			}
		}
		return
	}
	now := e.Now()
	a.PaneID, a.TabID, a.Terminal, a.Worktree, a.Branch, a.Session = paneID, tabID, term, wtPath, branch, p.session
	if wtPath == e.Cfg.Root {
		a.Worktree = ""
	}
	e.gateReason = ""
	a.Ready, a.Status, a.StatusSince, a.Expecting, a.LastPrompt = true, "working", now, true, now
	if it := e.St.Items[p.item.ID]; it != nil {
		if slot == "reviewer" {
			it.ReviewerNames = append(it.ReviewerNames, p.name)
			if p.item.PR > 0 {
				if !it.ReviewMarked {
					it.ReviewMark, it.ReviewMarked = mark, true
				}
				if p.head != "" {
					it.ReviewSHA, it.RoundMoved = p.head, false
				}
				it.ScopeBase = scopeBase(&p.item, p.head)
			}
		} else {
			it.WorkerNames = append(it.WorkerNames, p.name)
			it.WorkerSessions = append(it.WorkerSessions, p.session)
			it.Takeover, it.WaitedFor, it.WorkerParked = "", nil, false
			if it.KeptWorktree != "" && it.KeptWorktree == a.Worktree {
				it.KeptWorktree, it.KeptBranch = "", ""
			}
			if it.Phase == state.PhaseCleanup && p.item.Phase != state.PhaseCleanup {
				e.handoff(ctx, a, fmt.Sprintf("[supervisor] Change of plan: %s no longer needs that work (its PR was merged or the item was retired). "+
					"Do not change the code. Clean up every resource created for this work (containers, databases, servers, temp data)."+leaveScratch+" Then run `sup report cleaned -m \"...\"`.%s", it.ID, e.earlierRecordsNote(e.resourceRecords(it.WorkerNames, a.Name))))
			}
		}
	}
	if tabID != "" {
		e.St.Tabs[p.role] = tabID
	}
	e.logf("spawned %s in %s (%s)", name, paneID, wtPath)
}

func (e *Engine) stillWanted(name, slot string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.wantedLocked(name, slot)
}

func (e *Engine) stillAssigned(name string) bool {
	return e.stillWanted(name, "worker") || e.stillWanted(name, "reviewer")
}

func (e *Engine) wantedLocked(name, slot string) bool {
	a := e.St.Agents[name]
	if a == nil {
		return false
	}
	it := e.St.Items[a.ItemID]
	if it == nil || !it.Active() || it.Foreign != nil || e.offlineLocked() || e.St.OwnerWait[it.ID] {
		return false
	}
	if slot == "reviewer" {
		return it.Reviewer == name
	}
	return it.Worker == name
}

func (e *Engine) parkPartner(slot, itemID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	it := e.St.Items[itemID]
	if it == nil || !it.Active() {
		return
	}
	partner := it.Worker
	if slot == "worker" {
		partner = it.Reviewer
	}
	a := e.St.Agents[partner]
	if a == nil || !a.Ready || a.Expecting || a.Status == "working" || a.Status == "blocked" {
		return
	}
	e.release(context.Background(), a, "parked: machine-wide max_agents_total is full and "+it.ID+" needs its next agent")
	if slot == "reviewer" {
		it.WorkerParked = true
	}
	e.msg(state.MsgFYI, "supervisor", it.ID, fmt.Sprintf("max_agents_total is reached, so %s (waiting for its turn on %s) was parked to free the slot. "+
		"It is respawned when its turn comes; its branch worktree is kept.", partner, it.ID), false)
}

func contains(xs []string, x string) bool { return slices.Contains(xs, x) }

func (e *Engine) lostClaim(name, prevPhase, itemID string, owner tracker.Claim) {
	e.logf("spawn %s cancelled: issue already claimed by session %s (%s@%s)", name, owner.Session, owner.Team, owner.Host)
	e.deferSpawn(name, prevPhase, "")
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	if it := e.St.Items[itemID]; it != nil {
		e.leaveTo(it, owner)
	}
}

func (e *Engine) leaveTo(it *state.Item, owner tracker.Claim) {
	e.handOverRecords(it)
	it.Foreign, it.OwnerChecked = toForeign(owner, e.Now()), e.Now()
	e.msg(state.MsgFYI, "supervisor", it.ID, fmt.Sprintf(
		"Issue #%s is already claimed by %s; leaving it to them. If that claim goes stale, you will be asked whether to take it over.",
		it.Key, describeForeign(it.Foreign)), false)
}

func (e *Engine) deferSpawn(name, prevPhase, reason string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	e.spawning--
	delete(e.retroSpawns, name)
	e.gateReason = reason
	a := e.St.Agents[name]
	if a == nil {
		return
	}
	if it := e.St.Items[a.ItemID]; it != nil {
		releaseSlot(it, name, prevPhase)
	}
	delete(e.St.Agents, name)
	if reason != "" {
		e.logf("spawn %s postponed: %s", name, reason)
	}
}

func releaseSlot(it *state.Item, name, prevPhase string) {
	set := ""
	switch {
	case it.Reviewer == name:
		set, it.Reviewer = state.PhaseReviewing, ""
	case it.Worker == name:
		set, it.Worker = prevPhase, ""
		if prevPhase == state.PhaseQueued {
			set = state.PhaseWorking
		}
	}
	if set != "" && it.Phase == set && it.Active() {
		it.Phase = prevPhase
	}
}

func (e *Engine) prepareWorktree(ctx context.Context, p spawnPlan) (path, branch, head string, err error) {
	if p.item.LeftoverSweep {
		path, err = e.WT.Detached(ctx, p.name, e.baseOf(&p.item))
		return path, "", "", err
	}
	if p.item.Base != "" && p.r.Worktree != roles.WorktreeBranch {
		_ = e.WT.FetchBranch(ctx, p.item.Base)
	}
	switch p.r.Worktree {
	case roles.WorktreeBranch:
		branch = itemBranch(&p.item)
		sha := ""
		if p.item.PR > 0 && e.Tracker.Name() != "none" {
			pr, err := e.Tracker.GetPR(ctx, p.item.PR)
			if err != nil {
				return "", "", "", fmt.Errorf("lookup PR #%d: %w (not guessing its branch)", p.item.PR, err)
			}
			if pr.CrossRepo {
				return "", "", "", fmt.Errorf("PR #%d comes from a fork: its branch %q lives in the fork, so fixes pushed from this repository would not update the PR. "+
					"Ask its author to apply the findings, or check out the fork by hand", p.item.PR, pr.HeadRef)
			}
			if pr.HeadRef == "" {
				return "", "", "", fmt.Errorf("PR #%d: tracker returned no head branch", p.item.PR)
			}
			branch, sha = pr.HeadRef, pr.HeadSHA
		}
		path, err = e.WT.Branch(ctx, p.name, branch, p.item.Base)
		if err == nil && sha != "" {
			if ok, herr := e.WT.HasCommit(ctx, path, sha); herr != nil || !ok {
				if herr == nil {
					herr = fmt.Errorf("its HEAD does not contain the PR head %s (a stale local branch?)", short(sha))
				}
				return path, branch, "", fmt.Errorf("worktree %s on %s: %v", path, branch, herr)
			}
		}
		return path, branch, "", err
	case roles.WorktreePR:
		if p.item.PR <= 0 {
			path, err = e.WT.Detached(ctx, p.name, e.baseOf(&p.item))
			return path, "", "", err
		}
		pr, err := e.Tracker.GetPR(ctx, p.item.PR)
		if err != nil {
			return "", "", "", fmt.Errorf("lookup PR #%d: %w", p.item.PR, err)
		}
		if pr.HeadRef == "" && pr.HeadSHA == "" {
			return "", "", "", fmt.Errorf("PR #%d: tracker returned no head branch or commit", p.item.PR)
		}
		path, err = e.WT.PRHead(ctx, p.name, p.item.PR, pr.HeadRef, pr.HeadSHA)
		return path, "", pr.HeadSHA, err
	case roles.WorktreeRepo:
		return e.Cfg.Root, "", "", nil
	default:
		path, err = e.WT.Detached(ctx, p.name, e.baseOf(&p.item))
		return path, "", "", err
	}
}

func (e *Engine) prFlow(role string) bool {
	r := e.Roles[role]
	return role == "coder" || (r != nil && r.Worktree == roles.WorktreeBranch)
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func reReviewText(prev, head, baseRef string) string {
	if prev == "" || head == "" || prev == head {
		return "Run a full review round again. "
	}
	return fmt.Sprintf("Re-review incrementally: you reviewed %s last round. Review what changed since then (`git diff %s %s`) "+
		"and the coder's replies in your threads: verify each fix, check the new changes and the code they touch (callers, tests), "+
		"and run the affected tests. Don't re-read unchanged parts you already reviewed. If the coder merged the base branch in since then, "+
		"that diff also shows the base's own changes: they are not this PR's, so leave them out (the PR's own changes are `git diff %s...HEAD`). "+
		"If %s is not an ancestor of %s (`git merge-base --is-ancestor %s %s` fails: the history was rewritten), run a full review round instead. ",
		short(prev), prev, head, baseRef, short(prev), short(head), prev, head)
}

func scopeBase(it *state.Item, head string) string {
	if it.Rounds == 0 || it.ReviewedSHA == "" || head == "" || it.ReviewedSHA == head {
		return ""
	}
	return it.ReviewedSHA
}

func scopeText(base, head string) string {
	if base == "" {
		return ""
	}
	return fmt.Sprintf("Re-review scope: an earlier round already reviewed the PR at %s. New findings go only on lines changed since then "+
		"(`git diff %s %s`, including what those changes break elsewhere, anchored on the changed line), plus earlier findings "+
		"that are still unfixed (reply in their threads). Lines only the base branch changed (merged in since then) do not count as changed. In code unchanged since %s, a [P0] or [P1] you find now is still a finding, fixed in this PR; "+
		"anything below that goes into a follow-up issue (`Out of scope:`) and does not block the merge. "+
		"The supervisor rejects new [P2]/[P3] inline threads on unchanged lines. ", short(base), base, head, short(base))
}

func reviewCommitText(pr int, sha string) string {
	if sha == "" {
		return "Fetch the new head. "
	}
	return fmt.Sprintf("Review exactly commit %s (the PR head now). Merge only that commit: pass it to the merge command's head check "+
		"(see your role). If the head moves past it, do not merge: wait for the next [supervisor] prompt. ", sha)
}

func (e *Engine) env(p spawnPlan) map[string]string {
	return map[string]string{
		"SUP_SOCKET": e.Socket, "SUP_AGENT": p.name, "SUP_TEAM": e.Cfg.Team, "SUP_ROLE": p.role, "SUP_BIN": e.SupBin,
		"SUP_REPO": e.Cfg.Root, "SUP_SESSION": p.session, "SUP_TOKEN": p.token, "SUP_SCRATCH": e.Cfg.ScratchDir(p.name),
	}
}

func (e *Engine) placePane(ctx context.Context, p spawnPlan, cwd string) (paneID, tabID, term string, err error) {
	pn, tabID, err := e.newPane(ctx, p, cwd)
	if err != nil {
		return "", "", "", err
	}
	term = pn.TerminalID
	if term == "" {
		if got, gerr := e.Herdr.PaneGet(ctx, pn.PaneID); gerr == nil {
			term = got.TerminalID
		}
	}
	return pn.PaneID, tabID, term, nil
}

func (e *Engine) newPane(ctx context.Context, p spawnPlan, cwd string) (herdr.Pane, string, error) {
	env := e.env(p)
	if p.tabID != "" {
		tabs, err := e.Herdr.TabList(ctx, p.ws)
		if err != nil || !slices.ContainsFunc(tabs, func(t herdr.Tab) bool { return t.TabID == p.tabID && t.Label == p.r.Tab }) {
			p.tabID = ""
		}
	}
	if p.tabID != "" {
		if panes, err := e.Herdr.PaneList(ctx, p.ws); err == nil {
			var first string
			for _, pn := range panes {
				if pn.TabID == p.tabID {
					first = pn.PaneID
					break
				}
			}
			if first != "" {
				target, dir := first, "right"
				if lay, err := e.Herdr.PaneLayout(ctx, first); err == nil {
					best := 0
					for _, lp := range lay.Panes {
						if area := lp.Rect.Width * lp.Rect.Height; area > best {
							best, target, dir = area, lp.PaneID, "down"
							if lp.Rect.Width >= 2*lp.Rect.Height+lp.Rect.Height/2 {
								dir = "right"
							}
						}
					}
				}
				pn, err := e.Herdr.PaneSplit(ctx, target, dir, cwd, env, 0)
				if err != nil {
					return herdr.Pane{}, "", fmt.Errorf("split pane: %w", err)
				}
				_ = e.Herdr.PaneRename(ctx, pn.PaneID, p.name)
				return pn, p.tabID, nil
			}
		}
	}
	tab, root, err := e.Herdr.TabCreate(ctx, p.ws, p.r.Tab, cwd, env)
	if err != nil {
		return herdr.Pane{}, "", fmt.Errorf("create tab %q: %w", p.r.Tab, err)
	}
	_ = e.Herdr.PaneRename(ctx, root.PaneID, p.name)
	return root, tab.TabID, nil
}

// noteNewCheckout notes, until the returned func runs, that no earlier agent can
// be in the checkout about to be made: nothing is there yet.
func (e *Engine) noteNewCheckout(path string) func() {
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return func() {}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.newCheckouts == nil {
		e.newCheckouts = map[string]bool{}
	}
	e.newCheckouts[path] = true
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		delete(e.newCheckouts, path)
	}
}

func (e *Engine) firstPrompt(ctx context.Context, pane state.Leftover, build func() (string, error)) error {
	var err error
	for tries := 0; tries < 10; tries++ {
		text, berr := build()
		if berr != nil {
			return berr
		}
		if _, err = e.reachIn(ctx, pane); err != nil {
			return err
		}
		if err = e.Herdr.AgentPrompt(ctx, pane.Agent, text); err == nil || !herdr.IsCode(err, "agent_not_ready") {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(firstPromptRetry):
		}
	}
	return err
}

func resumeArg(kind string, args []string) string {
	for _, a := range args {
		name := a
		if strings.HasPrefix(a, "-") {
			name, _, _ = strings.Cut(a, "=")
		}
		if resumeArgs[name] || (name == "-c" && kind != "codex") {
			return a
		}
	}
	return ""
}

func (e *Engine) launch(ctx context.Context, p spawnPlan, pane state.Leftover) (string, error) {
	paneID := pane.Pane
	kc, pk := e.Cfg.Agents[p.kind], e.pick(p.role)
	pk.Agent = p.kind
	args := e.agentArgs(pk, p.r.Args)
	if a := resumeArg(p.kind, args); a != "" {
		return "", fmt.Errorf("agent args contain %q: workers must start fresh sessions", a)
	}
	if kc.SessionFlag != "" {
		args = append(args, kc.SessionFlag, p.session)
	}
	scratch := e.Cfg.ScratchDir(p.name)
	_ = os.RemoveAll(scratch)
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		return "", err
	}
	if kc.RoleFlag != "" {
		dir := e.Cfg.RunDir()
		f := filepath.Join(dir, p.name+".role.md")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		if err := os.WriteFile(f, []byte(p.roleText), 0o600); err != nil {
			return "", err
		}
		args = append(args, kc.RoleFlag, f)
	}
	for tries := 0; ; tries++ {
		if err := e.startingPane(ctx, pane); err != nil {
			return "", err
		}
		err := e.Herdr.AgentStart(ctx, p.name, p.kind, paneID, args, 15*time.Second)
		if err == nil || herdr.IsCode(err, "agent_not_ready") {
			break
		}
		if !herdr.IsCode(err, "agent_pane_busy") || tries >= 15 {
			return "", fmt.Errorf("agent start: %w", err)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(startRetry):
		}
	}
	deadline := e.Now().Add(e.Cfg.Timing.StartupWait.Duration)
	var blockedSince time.Time
	gone := 0
	for e.Now().Before(deadline) {
		if e.HasChildren != nil {
			if pid, err := e.Herdr.PaneShellPID(ctx, paneID); err == nil && pid > 0 {
				if alive, err := e.HasChildren(pid); err == nil && !alive {
					if gone++; gone >= 3 {
						if err := e.startingPane(ctx, pane); err != nil {
							return "", err
						}
						screen, _ := e.Herdr.PaneVisible(ctx, paneID)
						return "", fmt.Errorf("%s exited right after starting:\n%s", p.kind, herdr.ScreenTail(screen, 15))
					}
				} else {
					gone = 0
				}
			}
		}
		ag, err := e.reachIn(ctx, pane)
		if errors.Is(err, errPaneUnsure) {
			return "", err
		}
		if err == nil {
			switch ag.Status {
			case "idle", "done":
				if !ag.LaunchPending {
					if kc.SessionFlag == "" && ag.AgentSession != nil && ag.AgentSession.Value != "" {
						return ag.AgentSession.Value, nil
					}
					return "", nil
				}
			case "blocked":
				screen, _ := e.Herdr.PaneVisible(ctx, ag.PaneID)
				if e.autoKeys(ctx, p.name, p.kind, screen) {
					blockedSince = time.Time{}
				} else if blockedSince.IsZero() {
					blockedSince = e.Now()
				} else if e.Now().Sub(blockedSince) > 20*time.Second {
					return "", fmt.Errorf("blocked at startup by an unknown dialog:\n%s", herdr.ScreenTail(screen, 20))
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return "", fmt.Errorf("agent not ready after %s", e.Cfg.Timing.StartupWait.Duration)
}

func (e *Engine) taskPrompt(p spawnPlan, wt, branch string) string {
	it := p.item
	var b strings.Builder
	if e.Cfg.Agents[p.kind].RoleFlag == "" {
		b.WriteString(p.roleText + "\n\n---\n\n")
	}
	issueCmd, ref := e.Tracker.IssueCmd(), ""
	if it.Kind == state.KindIssue {
		ref = fmt.Sprintf("issue #%s %q", it.Key, it.Title)
		if it.URL != "" {
			ref += " (" + it.URL + ")"
		}
	}
	fmt.Fprintf(&b, "[supervisor] You are %s. ", p.name)
	switch {
	case p.slot == "reviewer":
		fmt.Fprintf(&b, "Review PR #%d", it.PR)
		if ref != "" {
			b.WriteString(" which resolves " + ref)
		}
		fmt.Fprintf(&b, ". This is review round %d. Your worktree %s is checked out at the PR head", it.Rounds+1, wt)
		if p.head != "" {
			fmt.Fprintf(&b, ", commit %s. Review exactly that commit, and merge only that commit: pass it to the merge command's head check (see your role)", p.head)
		}
		b.WriteString(".\n")
		if t := scopeText(scopeBase(&it, p.head), p.head); t != "" {
			b.WriteString(t + "\n")
		}
		if it.Direction != "" {
			b.WriteString(reviewDirectionText(&it, e.Cfg.RunDir()))
		}
		fmt.Fprintf(&b, "Follow your role. If you find actionable issues, run `sup report findings --pr %d -m \"...\"`. "+
			"If there are none, merge the PR, make sure the issue is closed, clean up your resources, and run `sup report merged --pr %d -m \"...\"`."+leaveScratch, it.PR, it.PR)
	case it.Phase == state.PhaseCleanup && it.LeftoverSweep:
		b.WriteString(e.sweepText(&it, ref))
	case it.Phase == state.PhaseCleanup && it.PR == 0:
		fmt.Fprintf(&b, "The work on %s is over. The previous worker exited before cleaning up. Remove every resource created for this work "+
			"(containers, databases, servers, temp data). %s"+leaveScratch+" Then run `sup report cleaned -m \"...\"`.", e.itemLabel(&it), e.resourceRecordsText(&it))
	case it.Phase == state.PhaseCleanup:
		fmt.Fprintf(&b, "PR #%d for %s is merged. The previous worker exited before cleaning up. Remove every resource created for this work "+
			"(containers, databases, servers, temp data), and leave the worktree with no uncommitted changes or untracked files. %s"+leaveScratch+" Then run `sup report cleaned -m \"...\"`.",
			it.PR, ref, e.resourceRecordsText(&it))
	case it.Phase == state.PhaseFixing && it.Findings == "" && it.ConflictTold != "":
		fmt.Fprintf(&b, "PR #%d (branch %s, your worktree %s): %s", it.PR, branch, wt, e.conflictText(&it, true))
	case it.Phase == state.PhaseFixing:
		tally := ""
		if it.Tally != "" {
			tally = " (" + it.Tally + ")"
		}
		fmt.Fprintf(&b, "PR #%d (branch %s, your worktree %s) has review findings to fix%s:\n\n%s\n\n"+
			"Fix them, run the tests, push to the same branch, then run `sup report pushed --pr %d -m \"...\"`.", it.PR, branch, wt, tally, it.Findings, it.PR)
		if e.directionMissing(&it) {
			b.WriteString(" A human looks at the PR again before it is reviewed. First post what they asked for on the PR as a comment, so it is on record; " +
				"when you push, show the new after screenshots in it as images (" + tracker.Images(e.Tracker.Name(), it.ID) + ").")
		}
		if len(it.Conflicts) > 0 && it.ConflictTold != "" && headOf(it.ConflictTold) == headOf(it.ConflictSeen) {
			b.WriteString("\n\nAlso: " + e.conflictText(&it, false))
		}
	case e.prFlow(p.role):
		if it.Kind == state.KindTask {
			fmt.Fprintf(&b, "Your assignment (%s):\n%s\n\n", it.ID, it.Task)
		} else {
			fmt.Fprintf(&b, "Your assignment: %s.\nRead it first: `%s view %s`.\n", ref, issueCmd, it.Key)
		}
		fmt.Fprintf(&b, "Your worktree is %s on branch %s (base %s).", wt, branch, e.baseOf(&it))
		if it.Base != "" {
			fmt.Fprintf(&b, " This work belongs on %s, not %s: open the PR against %s.", it.Base, e.WT.BaseBranch(), it.Base)
		}
		switch {
		case it.OptionsAt > 0 && len(it.WorkerSessions) == it.OptionsAt:
			b.WriteString(" The previous worker on this item only made design options, so there is no progress to continue: start from the issue and what the human said below.")
		case it.Respawns > 0:
			b.WriteString(" A previous worker on this item exited unexpectedly. Check `git status` and `git log` for existing progress and continue from there.")
		case len(it.WorkerSessions) > 0:
			b.WriteString(" A previous worker on this item stopped before opening a PR")
			if len(it.WaitedFor) > 0 {
				fmt.Fprintf(&b, ", to wait for %s", strings.Join(it.WaitedFor, ", "))
				if !it.Priority && len(it.BlockedBy) == 0 {
					b.WriteString("; that is closed now")
				}
			}
			fmt.Fprintf(&b, ". Check `git status` and `git log` for its progress, merge %s in, and continue from there.", e.baseRefOf(&it))
		}
		if it.Kind != state.KindTask && it.Task != "" {
			b.WriteString("\nExtra instructions from the coordinator: " + it.Task)
		}
		switch {
		case e.directionMissing(&it):
			b.WriteString(optionsText(&it, e.Tracker.Name(), filepath.Join(e.Cfg.RunDir(), p.name+"-shots")))
		case it.Direction != "":
			b.WriteString(directionText(&it, e.Tracker.Name(), e.Cfg.RunDir()))
			fallthrough
		default:
			b.WriteString("\nFollow your role lifecycle. When the PR is open, run `sup report pr --pr <number> -m \"...\"`.")
		}
		if it.Kind == state.KindTask && !e.directionMissing(&it) {
			b.WriteString(" If this task calls for no change to the repository, report the result with `sup report done -m \"...\"` instead.")
		}
	default:
		switch {
		case it.QATarget != "":
			b.WriteString(e.qaPrompt(&it, p.qa, wt))
		case it.Retro:
			b.WriteString(e.retroPrompt(p.book, &it, p.name, wt))
		default:
			if it.Kind == state.KindTask {
				fmt.Fprintf(&b, "Your assignment (%s):\n%s\n", it.ID, it.Task)
			} else {
				fmt.Fprintf(&b, "Your assignment: %s.\nRead it first: `%s view %s`.\n", ref, issueCmd, it.Key)
				if it.Task != "" {
					b.WriteString("Extra instructions from the coordinator: " + it.Task + "\n")
				}
			}
			b.WriteString("Follow your role. When finished, run `sup report done -m \"...\"`.")
		}
	}
	if p.slot == "reviewer" {
		b.WriteString(e.earlierRecordsNote(e.resourceRecords(it.ReviewerNames, p.name)))
	} else if it.Phase != state.PhaseCleanup {
		b.WriteString(e.earlierRecordsNote(e.resourceRecords(it.WorkerNames, p.name)))
	}
	if !changesNothing[p.role] {
		b.WriteString("\n\nTests: " + testScopeText(&it))
	}
	return b.String() + lessonsFor(p.book, p.role)
}
