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

	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

const baseSyncEvery = 5 * time.Minute

var (
	orphanSweepEvery = time.Hour
	orphanGrace      = 24 * time.Hour
)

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

func (e *Engine) retryCloses(ctx context.Context) {
	for _, it := range e.St.SortedItems() {
		if it.PendingClose == "" || e.St.OwnerWait[it.ID] {
			continue
		}
		if note := e.closeIssue(ctx, it, it.PendingClose); it.PendingClose != "" {
			e.notice("close-"+it.ID, e.Cfg.Timing.StaleClaim.Duration, state.MsgFailed, it.ID, fmt.Sprintf(
				"Issue #%s should be closed (%s is finished), but closing it keeps failing:%s Close it by hand if this persists.", it.Key, it.ID, note), true)
			continue
		}
		delete(e.St.Notices, "close-"+it.ID)
		e.logf("issue #%s closed on retry", it.Key)
	}
}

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
		e.St.Leftovers = append(e.St.Leftovers, l)
	case !ours:
		e.logf("pane %s of %s is gone or holds another terminal now: not closing it", pane, agent)
	default:
		if err := e.Herdr.PaneClose(ctx, pane); err != nil && !herdr.IsCode(err, "pane_not_found") {
			e.logf("close pane %s: %v (will retry)", pane, err)
			e.recordLeftover(l, err)
		}
	}
}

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
	if ag, err := e.Herdr.AgentGet(ctx, l.Pane); err == nil && ag.Name == l.Agent && ag.Name != "" {
		return true, false, nil
	}
	return false, true, nil
}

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

func (e *Engine) paneLeft(agent string) bool {
	return slices.ContainsFunc(e.St.Leftovers, func(l state.Leftover) bool { return l.Agent == agent && l.Pane != "" })
}

func (e *Engine) removeWorktree(agent, path, branch string, del bool, mergedSHA string) {
	if path == "" || path == e.Cfg.Root {
		return
	}
	for i := range e.St.Leftovers {
		if l := &e.St.Leftovers[i]; l.Agent == agent && l.Pane != "" && l.Worktree == "" {
			l.Worktree, l.Branch, l.Delete, l.MergedSHA = path, branch, del, mergedSHA
			e.logf("worktree %s waits until pane %s is closed", path, l.Pane)
			return
		}
	}
	e.removeAsync(state.Leftover{Agent: agent, Worktree: path, Branch: branch, Delete: del, MergedSHA: mergedSHA, Since: e.Now()})
}

func (e *Engine) removeAsync(l state.Leftover) {
	if e.removing[l.Worktree] {
		return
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

func (e *Engine) startRemovals() {
	if e.draining || e.offlineLocked() {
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
		if i >= 0 {
			e.St.Leftovers = slices.Delete(e.St.Leftovers, i, i+1)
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
			e.St.Leftovers = slices.Delete(e.St.Leftovers, i, i+1)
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

func (e *Engine) removalPending(path string) bool {
	return path != "" && (e.removing[path] || slices.ContainsFunc(e.St.Leftovers, func(l state.Leftover) bool { return l.Worktree == path }))
}

func leftoverAt(ls []state.Leftover, worktree string) int {
	return slices.IndexFunc(ls, func(l state.Leftover) bool { return l.Worktree == worktree && l.Pane == "" })
}

func (e *Engine) failedLeftover(l state.Leftover, err error) state.Leftover {
	l.Tries++
	l.Err = err.Error()
	if l.Tries == 3 {
		e.msg(state.MsgFailed, "supervisor", "", fmt.Sprintf("Cleaning up %s (from %s) keeps failing: %v. The supervisor keeps retrying; if it persists, the human (not an agent) removes it by hand.",
			leftoverName(l), l.Agent, err), true)
	}
	return l
}

func (e *Engine) recordLeftover(l state.Leftover, err error) {
	e.St.Leftovers = append(e.St.Leftovers, e.failedLeftover(l, err))
}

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
				e.dropScratch(l.Agent)
			}
			if l.Worktree != "" {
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

func (e *Engine) syncBase(ctx context.Context) {
	e.mu.Lock()
	others := e.otherBases()
	due := (e.Cfg.Policy.SyncBase || len(others) > 0) && !e.baseSyncing && !e.draining && (e.baseSyncDue || e.lastBaseSync.IsZero() || e.Now().Sub(e.lastBaseSync) >= baseSyncEvery)
	if due {
		e.baseSyncDue, e.lastBaseSync, e.baseSyncing = false, e.Now(), true
		e.wg.Add(1)
	}
	e.mu.Unlock()
	if !due {
		return
	}
	go func() {
		defer e.wg.Done()
		for _, b := range others {
			if err := e.WT.FetchBranch(ctx, b); err != nil {
				e.mu.Lock()
				e.logf("branch %s: fetching it from origin failed: %v", b, err)
				e.mu.Unlock()
			}
		}
		e.runSyncBase(ctx)
	}()
}

func (e *Engine) runSyncBase(ctx context.Context) {
	defer func() { e.mu.Lock(); e.baseSyncing = false; e.mu.Unlock() }()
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
		e.notice("attic-"+p, 0, state.MsgFYI, "", fmt.Sprintf("The attic keeps %s: %s. For the human (not for agents): look at it, then `git worktree remove --force %s` when it is not needed.", p, why, p), false)
	}
}

func (e *Engine) sweepOrphans(ctx context.Context) {
	e.mu.Lock()
	due := !e.sweeping && !e.draining && (e.lastSweep.IsZero() || e.Now().Sub(e.lastSweep) >= orphanSweepEvery)
	if due {
		e.sweeping, e.lastSweep = true, e.Now()
		e.wg.Add(1)
	}
	e.mu.Unlock()
	if !due {
		return
	}
	go func() {
		defer e.wg.Done()
		e.purgeAttic(ctx)
		e.sweepSessions()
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

func (e *Engine) dropScratch(name string) {
	if name != "" {
		if err := os.RemoveAll(e.Cfg.ScratchDir(name)); err != nil {
			e.logf("scratch %s: %v", name, err)
		}
	}
}

func (e *Engine) sweepScratch() {
	ents, err := os.ReadDir(filepath.Join(e.Cfg.RunDir(), "scratch"))
	if err != nil || e.spawning > 0 {
		return
	}
	mayRun := map[string]bool{}
	for _, o := range e.St.Orphans {
		if _, a := orphanPane(o); a != "" {
			mayRun[a] = true
		}
	}
	for _, d := range ents {
		if _, live := e.St.Agents[d.Name()]; live || e.paneLeft(d.Name()) || mayRun[d.Name()] {
			continue
		}
		if t, err := newestChange(filepath.Join(e.Cfg.RunDir(), "scratch", d.Name())); err == nil && time.Since(t) >= orphanGrace {
			e.dropScratch(d.Name())
		}
	}
}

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

func (e *Engine) markOrphans(list map[string]string) {
	paths, branches := map[string]bool{}, map[string]bool{}
	for _, a := range e.St.Agents {
		paths[a.Worktree], branches[a.Branch] = true, true
	}
	for _, it := range e.St.Items {
		if it.Active() {
			paths[it.KeptWorktree], branches[it.KeptBranch], branches[itemBranch(it)] = true, true, true
		}
	}
	if e.St.Orphans == nil {
		e.St.Orphans = map[string]state.Orphan{}
	}
	for p := range e.St.Orphans {
		if _, ok := list[p]; !ok {
			delete(e.St.Orphans, p)
		}
	}
	now := e.Now()
	for path, branch := range list {
		if paths[path] || (branch != "" && branches[branch]) || e.removalPending(path) {
			if e.St.Orphans[path].Left == "" {
				delete(e.St.Orphans, path)
			}
			continue
		}
		o, seen := e.St.Orphans[path]
		switch {
		case o.Left != "":
		case !seen:
			e.St.Orphans[path] = state.Orphan{Seen: now}
		case now.Sub(o.Seen) >= orphanGrace:
			delete(e.St.Orphans, path)
			e.logf("orphan sweep: removing unused worktree %s (%s)", path, branch)
			e.removeAsync(state.Leftover{Agent: "orphan sweep", Worktree: path, Branch: branch, Careful: true, Since: now})
		}
	}
}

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
