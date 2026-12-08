package engine

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/shaun/supervisor/internal/state"
	"github.com/shaun/supervisor/internal/tracker"
)

// Open PRs are merged into the base in memory after every merge (and every
// conflictScanEvery, for merges made elsewhere), so a coder hears about a
// conflict while it is small, not when the reviewer finally finds it.
var conflictScanEvery = 5 * time.Minute

// conflictCheck is one PR to check, with the item as it was when the scan
// started: a result for an item that moved on since is dropped.
type conflictCheck struct {
	id, phase, reviewSHA string
	pr                   int
	headRef, head        string
}

// conflictPhases: a PR exists and nobody has merged it yet.
var conflictPhases = phases(state.PhasePROpen, state.PhaseReviewing, state.PhaseFixing)

func (e *Engine) conflictCandidates() []conflictCheck {
	base := e.WT.BaseBranch()
	byPR := make(map[int][]*state.Item, len(e.St.Items))
	for _, it := range e.St.Items {
		if it.PR > 0 && e.conflictWatched(it) {
			byPR[it.PR] = append(byPR[it.PR], it)
		}
	}
	if len(byPR) == 0 {
		return nil
	}
	out := make([]conflictCheck, 0, len(byPR))
	for _, p := range e.lastPRs {
		if p.HeadSHA == "" || (p.BaseRef != "" && p.BaseRef != base) {
			continue
		}
		for _, it := range byPR[p.Number] {
			out = append(out, conflictCheck{id: it.ID, phase: it.Phase, reviewSHA: it.ReviewSHA, pr: p.Number, headRef: p.HeadRef, head: p.HeadSHA})
		}
	}
	return out
}

func (e *Engine) conflictWatched(it *state.Item) bool {
	return it.Active() && it.PR > 0 && conflictPhases[it.Phase] && !it.Held && it.Foreign == nil && !e.St.OwnerWait[it.ID]
}

// startConflictScan runs a scan in the background when one is due. Caller
// holds e.mu, after a good tracker read (lastPRs is current).
func (e *Engine) startConflictScan(ctx context.Context, now time.Time) {
	if e.conflictScanning || e.draining || e.offlineLocked() {
		return
	}
	cs := e.conflictCandidates()
	if len(cs) == 0 {
		return
	}
	due := e.conflictDue || now.Sub(e.lastConflictScan) >= conflictScanEvery
	for _, c := range cs {
		it := e.St.Items[c.id]
		due = due || (headOf(it.ConflictSeen) != c.head && e.conflictTried[c.id] != c.head)
	}
	if !due {
		return
	}
	e.conflictDue, e.lastConflictScan, e.conflictScanning = false, now, true
	for _, c := range cs {
		e.conflictTried[c.id] = c.head // checked or not, it waits for the next due scan
	}
	e.wg.Add(1) // under the lock that checked draining (see syncBase)
	go func() {
		defer e.wg.Done()
		e.runConflictScan(ctx, cs)
	}()
}

type conflictResult struct {
	conflictCheck
	base  string
	files []string
	err   error
}

func (e *Engine) runConflictScan(ctx context.Context, cs []conflictCheck) {
	defer func() {
		e.mu.Lock()
		e.conflictScanning = false
		e.mu.Unlock()
	}()
	base, err := e.WT.FetchBase(ctx)
	if err != nil {
		e.mu.Lock()
		if why := err.Error(); e.conflictLog[""] != why {
			e.conflictLog[""] = why
			e.logf("conflict check: %v", err)
		}
		e.mu.Unlock()
		return
	}
	e.mu.Lock()
	delete(e.conflictLog, "")
	e.mu.Unlock()
	rs := make([]conflictResult, len(cs))
	if len(cs) <= 1 {
		for i, c := range cs {
			r := conflictResult{conflictCheck: c}
			head, err := e.WT.PRCommit(ctx, c.pr, c.headRef, c.head)
			if err == nil {
				r.base, r.files, r.err = e.WT.Conflicts(ctx, base, head)
			} else {
				r.err = err
			}
			rs[i] = r
		}
	} else {
		sem := make(chan struct{}, 4)
		var wg sync.WaitGroup
		for i, c := range cs {
			wg.Add(1)
			go func(idx int, c conflictCheck) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				r := conflictResult{conflictCheck: c}
				head, err := e.WT.PRCommit(ctx, c.pr, c.headRef, c.head)
				if err == nil {
					r.base, r.files, r.err = e.WT.Conflicts(ctx, base, head)
				} else {
					r.err = err
				}
				rs[idx] = r
			}(i, c)
		}
		wg.Wait()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	for _, r := range rs {
		e.applyConflict(ctx, r)
	}
}

// applyConflict acts on one PR's merge check. Caller holds e.mu.
func (e *Engine) applyConflict(ctx context.Context, r conflictResult) {
	it := e.St.Items[r.id]
	if it == nil || it.PR != r.pr || it.Phase != r.phase || it.ReviewSHA != r.reviewSHA || !e.conflictWatched(it) || e.offlineLocked() {
		return
	}
	if r.err != nil {
		if why := r.err.Error(); e.conflictLog[it.ID] != why {
			e.conflictLog[it.ID] = why
			e.logf("%s: PR #%d not checked for conflicts with the base: %v", it.ID, it.PR, r.err)
		}
		return
	}
	delete(e.conflictLog, it.ID)
	key := r.base + ".." + r.head
	it.ConflictSeen, it.Conflicts = key, r.files
	if len(r.files) == 0 || headOf(it.ConflictTold) == r.head {
		return // clean, or the coder was told about this head already
	}
	cd := e.St.Agents[it.Worker]
	switch {
	case it.Phase == state.PhasePROpen && it.Reviewer == "":
		// not reviewed until it merges: the coder (or a replacement, whose
		// task prompt carries the conflict) resolves it first
		it.ConflictTold = key
		it.Phase, it.Findings, it.Tally, it.Updated = state.PhaseFixing, "", "", e.Now()
		note := ""
		if cd != nil && cd.Ready {
			note = e.handoff(ctx, cd, "[supervisor] "+e.conflictText(it, true))
		}
		e.msg(state.MsgFYI, "supervisor", it.ID, fmt.Sprintf("PR #%d conflicts with %s (%s): sent back to the coder before review%s.",
			it.PR, e.WT.BaseRef(), strings.Join(r.files, ", "), note), false)
	case it.Phase == state.PhaseFixing:
		it.ConflictTold = key
		if cd != nil && cd.Ready {
			e.handoff(ctx, cd, "[supervisor] The base branch moved while you fix the findings. "+e.conflictText(it, false))
		}
	}
	// reviewing: the round is not interrupted; its findings carry the
	// conflict to the coder (see EvFindings)
}

// conflictText tells the coder how to resolve it. Once a round has been
// reviewed, the base is merged in, not rebased onto: a rebase rewrites the
// commits the reviewer already checked, and the re-review falls back to a
// full round.
func (e *Engine) conflictText(it *state.Item, report bool) string {
	ref := e.WT.BaseRef()
	how := fmt.Sprintf("`git fetch origin`, then `git rebase %s` or `git merge %s`", ref, ref)
	if it.Rounds > 0 || it.ReviewedSHA != "" {
		how = fmt.Sprintf("`git fetch origin`, then `git merge %s` (not a rebase: that rewrites the commits already reviewed)", ref)
	}
	s := fmt.Sprintf("PR #%d no longer merges into %s: these files conflict: %s. Bring the base in with %s, resolve the conflicts, and run the affected tests.",
		it.PR, ref, strings.Join(it.Conflicts, ", "), how)
	if len(it.Conflicts) == 0 {
		// sent back for a conflict that the latest check no longer finds: a
		// predecessor may have pushed the resolution without reporting it
		s = fmt.Sprintf("PR #%d was sent back because it did not merge into %s. The latest check finds that it merges now, "+
			"so it may already be resolved: confirm with %s (nothing to merge is fine), and run the affected tests.", it.PR, ref, how)
	}
	if report {
		s += fmt.Sprintf(" Push to the same branch, then run `sup report pushed --pr %d -m \"<how you resolved them>\"`.", it.PR)
	} else {
		s += " Do it before you push this round's fixes."
	}
	return s
}

// headOf: the head of a "<base>..<head>" pair.
func headOf(pair string) string {
	if i := strings.LastIndex(pair, ".."); i >= 0 {
		return pair[i+2:]
	}
	return ""
}

// conflictFor: the conflict found at head, if that is what was checked last.
func conflictFor(it *state.Item, head string) bool {
	return head != "" && len(it.Conflicts) > 0 && strings.HasSuffix(it.ConflictSeen, ".."+head)
}

// mergeCheck merges head into the base as this machine last fetched it,
// locally (no fetch: the caller holds e.mu), and records the result on it.
// true: it conflicts. What cannot be told passes, logged; the background
// scan looks again.
func (e *Engine) mergeCheck(ctx context.Context, it *state.Item, p tracker.PR, head string) bool {
	if head == "" || (p.BaseRef != "" && p.BaseRef != e.WT.BaseBranch()) {
		return false
	}
	base, files, err := e.WT.Conflicts(ctx, e.WT.BaseRef(), head)
	if err != nil {
		e.logf("%s: PR #%d at %s not checked for conflicts with the base: %v", it.ID, it.PR, short(head), err)
		return false
	}
	it.ConflictSeen, it.Conflicts = base+".."+head, files
	return len(files) > 0
}
