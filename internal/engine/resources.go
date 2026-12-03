package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/shaun/supervisor/internal/state"
	"github.com/shaun/supervisor/internal/tracker"
)

// Workers record what they create (containers, servers, test data) in
// <run>/<agent>-resources.md as they go, and mark each line once it is
// handled: [removed], or [left: why] when they cannot remove it.
//
//   - An agent may not report the end of its work (cleaned, done, merged,
//     options) while its own record has unmarked lines: it still knows what
//     they are, so it finishes the job then.
//   - An agent that exited without doing so leaves unmarked lines: when the
//     item would be done, one agent is started to remove them (the sweep).
//   - When the item is done, sup deletes the records that are fully removed,
//     and the screenshots the tracker is confirmed to hold a copy of. What is
//     left is named to the coordinator.
//
// Guessing from names or ports instead would also stop and delete other
// agents' work on the same machine.

const (
	markRemoved = "[removed]"
	markLeft    = "[left:"
)

func (e *Engine) resourceRecord(agent string) string {
	return filepath.Join(e.Cfg.RunDir(), agent+"-resources.md")
}

func (e *Engine) shotsDir(agent string) string {
	return filepath.Join(e.Cfg.RunDir(), agent+"-shots")
}

func itemAgents(it *state.Item) []string {
	return slices.Compact(slices.Sorted(slices.Values(slices.Concat(it.WorkerNames, it.ReviewerNames))))
}

// listMark: the bullet or number an agent may start a record line with.
var listMark = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])?\s*`)

// recordLines sorts a record's lines: unmarked ones, and ones marked left.
// A missing record has none.
func recordLines(path string) (open, left []string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, nil
	}
	for _, l := range strings.Split(string(b), "\n") {
		bare := strings.TrimSpace(listMark.ReplaceAllString(l, ""))
		switch {
		case bare == "" || strings.HasPrefix(bare, "#"):
		case strings.HasPrefix(bare, markRemoved):
		case strings.HasPrefix(bare, markLeft):
			left = append(left, bare)
		default:
			open = append(open, bare)
		}
	}
	return open, left
}

// resourceRecords lists the records left by the named agents that are gone
// (one still running is using what it recorded), self aside. Records are
// handed on within a slot: a parked worker's environment waits for the
// worker that respawns, not for a reviewer.
func (e *Engine) resourceRecords(names []string, self string) []string {
	var found []string
	for _, n := range slices.Compact(slices.Sorted(slices.Values(names))) {
		if n == self || e.St.Agents[n] != nil {
			continue
		}
		if _, err := os.Stat(e.resourceRecord(n)); err == nil {
			found = append(found, e.resourceRecord(n))
		}
	}
	return found
}

// checkPID: a recorded PID may since belong to another process.
const checkPID = "Before you stop a recorded PID, run `ps -p <pid> -o pid=,lstart=,command=` and compare with the record: " +
	"if it differs, that process is gone and the PID is someone else's now, so mark the line `" + markRemoved + "` and stop nothing. "

// resourceRecordsText tells the agent cleaning up an item where the
// earlier agents' records are, and what to do without one.
func (e *Engine) resourceRecordsText(it *state.Item) string {
	const keep = "Screenshots under .supervisor/run/*-shots/ stay. "
	if found := e.resourceRecords(itemAgents(it), ""); len(found) > 0 {
		return "What the earlier agents created is recorded in " + strings.Join(found, ", ") + ": remove what is listed there and not marked, " +
			"by the PID or name it gives, and start each line you handled with `" + markRemoved + "` (or `" + markLeft + " <why>]` when you cannot remove it). " +
			checkPID + "Don't stop or delete anything those records don't list, and never by a pattern or a port; name what you found unlisted in your report. " + keep
	}
	return "There is no record of what the earlier agents created. Remove only what is certainly this work's (named after its agent or branch, or inside its worktree), " +
		"never by a pattern or a port (other agents run on this machine), and name everything you were unsure of in your report instead of removing it. " + keep
}

// earlierRecordsNote points an agent taking over an item at what the agents
// before it recorded: that is its to clean up too ("" without any).
func (e *Engine) earlierRecordsNote(found []string) string {
	if len(found) == 0 {
		return ""
	}
	return " Earlier workers on this item recorded what they created in " + strings.Join(found, ", ") +
		": what is not marked there is yours to clean up too, by the PID or name it gives (start each line you handled with `" + markRemoved + "`). " + checkPID
}

// endsWork: events after which the reporting agent is released.
var endsWork = map[string]bool{EvCleaned: true, EvDone: true, EvMerged: true, EvOptions: true}

// unhandledRecord refuses an event that ends an agent's work while a
// record it answers for still lists something not handled: its own, and
// those of the gone agents it took over from (it was handed them).
func (e *Engine) unhandledRecord(agent string, it *state.Item, event string) error {
	if !endsWork[event] {
		return nil
	}
	predecessors := it.WorkerNames
	switch event {
	case EvMerged:
		predecessors = it.ReviewerNames
	case EvCleaned:
		predecessors = itemAgents(it)
	}
	for _, path := range append([]string{e.resourceRecord(agent)}, e.resourceRecords(predecessors, agent)...) {
		open, _ := recordLines(path)
		if len(open) == 0 {
			continue
		}
		return fmt.Errorf("%d line(s) of %s are not marked handled, e.g. %q. Remove each by the PID or name it gives and start its line with `%s`, "+
			"or with `%s <why>]` when you cannot remove it (the human is told). Then report `%s` again",
			len(open), path, oneLine(open[0], 80), markRemoved, markLeft, event)
	}
	return nil
}

// sweepLeftovers: an item about to be done whose agents left unmarked
// records goes back to cleanup once, for one agent to remove what they
// list. Caller holds e.mu; true when the item was sent back.
func (e *Engine) sweepLeftovers(ctx context.Context, it *state.Item) bool {
	if it.LeftoverSweep || it.Held || it.Foreign != nil || e.St.OwnerWait[it.ID] {
		return false // (no agent would be started for it: it is done, and the notice names the records)
	}
	var open []string
	for _, n := range itemAgents(it) {
		if lines, _ := recordLines(e.resourceRecord(n)); len(lines) > 0 {
			open = append(open, e.resourceRecord(n))
		}
	}
	if len(open) == 0 {
		return false
	}
	if rv := e.St.Agents[it.Reviewer]; rv != nil {
		e.release(ctx, rv, "item over; its leftovers are swept")
	}
	it.Reviewer = ""
	it.LeftoverSweep, it.WorkerParked = true, false
	it.Phase, it.Updated = state.PhaseCleanup, e.Now()
	e.logf("%s: agents left resources not marked removed (%s): one agent removes them before it is done", it.ID, strings.Join(open, ", "))
	e.Kick()
	return true
}

// sweepText is the sweep agent's assignment.
func (e *Engine) sweepText(it *state.Item, ref string) string {
	what := e.itemLabel(it)
	if ref != "" {
		what = ref
	}
	return fmt.Sprintf("The work on %s is over, but agents that worked on it exited without removing what they created. "+
		"Your only job is to remove that. Do not change the code. Your worktree is a detached checkout for this; leave it clean. %s"+
		"Then run `sup report cleaned -m \"<what you removed, and what you could not>\"`.", what, e.resourceRecordsText(it))
}

// settleRecords runs when an item is done: records with every line removed
// are deleted, the rest named to the coordinator. Caller holds e.mu.
func (e *Engine) settleRecords(it *state.Item) {
	var notes []string
	for _, n := range itemAgents(it) {
		path := e.resourceRecord(n)
		if fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		open, left := recordLines(path)
		if len(open)+len(left) == 0 {
			if err := os.Remove(path); err != nil {
				e.logf("resource record %s: %v", path, err)
			}
			continue
		}
		notes = append(notes, fmt.Sprintf("%s (%d not removed, %d left on purpose)", path, len(open), len(left)))
	}
	if len(notes) == 0 {
		return
	}
	e.msg(state.MsgFYI, "supervisor", it.ID, fmt.Sprintf("%s is done, but its agents recorded resources that are still there: %s. "+
		"No agent comes back for them: tell the human, who removes them by the PID or name given "+
		"(check a PID with `ps -p <pid> -o pid=,lstart=,command=` first: it may belong to another process now).",
		e.itemLabel(it), strings.Join(notes, ", ")), false)
}

// imageHome lists where the tracker may hold copies of an item's
// screenshots: its issue and PR, and the issues its report names (filed by
// an audit).
func imageHome(it *state.Item) (issues []string, prs []int) {
	if it.Kind == state.KindIssue {
		issues = append(issues, it.Key)
	}
	for _, m := range issueRefRe.FindAllStringSubmatch(it.Summary, -1) {
		issues = append(issues, m[1])
	}
	if it.PR > 0 {
		prs = append(prs, it.PR)
	}
	return slices.Compact(slices.Sorted(slices.Values(issues))), prs
}

// settleShots deletes, once an item is done, each local screenshot the
// tracker holds a copy of (same name and size, checked now); the rest stay.
// Runs without e.mu (it calls the tracker).
func (e *Engine) settleShots(ctx context.Context, it state.Item) (deleted, kept int) {
	at, ok := e.Tracker.(tracker.Attacher)
	if !ok {
		return 0, 0
	}
	var dirs []string
	for _, n := range itemAgents(&it) {
		if fi, err := os.Lstat(e.shotsDir(n)); err == nil && fi.IsDir() {
			dirs = append(dirs, e.shotsDir(n))
		}
	}
	if len(dirs) == 0 {
		return 0, 0
	}
	hosted := map[string]bool{}
	issues, prs := imageHome(&it)
	add := func(kind, key string) bool {
		as, err := at.Attachments(ctx, kind, key)
		if err != nil {
			e.logf("%s screenshots kept: %s %s attachments: %v", it.ID, kind, key, err)
			return false
		}
		for _, a := range as {
			hosted[a.Name+"\x00"+strconv.FormatInt(a.Size, 10)] = true
		}
		return true
	}
	for _, k := range issues {
		if !add("issue", k) {
			return 0, 0
		}
	}
	for _, n := range prs {
		if !add("pr", strconv.Itoa(n)) {
			return 0, 0
		}
	}
	for _, d := range dirs {
		deleted, kept = deleteHosted(d, hosted, deleted, kept)
		removeEmptyDirs(d)
	}
	e.logf("%s screenshots: %d deleted (the tracker holds them), %d kept", it.ID, deleted, kept)
	return deleted, kept
}

// deleteHosted walks dir and deletes regular files whose name and size the
// tracker holds; symlinks and everything else stay.
func deleteHosted(dir string, hosted map[string]bool, deleted, kept int) (int, int) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return deleted, kept
	}
	for _, en := range ents {
		p := filepath.Join(dir, en.Name())
		fi, err := os.Lstat(p)
		switch {
		case err != nil:
			kept++
		case fi.IsDir():
			deleted, kept = deleteHosted(p, hosted, deleted, kept)
		case !fi.Mode().IsRegular():
			kept++
		case hosted[en.Name()+"\x00"+strconv.FormatInt(fi.Size(), 10)]:
			if os.Remove(p) == nil {
				deleted++
			} else {
				kept++
			}
		default:
			kept++
		}
	}
	return deleted, kept
}

// removeEmptyDirs removes dir and its subdirectories when they hold nothing
// (os.Remove refuses a directory that is not empty).
func removeEmptyDirs(dir string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, en := range ents {
		if fi, err := os.Lstat(filepath.Join(dir, en.Name())); err == nil && fi.IsDir() {
			removeEmptyDirs(filepath.Join(dir, en.Name()))
		}
	}
	_ = os.Remove(dir)
}
