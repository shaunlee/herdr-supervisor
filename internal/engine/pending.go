package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/shaun/supervisor/internal/herdr"
	"github.com/shaun/supervisor/internal/state"
	"github.com/shaun/supervisor/internal/tracker"
)

// Side effects that must not be lost when they fail once: workflow prompts
// (handoffs), issue closes, and resource cleanup. Each failure is recorded in
// the state and retried by Poll/Reconcile; the reply to whoever caused the
// side effect says that it is pending. All of these run with e.mu held.

// handoff sends a workflow prompt to an agent. If it cannot be delivered now
// (blocked dialog, herdr error), or older prompts are still waiting, it is
// queued on the agent and Poll delivers it later, in order. It returns a note
// for the reporter: "" when delivered.
func (e *Engine) handoff(ctx context.Context, a *state.Agent, text string) string {
	if why := e.holdPrompt(a); why != "" {
		a.Outbox = append(a.Outbox, text)
		return fmt.Sprintf(" (queued for %s: %s; delivered after that)", a.Name, why)
	}
	if len(a.Outbox) > 0 {
		a.Outbox = append(a.Outbox, text)
		return fmt.Sprintf(" (queued for %s behind %d undelivered message(s); the supervisor delivers them when it can)", a.Name, len(a.Outbox)-1)
	}
	if err := e.prompt(ctx, a, text); err != nil {
		a.Outbox = append(a.Outbox, text)
		return fmt.Sprintf(" (delivery to %s failed: %v; the supervisor retries)", a.Name, err)
	}
	return ""
}

// cleanupHandoff tells a worker its item is over (merged, retired) and to
// clean up. Workflow prompts still queued for it (findings, re-review notes)
// are stale now and dropped, so it never acts on them after the merge.
func (e *Engine) cleanupHandoff(ctx context.Context, a *state.Agent, text string) string {
	if n := len(a.Outbox); n > 0 {
		e.logf("dropping %d stale queued prompt(s) for %s: its item is over", n, a.Name)
		a.Outbox = nil
	}
	if it := e.St.Items[a.ItemID]; it != nil {
		text += e.earlierRecordsNote(e.resourceRecords(slices.Concat(it.WorkerNames, it.ReviewerNames), a.Name))
	}
	return e.handoff(ctx, a, text)
}

// flushOutbox delivers queued prompts until one fails.
func (e *Engine) flushOutbox(ctx context.Context, a *state.Agent) {
	for len(a.Outbox) > 0 {
		a.Outbox[0] = e.forReviewer(a, a.Outbox[0])
		if err := e.prompt(ctx, a, a.Outbox[0]); err != nil {
			return
		}
		e.logf("delivered queued prompt to %s", a.Name)
		a.Outbox = a.Outbox[1:]
	}
	a.Outbox = nil
}

// closeIssue closes an item's issue (if still open) and returns a note for
// messages. A failed lookup or close is kept as PendingClose and retried by
// Reconcile, so the open issue is not mistaken for a reopened one.
func (e *Engine) closeIssue(ctx context.Context, it *state.Item, comment string) string {
	if it.Kind != state.KindIssue || e.Tracker.Name() == "none" {
		return ""
	}
	is, err := e.Tracker.GetIssue(ctx, it.Key)
	if err == nil && is.State != "open" {
		it.PendingClose = ""
		return ""
	}
	if err == nil {
		err = e.Tracker.CloseIssue(ctx, it.Key, comment)
	}
	if err != nil {
		it.PendingClose = comment
		e.logf("close issue #%s: %v (will retry)", it.Key, err)
		return fmt.Sprintf(" (closing issue #%s failed: %v; the supervisor retries)", it.Key, err)
	}
	it.PendingClose = ""
	return fmt.Sprintf(" Issue #%s closed by supervisor.", it.Key)
}

// retryCloses retries pending issue closes.
func (e *Engine) retryCloses(ctx context.Context) {
	for _, it := range e.St.SortedItems() {
		if it.PendingClose == "" || e.St.OwnerWait[it.ID] {
			continue // an unconfirmed owner: nothing is closed until it is
		}
		if note := e.closeIssue(ctx, it, it.PendingClose); it.PendingClose != "" {
			e.notice("close-"+it.ID, e.Cfg.Timing.StaleClaim.Duration, state.MsgFailed, it.ID, fmt.Sprintf(
				"Issue #%s should be closed (%s is finished), but closing it keeps failing:%s Close it by hand if this persists.",
				it.Key, it.ID, note), true)
			continue
		}
		delete(e.St.Notices, "close-"+it.ID)
		e.logf("issue #%s closed on retry", it.Key)
	}
}

// closePane closes the pane agent was started in: the one way every pane
// of ours is closed. herdr hands pane ids out again, so it is closed only
// while it provably still is ours (paneStillOurs: the terminal recorded at
// spawn, term, or, without one, our agent running there under its name).
// Gone or another terminal's: nothing to close. One that cannot be told
// apart is left alone and kept as a leftover (retryLeftovers checks it again
// quietly and tells the coordinator once); so is a failed close. Caller
// holds e.mu.
func (e *Engine) closePane(ctx context.Context, agent, pane, term string) {
	if pane == "" {
		return
	}
	l := state.Leftover{Agent: agent, Pane: pane, Terminal: term, Since: e.Now()}
	ours, unsure, err := e.paneStillOurs(ctx, l)
	switch {
	case err != nil:
		e.logf("close pane %s: cannot tell what it holds: %v (will retry)", pane, err)
		e.recordLeftover(l, err)
	case unsure:
		e.logf("pane %s of %s: which terminal it holds cannot be told; not closing it", pane, agent)
		e.St.Leftovers = append(e.St.Leftovers, l) // retryLeftovers marks it and tells the coordinator
	case !ours:
		e.logf("pane %s of %s is gone or holds another terminal now: not closing it", pane, agent)
	default:
		if err := e.Herdr.PaneClose(ctx, pane); err != nil && !herdr.IsCode(err, "pane_not_found") {
			e.logf("close pane %s: %v (will retry)", pane, err)
			e.recordLeftover(l, err)
		}
	}
}

// paneStillOurs: the leftover's pane still holds what we failed to close.
// Gone, or another terminal (or another agent) there now, means it closed.
// unsure: which terminal it holds cannot be told (it is left alone).
func (e *Engine) paneStillOurs(ctx context.Context, l state.Leftover) (ours, unsure bool, err error) {
	p, err := e.Herdr.PaneGet(ctx, l.Pane)
	if herdr.IsCode(err, "pane_not_found") {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if l.Terminal != "" && p.TerminalID != "" {
		return p.TerminalID == l.Terminal, false, nil
	}
	// terminal unknown (an older record, or herdr gave none): only our own
	// agent, still running under its name, proves the pane is ours. Anything
	// else may be another terminal that got the id: not closed, the human is
	// told.
	if ag, err := e.Herdr.AgentGet(ctx, l.Pane); err == nil && ag.Name == l.Agent && ag.Name != "" {
		return true, false, nil
	}
	return false, true, nil
}

// orphanPane: the pane (and agent) a kept checkout's record says may still
// run in it. Records saved before Pane/Agent existed carry it in Left only.
func orphanPane(o state.Orphan) (pane, agent string) {
	if o.Pane != "" {
		return o.Pane, o.Agent
	}
	var p, a string
	if n, _ := fmt.Sscanf(o.Left, "its pane %s may still run %s", &p, &a); n == 2 {
		return p, a
	}
	return "", ""
}

// paneHeld: a pane whose identity cannot be told may still run an agent in
// this checkout (an unsure pane record, or an older kept-checkout mark), so
// it must not be handed to anyone. Caller holds e.mu.
func (e *Engine) paneHeld(path string) (pane, agent string) {
	if path == "" {
		return "", ""
	}
	for _, l := range e.St.Leftovers {
		if l.Pane != "" && l.Unsure && l.Worktree == path {
			return l.Pane, l.Agent
		}
	}
	return orphanPane(e.St.Orphans[path])
}

// paneLeft: a pane of this agent failed to close and is pending a retry (the
// agent may still be running there). Caller holds e.mu.
func (e *Engine) paneLeft(agent string) bool {
	for _, l := range e.St.Leftovers {
		if l.Agent == agent && l.Pane != "" {
			return true
		}
	}
	return false
}

// removeWorktree removes a checkout we created. Git runs in the background,
// not under e.mu: a slow or hung git must not freeze the team. A failure is
// kept for retry.
func (e *Engine) removeWorktree(agent, path, branch string, del bool, mergedSHA string) {
	if path == "" || path == e.Cfg.Root {
		return
	}
	// the agent's pane did not close: it may still run in this checkout, and
	// git removes it with --force. It goes once the pane is closed.
	for i := range e.St.Leftovers {
		if l := &e.St.Leftovers[i]; l.Agent == agent && l.Pane != "" && l.Worktree == "" {
			l.Worktree, l.Branch, l.Delete, l.MergedSHA = path, branch, del, mergedSHA
			e.logf("worktree %s waits until pane %s is closed", path, l.Pane)
			return
		}
	}
	e.removeAsync(state.Leftover{Agent: agent, Worktree: path, Branch: branch, Delete: del, MergedSHA: mergedSHA, Since: e.Now()})
}

// removeAsync removes a worktree off the lock. Its record goes into
// St.Leftovers first, and the removal starts only after a state save that
// contains it succeeded (see save): a daemon that dies mid-removal finds the
// record on disk and retries. The record is dropped once the removal
// succeeds. Caller holds e.mu.
func (e *Engine) removeAsync(l state.Leftover) {
	if e.removing[l.Worktree] {
		return // queued or in flight
	}
	for _, a := range e.St.Agents {
		if a.Name != l.Agent && a.Worktree == l.Worktree {
			e.logf("not removing worktree %s: %s uses it now", l.Worktree, a.Name)
			return
		}
	}
	if e.removing == nil {
		e.removing = map[string]bool{}
	}
	e.removing[l.Worktree] = true
	if leftoverAt(e.St.Leftovers, l.Worktree) < 0 {
		e.St.Leftovers = append(e.St.Leftovers, l)
	}
	e.removeQueue = append(e.removeQueue, l)
}

// startRemovals starts the queued worktree removals; save calls it once their
// records are on disk. Caller holds e.mu.
func (e *Engine) startRemovals() {
	if e.draining || e.offlineLocked() {
		// draining: Quiesce waited already, the next process runs them from
		// the saved records. Offline: they may need the remote; they start
		// with the first save after `sup online`.
		return
	}
	q := e.removeQueue
	e.removeQueue = nil
	for _, l := range q {
		e.wg.Add(1)
		go e.runRemoval(l)
	}
}

func (e *Engine) runRemoval(l state.Leftover) {
	defer e.wg.Done()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	res, err := e.WT.RemoveSafely(ctx, l.Worktree, l.Branch, l.Delete || l.Careful, l.MergedSHA)
	left := res.Left
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	delete(e.removing, l.Worktree)
	switch {
	case res.Attic != "" && res.Kept != "":
		// nothing is lost (it is all in the attic), but it is not deleted
		// later either: someone has to look
		e.msg(state.MsgFYI, "supervisor", "", fmt.Sprintf("Moved worktree %s (from %s) to the attic at %s. It is kept there until the human removes it: %s. "+
			"For the human (not for agents): look at it, then `git worktree remove --force %s` when it is not needed.", l.Worktree, l.Agent, res.Attic, res.Kept, res.Attic), false)
	case res.Attic != "":
		e.logf("worktree %s moved to the attic at %s (not judged yet, or git would not remove it); the hourly sweep deletes it if nothing in it needs keeping", l.Worktree, res.Attic)
	case left == "" && err == nil:
		e.logf("worktree %s removed (nothing in it but ignored files)", l.Worktree)
	}
	if res.Branch != "" {
		e.msg(state.MsgFYI, "supervisor", "", fmt.Sprintf("Kept branch %s (from %s): %s. For the human (not for agents): delete it by hand when it is not needed, `git branch -D %s`.",
			l.Branch, l.Agent, res.Branch, l.Branch), false)
	}
	i := leftoverAt(e.St.Leftovers, l.Worktree)
	if left != "" {
		// would lose work: left alone, said once, not retried
		if i >= 0 {
			e.St.Leftovers = append(e.St.Leftovers[:i], e.St.Leftovers[i+1:]...)
		}
		if e.St.Orphans == nil {
			e.St.Orphans = map[string]state.Orphan{}
		}
		e.St.Orphans[l.Worktree] = state.Orphan{Seen: e.Now(), Left: left}
		e.msg(state.MsgFYI, "supervisor", "", fmt.Sprintf("Left worktree %s (from %s) in place: %s. For the human (not for agents): look at it and remove it by hand when it is not needed, `git worktree remove --force %s`.",
			l.Worktree, l.Agent, left, l.Worktree), false)
		return
	}
	if err == nil {
		if i >= 0 {
			if e.St.Leftovers[i].Tries > 0 {
				e.logf("cleanup of %s done on retry", leftoverName(l))
			}
			e.St.Leftovers = append(e.St.Leftovers[:i], e.St.Leftovers[i+1:]...)
		}
		return
	}
	e.logf("worktree remove %s: %v (will retry)", l.Worktree, err)
	if i < 0 {
		e.St.Leftovers = append(e.St.Leftovers, l)
		i = len(e.St.Leftovers) - 1
	}
	e.St.Leftovers[i] = e.failedLeftover(e.St.Leftovers[i], err)
}

// removalPending reports whether a worktree is queued for removal, being
// removed, or has a failed removal waiting for its retry: it must not be
// handed to an agent until that is settled. Caller holds e.mu.
func (e *Engine) removalPending(path string) bool {
	if path == "" {
		return false
	}
	if e.removing[path] {
		return true
	}
	for _, l := range e.St.Leftovers {
		if l.Worktree == path { // its removal, or waiting for its pane to close
			return true
		}
	}
	return false
}

// leftoverAt is the index of a worktree's removal record, or -1 (a pane
// record that carries the worktree for later is not one).
func leftoverAt(ls []state.Leftover, worktree string) int {
	for i, l := range ls {
		if l.Worktree == worktree && l.Pane == "" {
			return i
		}
	}
	return -1
}

// failedLeftover counts a failed cleanup attempt; after three failures the
// coordinator is told once. Caller holds e.mu.
func (e *Engine) failedLeftover(l state.Leftover, err error) state.Leftover {
	l.Tries++
	l.Err = err.Error()
	if l.Tries == 3 {
		e.msg(state.MsgFailed, "supervisor", "", fmt.Sprintf("Cleaning up %s (from %s) keeps failing: %v. The supervisor keeps retrying; if it persists, the human (not an agent) removes it by hand.",
			leftoverName(l), l.Agent, err), true)
	}
	return l
}

// recordLeftover keeps a failed pane cleanup. Caller holds e.mu.
func (e *Engine) recordLeftover(l state.Leftover, err error) {
	e.St.Leftovers = append(e.St.Leftovers, e.failedLeftover(l, err))
}

// retryLeftovers retries pending cleanups. Caller holds e.mu. Panes are
// retried here; worktrees in the background (records stay until they succeed,
// and one already in flight is not started twice).
func (e *Engine) retryLeftovers(ctx context.Context) {
	var keep, freed []state.Leftover
	for _, l := range e.St.Leftovers {
		if l.Pane == "" {
			keep = append(keep, l)
			continue
		}
		ours, unsure, err := e.paneStillOurs(ctx, l)
		if err == nil && !ours {
			e.logf("pane %s of %s is gone or holds another terminal now: not closing it", l.Pane, leftoverName(l))
		} else if err == nil {
			err = e.Herdr.PaneClose(ctx, l.Pane)
		}
		if err == nil && unsure {
			// not closed, and its agent may still run there: the record stays
			// (checked again quietly each pass), and with it the checkout and
			// the scratch dir, until the pane is gone or another terminal's
			if !l.Unsure {
				l.Unsure = true
				kept := ""
				if l.Worktree != "" {
					kept = fmt.Sprintf(" Its worktree %s is kept too, and not given to anyone else.", l.Worktree)
				}
				e.msg(state.MsgFYI, "supervisor", "", fmt.Sprintf("Pane %s (from %s) could not be closed earlier, and which terminal it holds now cannot be told. "+
					"It was not closed: if it is still %s's, the human (not an agent) closes it by hand; cleanup goes on once it is gone.%s", l.Pane, l.Agent, l.Agent, kept), false)
			}
			keep = append(keep, l)
			continue
		}
		if err == nil || herdr.IsCode(err, "pane_not_found") {
			e.logf("cleanup of %s done on retry", leftoverName(l))
			if e.St.Agents[l.Agent] == nil {
				e.dropScratch(l.Agent) // its agent is gone with the pane
			}
			if l.Worktree != "" { // its checkout can go now
				freed = append(freed, state.Leftover{Agent: l.Agent, Worktree: l.Worktree, Branch: l.Branch, Delete: l.Delete, MergedSHA: l.MergedSHA, Since: e.Now()})
			}
			continue
		}
		keep = append(keep, e.failedLeftover(l, err))
	}
	e.St.Leftovers = keep
	for _, l := range freed {
		e.removeAsync(l)
	}
	for _, l := range keep {
		if l.Worktree != "" && l.Pane == "" {
			e.removeAsync(l)
		}
	}
}

func leftoverName(l state.Leftover) string {
	if l.Pane != "" {
		return "pane " + l.Pane
	}
	return "worktree " + l.Worktree
}

// Test scope: the label and `sup tests` are separate sources; the manual
// choice wins either way, and FullTests is the effective scope.

// migrateTestScope fills the split fields from state written by an older sup
// (FullTests + FullTestsManual only).
func migrateTestScope(it *state.Item) {
	if it.FullTestsManual && it.TestsManual == "" && it.FullTests != "" {
		it.TestsManual = it.FullTests
	}
	if !it.FullTestsManual && it.FullTestsLabel == "" && strings.HasPrefix(it.FullTests, "label ") {
		it.FullTestsLabel = it.FullTests
	}
}

func effectiveTestScope(it *state.Item) string {
	switch it.TestsManual {
	case "":
		return it.FullTestsLabel
	case "incremental":
		return ""
	}
	return it.TestsManual
}

// updateFromIssue applies what an issue says to its item: title, URL and the
// full-test label. Every path that reads an issue for a known item uses it.
func (e *Engine) updateFromIssue(ctx context.Context, it *state.Item, is tracker.Issue) {
	if is.Title != "" {
		it.Title = is.Title
	}
	if is.URL != "" {
		it.URL = is.URL
	}
	it.Milestone = is.Milestone
	e.applyBase(it, is)
	e.repickRole(it, is.Labels)
	label := ""
	if l := e.fullTestLabel(is.Labels); l != "" {
		label = "label `" + l + "`"
	}
	migrateTestScope(it)
	it.FullTestsLabel = label
	e.applyTestScope(ctx, it)
	e.fixLabelDirection(it, is.Labels)
}

// baseSyncEvery: how often the local base branch is checked against origin
// when nothing was merged (other people's merges move origin too).
const baseSyncEvery = 5 * time.Minute

// syncBase keeps the local base branch (main) fast-forwarded to origin's, so
// the main checkout does not fall behind as PRs merge (policy.sync_base). It
// runs off the lock: git may fetch. A skip is logged when its reason changes;
// a diverged branch is also brought to the coordinator once a day.
func (e *Engine) syncBase(ctx context.Context) {
	e.mu.Lock()
	others := e.otherBases()
	due := (e.Cfg.Policy.SyncBase || len(others) > 0) && !e.baseSyncing && !e.draining && (e.baseSyncDue || e.lastBaseSync.IsZero() || e.Now().Sub(e.lastBaseSync) >= baseSyncEvery)
	if due {
		e.baseSyncDue, e.lastBaseSync, e.baseSyncing = false, e.Now(), true
		// registered under the lock that checked draining: Quiesce sets it
		// under the same lock, so it either sees this sync or none starts
		e.wg.Add(1)
	}
	e.mu.Unlock()
	if !due {
		return
	}
	// in the background: a slow fetch must not hold up the loop that polls
	// workers, checks claims and delivers to the coordinator
	go func() {
		defer e.wg.Done()
		e.fetchBases(ctx, others)
		e.runSyncBase(ctx)
	}()
}

// fetchBases keeps origin's copy of the other branches items work on
// current: what their reviews and takeovers compare with. Off the lock.
func (e *Engine) fetchBases(ctx context.Context, bases []string) {
	for _, b := range bases {
		if err := e.WT.FetchBranch(ctx, b); err != nil {
			e.mu.Lock()
			e.logf("branch %s: fetching it from origin failed: %v", b, err)
			e.mu.Unlock()
		}
	}
}

func (e *Engine) runSyncBase(ctx context.Context) {
	defer func() {
		e.mu.Lock()
		e.baseSyncing = false
		e.mu.Unlock()
	}()
	if !e.Cfg.Policy.SyncBase {
		return
	}
	done, err := e.WT.SyncBase(ctx)
	e.mu.Lock()
	defer e.mu.Unlock()
	if done != "" {
		e.logf("base branch: %s", done)
	}
	skip := ""
	if err != nil {
		skip = err.Error()
	}
	if skip != "" && skip != e.baseSkip {
		e.logf("base branch not synced: %s", skip)
		var h interface{ NeedsHumanFix() bool }
		if errors.As(err, &h) && h.NeedsHumanFix() {
			e.notice("base-diverged", 24*time.Hour, state.MsgFYI, "", "The local base branch was not updated: "+skip+
				". New worktrees are unaffected (they start from origin), but the main checkout is stale until this is resolved.", false)
		}
	}
	e.baseSkip = skip
}

// Orphan sweep: our worktrees that no agent uses and no active item needs
// (missed by older versions, or left by a crash) are removed after a grace
// period, only if that loses nothing.
var (
	orphanSweepEvery = time.Hour
	orphanGrace      = 24 * time.Hour
)

// purgeAttic deletes what the attic holds that may go now (see
// gitwt.PurgeAttic) and says once what it keeps.
func (e *Engine) purgeAttic(ctx context.Context) {
	gone, kept, err := e.WT.PurgeAttic(ctx)
	for _, p := range gone {
		e.logf("attic: deleted %s (nothing in it but ignored files)", p)
	}
	if err != nil {
		e.logf("attic: %v", err)
	}
	if len(kept) == 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for p, why := range kept {
		e.notice("attic-"+p, 0, state.MsgFYI, "", fmt.Sprintf("The attic keeps %s: %s. For the human (not for agents): look at it, then `git worktree remove --force %s` when it is not needed.",
			p, why, p), false)
	}
}

func (e *Engine) sweepOrphans(ctx context.Context) {
	e.mu.Lock()
	due := !e.sweeping && !e.draining && (e.lastSweep.IsZero() || e.Now().Sub(e.lastSweep) >= orphanSweepEvery)
	if due {
		e.sweeping, e.lastSweep = true, e.Now()
		e.wg.Add(1) // under the lock that checked draining (see syncBase)
	}
	e.mu.Unlock()
	if !due {
		return
	}
	go func() {
		defer e.wg.Done()
		e.purgeAttic(ctx)
		list, err := e.WT.List(ctx)
		e.mu.Lock()
		defer e.mu.Unlock()
		defer e.save()
		e.sweeping = false
		e.sweepScratch()
		if err != nil {
			e.logf("orphan sweep: %v", err)
			return
		}
		e.markOrphans(list)
	}()
}

// dropScratch deletes an agent's scratch dir ($SUP_SCRATCH). Caller holds e.mu.
func (e *Engine) dropScratch(name string) {
	if name == "" {
		return
	}
	if err := os.RemoveAll(e.Cfg.ScratchDir(name)); err != nil {
		e.logf("scratch %s: %v", name, err)
	}
}

// sweepScratch deletes scratch dirs of agents that are gone (a failed or
// cancelled spawn, a crash), once nothing has changed in them for
// orphanGrace: an agent whose pane could not be closed may still write
// there. Caller holds e.mu.
func (e *Engine) sweepScratch() {
	ents, err := os.ReadDir(filepath.Join(e.Cfg.RunDir(), "scratch"))
	if err != nil || e.spawning > 0 {
		return
	}
	mayRun := map[string]bool{} // agents an unidentified pane may still run (older marks)
	for _, o := range e.St.Orphans {
		if _, a := orphanPane(o); a != "" {
			mayRun[a] = true
		}
	}
	for _, d := range ents {
		if _, live := e.St.Agents[d.Name()]; live || e.paneLeft(d.Name()) || mayRun[d.Name()] {
			continue
		}
		// the newest change anywhere in it: rewriting a file does not touch
		// the directory's own time
		if t, err := newestChange(filepath.Join(e.Cfg.RunDir(), "scratch", d.Name())); err != nil || time.Since(t) < orphanGrace {
			continue
		}
		e.dropScratch(d.Name())
	}
}

// newestChange is the latest modification time of dir or anything in it.
func newestChange(dir string) (time.Time, error) {
	var newest time.Time
	err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if fi, err := d.Info(); err == nil && fi.ModTime().After(newest) {
			newest = fi.ModTime()
		}
		return nil
	})
	return newest, err
}

// markOrphans notes which listed worktrees are orphans and removes those past
// the grace period. Caller holds e.mu.
func (e *Engine) markOrphans(list map[string]string) {
	paths, branches := map[string]bool{}, map[string]bool{}
	for _, a := range e.St.Agents {
		paths[a.Worktree] = true
		branches[a.Branch] = true
	}
	for _, it := range e.St.Items {
		if it.Active() {
			paths[it.KeptWorktree] = true
			branches[it.KeptBranch] = true
			branches[itemBranch(it)] = true
		}
	}
	if e.St.Orphans == nil {
		e.St.Orphans = map[string]state.Orphan{}
	}
	for p := range e.St.Orphans {
		if _, ok := list[p]; !ok {
			delete(e.St.Orphans, p) // gone
		}
	}
	now := e.Now()
	for path, branch := range list {
		if paths[path] || (branch != "" && branches[branch]) || e.removalPending(path) {
			if e.St.Orphans[path].Left == "" { // a Left mark stays: the human decides
				delete(e.St.Orphans, path)
			}
			continue
		}
		o, seen := e.St.Orphans[path]
		switch {
		case o.Left != "":
			// left alone before (uncommitted work): the human decides
		case !seen:
			e.St.Orphans[path] = state.Orphan{Seen: now}
		case now.Sub(o.Seen) >= orphanGrace:
			delete(e.St.Orphans, path)
			e.logf("orphan sweep: removing unused worktree %s (%s)", path, branch)
			e.removeAsync(state.Leftover{Agent: "orphan sweep", Worktree: path, Branch: branch, Careful: true, Since: now})
		}
	}
}

// deleteMergedBranch removes a merged PR's remote sup/* branch, in the
// background, only while it still points at the merged commit. Caller holds e.mu.
func (e *Engine) deleteMergedBranch(p tracker.PR) {
	if !e.Cfg.Policy.DeleteMergedBranches || !strings.HasPrefix(p.HeadRef, "sup/") || p.CrossRepo || p.HeadSHA == "" {
		return
	}
	if e.draining || e.St.Offline {
		e.logf("PR #%d merged; remote branch %s kept: shutting down or offline", p.Number, p.HeadRef)
		return
	}
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := e.WT.DeleteRemoteBranch(ctx, p.HeadRef, p.HeadSHA); err != nil {
			e.logf("PR #%d merged; remote branch %s kept: %v", p.Number, p.HeadRef, err)
			return
		}
		e.logf("PR #%d merged; remote branch %s deleted (or already gone)", p.Number, p.HeadRef)
	}()
}
