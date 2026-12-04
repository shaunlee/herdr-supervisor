package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/shaun/supervisor/internal/capacity"
	"github.com/shaun/supervisor/internal/config"
	"github.com/shaun/supervisor/internal/herdr"
	"github.com/shaun/supervisor/internal/roles"
	"github.com/shaun/supervisor/internal/state"
	"github.com/shaun/supervisor/internal/tracker"
)

// changesNothing are roles whose assignment needs no test scope: they change
// no code, so there are no tests their change affects.
var changesNothing = map[string]bool{"researcher": true, "ux-audit": true, retroRole: true}

var shortRole = map[string]string{"coder": "dev", "reviewer": "rev", "researcher": "res", "writer": "wri", "designer": "des", "ux-audit": "ux"}

// agentName builds a unique herdr agent name: <team>-<role>-<n> (≤32 chars).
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
		name = name[len(name)-32:]
		name = strings.TrimLeft(name, "-0123456789")
	}
	return name
}

var branchSafe = regexp.MustCompile(`[^A-Za-z0-9._/-]+`)

func itemBranch(it *state.Item) string {
	return "sup/" + branchSafe.ReplaceAllString(it.ID, "-")
}

// startSpawn reserves an agent for a need and launches it asynchronously. Caller holds e.mu.
// startSpawn starts an agent for nd in the herdr workspace ws.
func (e *Engine) startSpawn(ctx context.Context, nd need, ws string) {
	r := e.Roles[nd.role]
	if r == nil {
		e.logf("spawn: unknown role %q for %s", nd.role, nd.it.ID)
		nd.it.Held, nd.it.HeldWhy = true, "unknown role "+nd.role
		return
	}
	name := e.agentName(nd.role)
	now := e.Now()
	pk := e.pick(nd.role)
	a := &state.Agent{Name: name, Role: nd.role, Kind: pk.Agent, Effort: pk.Effort, ItemID: nd.it.ID, Started: now, Status: "starting", StatusSince: now,
		Token: state.NewID()}
	e.St.Agents[name] = a
	it := nd.it
	prevPhase := it.Phase
	if nd.slot == "reviewer" {
		it.Reviewer = name
		it.Phase = state.PhaseReviewing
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
	qa                     state.QATrack // the item's acceptance record (qa), copied under the lock
	book                   *state.Book   // lessons and facts, copied under the lock
	name, role, slot, kind string
	session                string
	model                  string // configured model ("" = CLI default)
	effort                 string // configured thinking level
	item                   state.Item
	r                      *roles.Role
	tabID, ws              string
	roleText               string
	head                   string // PR head commit the reviewer checked out
	token                  string // SUP_TOKEN for the agent's pane
}

func (e *Engine) runSpawn(name, slot, prevPhase, ws string) {
	defer e.wg.Done()
	e.spawnMu.Lock() // one spawn at a time: avoids tab-creation races
	defer e.spawnMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	// Fresh machine-wide check (all sup daemons, recent launches included).
	// A refusal just postpones the spawn; the next reconcile retries.
	//
	// The check and the Admitted mark happen under one lock so a registry
	// snapshot (TeamInfo) can never fall between them: it either predates the
	// gate reservation (which then still counts) or already counts the agent.
	if e.Admit != nil {
		e.mu.Lock()
		ok, reason, err := e.Admit()
		itemID := ""
		if a := e.St.Agents[name]; a != nil {
			itemID = a.ItemID
			a.Admitted = ok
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
	// every agent gets a fresh session; a reviewer's must differ from all implementer sessions
	for {
		p.session = state.NewID()
		if !contains(p.item.WorkerSessions, p.session) {
			break
		}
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

	// claim the issue before spending an agent on it; cleanup comes after
	// the work (the issue is closed by then, and a claim refuses a closed one)
	if slot == "worker" && p.item.Kind == state.KindIssue && p.item.Phase != state.PhaseCleanup && e.claimer() != nil {
		won, owner, mine, err := e.claimIssue(ctx, p.item.Key, who{name, p.role, p.session, p.kind, p.model, p.effort}, p.item.Takeover,
			p.item.Priority || p.item.Takeover != "")
		if won && mine > 0 {
			e.mu.Lock()
			if it := e.St.Items[p.item.ID]; it != nil {
				it.ClaimComment, it.ClaimAgent, it.ClaimRole, it.ClaimSession, it.LastBeat = mine, name, p.role, p.session, e.Now()
				it.ClaimSupersede, it.ClaimModel, it.ClaimSynced = p.item.Takeover, p.model, true
				it.ClaimCLI, it.ClaimEffort = p.kind, p.effort
			}
			e.mu.Unlock()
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
			// in solo mode too: an unconfirmed claim has no heartbeat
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
	// a reviewer claims (assigns) the PR before it starts
	if slot == "reviewer" && p.item.PR > 0 && e.claimer() != nil {
		note := fmt.Sprintf("Implementer session(s): %s. This review runs in a separate session (enforced by the supervisor).",
			strings.Join(p.item.WorkerSessions, ", "))
		if err := e.claimPR(ctx, p.item.PR, who{name, p.role, p.session, p.kind, p.model, p.effort}, note); err != nil {
			reason := err.Error()
			if errors.Is(err, errSpawnCancelled) {
				reason = "" // on hold, offline or no longer needed: nothing to report
			}
			e.deferSpawn(name, prevPhase, reason)
			return
		}
	}

	var paneID, tabID, term, wtPath, branch string
	err := rerr
	if err == nil {
		// preparing may change what is at this agent's checkout path (a
		// detached checkout is cleared and made again): not while a pane
		// that may still run there keeps it, nor while it is being removed
		pre := e.WT.Path(name)
		e.mu.Lock()
		heldPane, heldBy := e.paneHeld(pre)
		busy := e.removalPending(pre)
		e.mu.Unlock()
		if heldPane != "" || busy {
			why := "its checkout path is still being removed"
			if heldPane != "" {
				why = fmt.Sprintf("its checkout path %s may still be in use by %s (pane %s)", pre, heldBy, heldPane)
			}
			if heldPane != "" {
				e.mu.Lock()
				e.notice("pane-wt-"+pre, time.Hour, state.MsgFailed, p.item.ID, fmt.Sprintf(
					"%s waits: its checkout %s is where %s may still be working (pane %s could not be closed or identified). "+
						"Close that pane; the work starts once it is gone and the checkout is cleaned up.",
					p.item.ID, pre, heldBy, heldPane), true)
				e.mu.Unlock()
			}
			e.logf("spawn %s postponed: %s", name, why)
			e.deferSpawn(name, prevPhase, "")
			return
		}
	}
	if err == nil {
		wtPath, branch, p.head, err = e.prepareWorktree(ctx, p)
	}
	if err == nil {
		// a reused branch worktree may still be on its way out (queued or
		// running removal, or a failed one to retry): never hand it out until
		// that is over. Checked and claimed under one lock, so no removal can
		// be queued for it in between.
		e.mu.Lock()
		busy := e.removalPending(wtPath)
		// nor a checkout an earlier agent may still be working in (its pane
		// could not be closed, nor told apart from another's)
		heldPane, heldBy := e.paneHeld(wtPath)
		inUse := heldPane != ""
		if a := e.St.Agents[name]; a != nil && !busy && !inUse {
			a.Worktree, a.Branch = wtPath, branch
		}
		if inUse {
			e.notice("pane-wt-"+wtPath, time.Hour, state.MsgFailed, p.item.ID, fmt.Sprintf(
				"%s waits: its branch %s is checked out at %s, where %s may still be working (pane %s could not be closed or identified). "+
					"Close that pane; the work starts once it is gone and the checkout is cleaned up.",
				p.item.ID, branch, wtPath, heldBy, heldPane), true)
		}
		e.mu.Unlock()
		if busy {
			e.logf("spawn %s postponed: its worktree %s is still being removed", name, wtPath)
			e.deferSpawn(name, prevPhase, "")
			return
		}
		if inUse {
			e.logf("spawn %s postponed: worktree %s may still be in use by an earlier agent", name, wtPath)
			e.deferSpawn(name, prevPhase, "")
			return
		}
	}
	if err == nil {
		paneID, tabID, term, err = e.placePane(ctx, p, wtPath)
		if err == nil {
			e.mu.Lock()
			if a := e.St.Agents[name]; a != nil {
				a.PaneID, a.TabID, a.Terminal, a.Worktree, a.Branch = paneID, tabID, term, wtPath, branch
				if tabID != "" {
					e.St.Tabs[p.role] = tabID
				}
				e.save()
			}
			e.mu.Unlock()
		}
	}
	if err == nil {
		var sess string
		sess, err = e.launch(ctx, p, paneID)
		if sess != "" {
			p.session = sess
		}
	}
	mark := int64(-1)
	if err == nil && slot == "reviewer" {
		mark = e.inlineMark(ctx, p.item.PR) // before the reviewer can post anything
	}
	if err == nil {
		// the task follows the item as it is at each attempt, not as it was
		// planned: a PR merged while this agent started means cleanup
		err = e.firstPrompt(ctx, name, func() (string, error) {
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
			text := e.taskPrompt(p, wtPath, branch) // off the lock: it may run git
			// and again once it is made: the item may have been put on hold,
			// or retired, while git ran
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
		err = errSpawnCancelled // retired while the prompt was in flight
	}
	if errors.Is(err, errSpawnCancelled) {
		e.logf("spawn %s cancelled: its item no longer needs it", name)
		e.closePane(ctx, name, paneID, term)
		if wtPath != "" {
			e.removeWorktree(name, wtPath, "", false, "") // the branch (if any) is kept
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
		e.closePane(ctx, name, paneID, term)
		if wtPath != "" && branch == "" {
			e.removeWorktree(name, wtPath, "", false, "") // detached checkouts hold no unique work
		}
		delete(e.St.Agents, name)
		if it := e.St.Items[p.item.ID]; it != nil {
			releaseSlot(it, name, prevPhase)
		}
		if it := e.St.Items[p.item.ID]; it != nil && it.Active() && it.LeftoverSweep {
			e.logf("%s: the sweep agent could not start (%v): done without it", it.ID, err)
			e.finish(ctx, it) // the records stay and are named to the coordinator
			return
		}
		if it := e.St.Items[p.item.ID]; it != nil && it.Active() {
			it.Held, it.HeldWhy = true, "spawn failed"
			e.msg(state.MsgFailed, "supervisor", it.ID, fmt.Sprintf("Could not start a %s for %s: %v\nFix the cause, then `sup unhold %s`.", p.role, e.itemLabel(it), err, it.ID), true)
		}
		return
	}
	now := e.Now()
	a.PaneID, a.TabID, a.Terminal, a.Worktree, a.Branch = paneID, tabID, term, wtPath, branch
	if wtPath == e.Cfg.Root {
		a.Worktree = ""
	}
	e.gateReason = ""
	a.Session = p.session
	if it := e.St.Items[p.item.ID]; it != nil {
		if slot == "reviewer" {
			it.ReviewerNames = append(it.ReviewerNames, p.name)
		} else {
			it.WorkerNames = append(it.WorkerNames, p.name)
		}
		if slot == "worker" {
			it.WorkerSessions = append(it.WorkerSessions, p.session)
			it.Takeover, it.WaitedFor = "", nil
		}
	}
	if slot == "reviewer" && p.item.PR > 0 {
		if it := e.St.Items[p.item.ID]; it != nil && !it.ReviewMarked {
			// first reviewer of the round; a respawn mid-round keeps the mark,
			// so inline comments its predecessor posted still count
			it.ReviewMark, it.ReviewMarked = mark, true
		}
		if it := e.St.Items[p.item.ID]; it != nil && p.head != "" {
			it.ReviewSHA = p.head // what this reviewer checked out and may merge
			it.RoundMoved = false // its round starts here, at that commit
		}
		if it := e.St.Items[p.item.ID]; it != nil {
			it.ScopeBase = scopeBase(&p.item, p.head) // what its prompt said
		}
	}
	a.Ready, a.Status, a.StatusSince = true, "working", now
	a.Expecting, a.LastPrompt = true, now
	if it := e.St.Items[p.item.ID]; it != nil && slot == "worker" {
		// the parked worker is back only now: a deferred or failed spawn
		// leaves the mark, so a merge meanwhile still leads to cleanup
		it.WorkerParked = false
		if it.KeptWorktree != "" && it.KeptWorktree == a.Worktree {
			it.KeptWorktree, it.KeptBranch = "", "" // this worker took the kept checkout over
		}
		if it.Phase == state.PhaseCleanup && p.item.Phase != state.PhaseCleanup {
			// merged or retired after the task prompt went out: it is stale
			e.handoff(ctx, a, fmt.Sprintf("[supervisor] Change of plan: %s no longer needs that work (its PR was merged or the item was retired). "+
				"Do not change the code. Clean up every resource created for this work (containers, databases, servers, temp data)."+leaveScratch+" Then run `sup report cleaned -m \"...\"`.%s", it.ID, e.earlierRecordsNote(e.resourceRecords(it.WorkerNames, a.Name))))
		}
	}
	if tabID != "" {
		e.St.Tabs[p.role] = tabID
	}
	e.logf("spawned %s in %s (%s)", name, paneID, wtPath)
}

var errSpawnCancelled = errors.New("spawn cancelled: the item no longer needs this agent")

// stillWanted is wantedLocked with the lock taken: checked right before each
// tracker write of a spawn (claims), since the item may be put on hold, go
// offline or be retired meanwhile.
func (e *Engine) stillWanted(name, slot string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.wantedLocked(name, slot)
}

// wantedLocked re-checks a reservation after the slow part of a spawn: the
// item may have been closed or retired, or the slot given to someone else.
// Caller holds e.mu.
func (e *Engine) wantedLocked(name, slot string) bool {
	a := e.St.Agents[name]
	if a == nil {
		return false
	}
	it := e.St.Items[a.ItemID]
	if it == nil || !it.Active() || it.Foreign != nil || e.offlineLocked() || e.St.OwnerWait[it.ID] {
		// (offline: a spawn in flight stops; dispatch starts it again online.
		// Owner unconfirmed: it gets no task; dispatch starts one once confirmed)
		return false
	}
	if slot == "reviewer" {
		return it.Reviewer == name
	}
	return it.Worker == name
}

// parkPartner frees the machine-wide slot held by an item's idle agent when
// the item's next agent was refused by max_agents_total: with a cap of 1, a
// coder waiting for review (or a reviewer waiting for fixes) would otherwise
// keep the only slot forever. The parked agent's branch worktree is kept and
// it is respawned when its turn comes.
func (e *Engine) parkPartner(slot, itemID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	it := e.St.Items[itemID]
	if it == nil || !it.Active() {
		return
	}
	partner := it.Worker // a reviewer was refused: the coder waits for it
	if slot == "worker" {
		partner = it.Reviewer
	}
	a := e.St.Agents[partner]
	if a == nil || !a.Ready || a.Expecting || a.Status == "working" || a.Status == "blocked" {
		return // starting, busy or expected to report: it is not just waiting
	}
	e.release(context.Background(), a, "parked: machine-wide max_agents_total is full and "+it.ID+" needs its next agent")
	if slot == "reviewer" { // the parked agent was the worker
		it.WorkerParked = true // fixes or cleanup still need it; dispatch respawns it
	}
	e.msg(state.MsgFYI, "supervisor", it.ID, fmt.Sprintf("max_agents_total is reached, so %s (waiting for its turn on %s) was parked to free the slot. "+
		"It is respawned when its turn comes; its branch worktree is kept.", partner, it.ID), false)
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// lostClaim undoes a reservation because another instance owns the issue.
func (e *Engine) lostClaim(name, prevPhase, itemID string, owner tracker.Claim) {
	e.logf("spawn %s cancelled: issue already claimed by session %s (%s@%s)", name, owner.Session, owner.Team, owner.Host)
	e.deferSpawn(name, prevPhase, "")
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	it := e.St.Items[itemID]
	if it == nil {
		return
	}
	it.Foreign = toForeign(owner, e.Now())
	it.OwnerChecked = e.Now()
	e.msg(state.MsgFYI, "supervisor", it.ID, fmt.Sprintf(
		"Issue #%s is already claimed by %s; leaving it to them. If that claim goes stale, you will be asked whether to take it over.",
		it.Key, describeForeign(it.Foreign)), false)
}

// deferSpawn undoes a reservation made by startSpawn without holding the item.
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

// releaseSlot frees the slot startSpawn reserved on it for name. Its phase
// goes back to prevPhase only while it is still the one startSpawn set for
// that agent: an item closed, merged or moved on meanwhile keeps its new one.
func releaseSlot(it *state.Item, name, prevPhase string) {
	set := ""
	switch {
	case it.Reviewer == name:
		set = state.PhaseReviewing
	case it.Worker == name:
		set = prevPhase
		if prevPhase == state.PhaseQueued {
			set = state.PhaseWorking
		}
	}
	if it.Worker == name {
		it.Worker = ""
	}
	if it.Reviewer == name {
		it.Reviewer = ""
	}
	if set != "" && it.Phase == set && it.Active() {
		it.Phase = prevPhase
	}
}

func (e *Engine) prepareWorktree(ctx context.Context, p spawnPlan) (path, branch, head string, err error) {
	if p.item.LeftoverSweep {
		// the work is over: its branch and PR may be gone; the sweep changes no code
		path, err = e.WT.Detached(ctx, p.name, e.baseOf(&p.item))
		return path, "", "", err
	}
	if p.item.Base != "" && p.r.Worktree != roles.WorktreeBranch { // Branch fetches its own
		// what this agent compares with: a PR into it may come from outside
		_ = e.WT.FetchBranch(ctx, p.item.Base)
	}
	switch p.r.Worktree {
	case roles.WorktreeBranch:
		branch = itemBranch(&p.item)
		sha := ""
		if p.item.PR > 0 && e.Tracker.Name() != "none" {
			// a fix for an existing PR must land on that PR's branch: never
			// guess (a fresh sup/<item> branch would not update the PR)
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
				return path, branch, "", fmt.Errorf("worktree %s on %s: %v", path, branch, herr) // kept: a later worker reuses it
			}
		}
		return path, branch, "", err
	case roles.WorktreePR:
		if p.item.PR <= 0 { // free-form task for a PR role: an explicit base checkout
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
	default: // base: isolated detached checkout of the item's base branch
		path, err = e.WT.Detached(ctx, p.name, e.baseOf(&p.item))
		return path, "", "", err
	}
}

// prFlow reports whether a role ships its work through a PR (and so must not
// end an issue with `done`). taskPrompt uses the same rule.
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

// reReviewText scopes a re-review for the reviewer that did the last round:
// it already knows the rest of the PR, so it starts from what changed since
// the commit it reviewed. Without both commits it reviews in full.
func reReviewText(prev, head, baseRef string) string {
	if prev == "" || head == "" || prev == head {
		return "Run a full review round again. "
	}
	return fmt.Sprintf("Re-review incrementally: you reviewed %s last round. Review what changed since then (`git diff %s %s`) "+
		"and the coder's replies in your threads: verify each fix, check the new changes and the code they touch (callers, tests), "+
		"and run the affected tests. Don't re-read unchanged parts you already reviewed. If the coder merged the base branch in since then, "+
		"that diff also shows the base's own changes: they are not this PR's, so leave them out (the PR's own changes are `git diff %s...HEAD`). "+
		"If %s is not an ancestor of %s "+
		"(`git merge-base --is-ancestor %s %s` fails: the history was rewritten), run a full review round instead. ",
		short(prev), prev, head, baseRef, short(prev), short(head), prev, head)
}

// scopeBase is the commit a re-review of head is held to: the last finished
// round's, when there is one and head moved past it. "" = no limit.
func scopeBase(it *state.Item, head string) string {
	if it.Rounds == 0 || it.ReviewedSHA == "" || head == "" || it.ReviewedSHA == head {
		return ""
	}
	return it.ReviewedSHA
}

// scopeText states the re-review limit that inlineCheck enforces. It stays
// apart from reReviewText, which forReviewer may rewrite.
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

// reviewCommitText pins the commit a review round covers.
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
		"SUP_REPO": e.Cfg.Root, "SUP_SESSION": p.session, "SUP_TOKEN": p.token,
		"SUP_SCRATCH": e.Cfg.ScratchDir(p.name),
	}
}

// placePane finds room for the agent in its role's tab, creating the tab if needed.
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

// newPane makes the pane an agent starts in: split into its role's tab, or a
// new tab.
func (e *Engine) newPane(ctx context.Context, p spawnPlan, cwd string) (herdr.Pane, string, error) {
	env := e.env(p)
	if p.tabID != "" {
		// state may hold a tab id from an earlier herdr session: verify it
		ok := false
		if tabs, err := e.Herdr.TabList(ctx, p.ws); err == nil {
			for _, t := range tabs {
				if t.TabID == p.tabID && t.Label == p.r.Tab {
					ok = true
				}
			}
		}
		if !ok {
			p.tabID = ""
		}
	}
	if p.tabID != "" {
		panes, err := e.Herdr.PaneList(ctx, p.ws)
		if err == nil {
			var inTab []herdr.Pane
			for _, pn := range panes {
				if pn.TabID == p.tabID {
					inTab = append(inTab, pn)
				}
			}
			if len(inTab) > 0 {
				target, dir := inTab[0].PaneID, "right"
				if lay, err := e.Herdr.PaneLayout(ctx, inTab[0].PaneID); err == nil {
					best := 0
					for _, lp := range lay.Panes {
						if area := lp.Rect.Width * lp.Rect.Height; area > best {
							best, target = area, lp.PaneID
							// terminal cells are ~2x taller than wide
							if lp.Rect.Width >= 2*lp.Rect.Height+lp.Rect.Height/2 {
								dir = "right"
							} else {
								dir = "down"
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
	label := p.r.Tab
	tab, root, err := e.Herdr.TabCreate(ctx, p.ws, label, cwd, env)
	if err != nil {
		return herdr.Pane{}, "", fmt.Errorf("create tab %q: %w", label, err)
	}
	_ = e.Herdr.PaneRename(ctx, root.PaneID, p.name)
	return root, tab.TabID, nil
}

// launch starts the agent process and waits until it is ready for input.
// resumeArgs would reuse an existing conversation; every worker must start a
// fresh session (a reviewer must never share a session with the implementer).
var resumeArgs = map[string]bool{"--resume": true, "-r": true, "--continue": true, "--fork-session": true, "resume": true,
	"fork": true, "--fork": true, "--session": true, "--conversation": true, "--last": true}

// firstPrompt sends the assignment. Right after startup herdr may still be
// activating the agent (agent_not_ready); retry briefly.
// firstPromptRetry: the wait between attempts while the agent is not ready.
var firstPromptRetry = time.Second

// firstPrompt sends an agent its task, retrying while it is not ready yet.
// build makes the text at every attempt (the item may move on meanwhile).
func (e *Engine) firstPrompt(ctx context.Context, name string, build func() (string, error)) error {
	var err error
	for tries := 0; tries < 10; tries++ {
		text, berr := build()
		if berr != nil {
			return berr
		}
		if err = e.Herdr.AgentPrompt(ctx, name, text); err == nil || !herdr.IsCode(err, "agent_not_ready") {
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

// resumeArg returns the first argument that would continue an old session.
// "-c" means --continue for claude, pi, agy and grok, but a config override
// for codex.
func resumeArg(kind string, args []string) string {
	for _, a := range args {
		name := a
		// "--resume=<id>", "--session=<id>": the option name is before "="
		if strings.HasPrefix(a, "-") {
			if i := strings.IndexByte(a, '='); i > 0 {
				name = a[:i]
			}
		}
		if resumeArgs[name] || (name == "-c" && kind != "codex") {
			return a
		}
	}
	return ""
}

// launch starts the agent and waits until it is ready. It returns the agent's
// session id (the one we chose via SessionFlag, or the one herdr reports).
func (e *Engine) launch(ctx context.Context, p spawnPlan, paneID string) (string, error) {
	kc := e.Cfg.Agents[p.kind]
	pk := e.pick(p.role)
	pk.Agent = p.kind // fixed when the spawn was planned
	args := e.agentArgs(pk, p.r.Args)
	if a := resumeArg(p.kind, args); a != "" {
		return "", fmt.Errorf("agent args contain %q: workers must start fresh sessions", a)
	}
	if kc.SessionFlag != "" {
		args = append(args, kc.SessionFlag, p.session)
	}
	// a fresh scratch dir: a reused agent name must not see old files
	scratch := e.Cfg.ScratchDir(p.name)
	_ = os.RemoveAll(scratch)
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		return "", err
	}
	if kc.RoleFlag != "" {
		dir := e.Cfg.RunDir()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		f := filepath.Join(dir, p.name+".role.md")
		if err := os.WriteFile(f, []byte(p.roleText), 0o600); err != nil {
			return "", err
		}
		args = append(args, kc.RoleFlag, f)
	}
	// a short herdr wait: the loop below keeps waiting, answers startup
	// dialogs and notices a CLI that exited (bad flag, missing login)
	// A new pane's shell may still be initializing (slow rc files): herdr
	// refuses with agent_pane_busy until it shows a prompt.
	for tries := 0; ; tries++ {
		err := e.Herdr.AgentStart(ctx, p.name, p.kind, paneID, args, 15*time.Second)
		if err == nil || herdr.IsCode(err, "agent_not_ready") {
			break
		}
		if herdr.IsCode(err, "agent_pane_busy") && tries < 15 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(2 * time.Second):
			}
			continue
		}
		return "", fmt.Errorf("agent start: %w", err)
	}
	deadline := e.Now().Add(e.Cfg.Timing.StartupWait.Duration)
	var blockedSince time.Time
	gone := 0
	for e.Now().Before(deadline) {
		if e.HasChildren != nil {
			if pid, err := e.Herdr.PaneShellPID(ctx, paneID); err == nil && pid > 0 {
				if alive, err := e.HasChildren(pid); err == nil && !alive {
					if gone++; gone >= 3 {
						screen, _ := e.Herdr.PaneVisible(ctx, paneID)
						return "", fmt.Errorf("%s exited right after starting:\n%s", p.kind, screenTail(screen, 15))
					}
				} else {
					gone = 0
				}
			}
		}
		ag, err := e.Herdr.AgentGet(ctx, p.name)
		if err == nil {
			switch ag.Status {
			case "idle", "done":
				if ag.LaunchPending {
					break // accepted, not running yet: "idle" is the shell, not the agent
				}
				if kc.SessionFlag == "" && ag.AgentSession != nil && ag.AgentSession.Value != "" {
					return ag.AgentSession.Value, nil
				}
				return "", nil
			case "blocked":
				screen, _ := e.Herdr.PaneVisible(ctx, paneID)
				if e.autoKeys(ctx, p.name, p.kind, screen) {
					blockedSince = time.Time{}
					break
				}
				if blockedSince.IsZero() {
					blockedSince = e.Now()
				} else if e.Now().Sub(blockedSince) > 20*time.Second {
					return "", fmt.Errorf("blocked at startup by an unknown dialog:\n%s", screenTail(screen, 20))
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
	kc := e.Cfg.Agents[p.kind]
	if kc.RoleFlag == "" {
		b.WriteString(p.roleText)
		b.WriteString("\n\n---\n\n")
	}
	issueCmd := e.Tracker.IssueCmd()
	ref := ""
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
		fmt.Fprintf(&b, ""+
			"Follow your role. If you find actionable issues, run `sup report findings --pr %d -m \"...\"`. "+
			"If there are none, merge the PR, make sure the issue is closed, clean up your resources, and run `sup report merged --pr %d -m \"...\"`."+leaveScratch,
			it.PR, it.PR)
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
		// sent back before review: only the conflict with the base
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
		if it.QATarget != "" {
			b.WriteString(e.qaPrompt(&it, p.qa, wt))
			break
		}
		if it.Retro {
			b.WriteString(e.retroPrompt(p.book, &it, p.name, wt))
			break
		}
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
	switch {
	case p.slot == "reviewer":
		b.WriteString(e.earlierRecordsNote(e.resourceRecords(it.ReviewerNames, p.name)))
	case it.Phase != state.PhaseCleanup:
		b.WriteString(e.earlierRecordsNote(e.resourceRecords(it.WorkerNames, p.name)))
	}
	if !changesNothing[p.role] {
		b.WriteString("\n\nTests: " + testScopeText(&it))
	}
	b.WriteString(lessonsFor(p.book, p.role))
	return b.String()
}
