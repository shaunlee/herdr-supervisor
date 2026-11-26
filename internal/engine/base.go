package engine

import (
	"fmt"
	"slices"
	"strings"

	"github.com/shaun/supervisor/internal/state"
	"github.com/shaun/supervisor/internal/tracker"
)

// Every item's work starts from one branch and merges into it: the issue's
// ref where the tracker keeps one (Gitea), the PR's base for a PR, else the
// base branch. Nothing is dispatched on a branch that cannot be told.

// baseOf is the branch an item's work starts from and merges into.
func (e *Engine) baseOf(it *state.Item) string {
	if it != nil && it.Base != "" {
		return it.Base
	}
	return e.WT.BaseBranch()
}

// baseRefOf is what an item's work is compared with (origin/<its base>).
func (e *Engine) baseRefOf(it *state.Item) string {
	if it == nil {
		return e.WT.BaseRef()
	}
	return e.WT.BaseRefOf(it.Base)
}

// bases are the branches issues target (tracker.bases), where the tracker
// records an issue's branch.
func (e *Engine) bases() []string {
	if !tracker.IssueBranches(e.Tracker.Name()) {
		return nil
	}
	return e.Cfg.Tracker.Bases
}

// otherBases are the branches besides the base that active items work on.
// Caller holds e.mu.
func (e *Engine) otherBases() []string {
	var out []string
	for _, it := range e.St.SortedItems() {
		if it.Active() && it.Base != "" && !slices.Contains(out, it.Base) {
			out = append(out, it.Base)
		}
	}
	return out
}

// basesText lists tracker.bases for the role texts ("" unless several).
func (e *Engine) basesText() string {
	if b := e.bases(); len(b) > 1 {
		return backticked(b)
	}
	return ""
}

// ownBase stores branch as an item's base: "" for the base branch.
func (e *Engine) ownBase(branch string) string {
	if branch == e.WT.BaseBranch() {
		return ""
	}
	return branch
}

// issueBase is the branch an issue's ref names, or why work cannot start
// from what it names.
func (e *Engine) issueBase(is tracker.Issue) (base, why string) {
	ref := strings.TrimSpace(is.Ref)
	bases := e.bases()
	switch {
	case strings.HasPrefix(ref, "refs/heads/"):
		ref = strings.TrimPrefix(ref, "refs/heads/")
	case strings.HasPrefix(ref, "refs/"):
		return "", fmt.Sprintf("its ref `%s` is not a branch", ref)
	}
	if rk, ok := e.Tracker.(interface{ RefsKnown() bool }); ok && !rk.RefsKnown() && len(bases) > 1 {
		return "", fmt.Sprintf("the %s CLI does not report an issue's branch (ref): upgrade it", e.Tracker.Name())
	}
	switch {
	case ref == "" && len(bases) > 1:
		return "", "it names no branch (ref), and this repository works on " + backticked(bases)
	case ref != "" && len(bases) > 0 && !slices.Contains(bases, ref):
		return "", fmt.Sprintf("its branch `%s` is not one of tracker.bases (%s)", ref, backticked(bases))
	}
	return e.ownBase(ref), ""
}

// branched: a branch was made for the item's work, from its base then.
func branched(it *state.Item) bool {
	return it.Worker != "" || it.PR > 0 || len(it.WorkerSessions) > 0 || it.KeptBranch != ""
}

// applyBase follows the issue's branch until work on it started; a change
// after that is the coordinator's call (the work grew from the old one).
func (e *Engine) applyBase(it *state.Item, is tracker.Issue) {
	base, why := e.issueBase(is)
	if !branched(it) {
		it.Base, it.BaseWhy = base, why
		return
	}
	switch {
	case why == "" && base == it.Base:
		it.BaseWhy = ""
	case why == "":
		it.BaseWhy = fmt.Sprintf("its branch changed to `%s` after work on it started from `%s`", orElse(base, e.WT.BaseBranch()), e.baseOf(it))
	default:
		it.BaseWhy = fmt.Sprintf("%s; work on it started from `%s`", why, e.baseOf(it))
	}
}

// baseDo says how to settle an item's branch.
func (e *Engine) baseDo(it *state.Item) string {
	if branched(it) {
		return fmt.Sprintf("set its branch back (`gt issue edit %s --ref %s`), or close it and file one for the other branch", it.Key, e.baseOf(it))
	}
	return fmt.Sprintf("give it the branch its work merges into: `gt issue edit %s --ref <branch>`", it.Key)
}
