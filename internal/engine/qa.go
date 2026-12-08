package engine

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/shaun/supervisor/internal/state"
	"github.com/shaun/supervisor/internal/tracker"
)

// Acceptance (role qa). A qa agent checks finished work against the issues
// it was for, from a detached checkout of the base branch: a milestone's
// issues once they are all done, or every issue of the repository once all
// are done. It fixes nothing: each problem becomes a new issue (in the
// milestone), which the team works on like any other; when those are done,
// the milestone is finished again and the next round re-checks.
//
// Targets: "all", or "milestone:<title>".

const qaAll = "all"

// qaConfirmEvery spaces out the per-milestone check of a milestone that
// looks done but is not confirmed (renamed, deleted, or the list lags).
var qaConfirmEvery = 5 * time.Minute

func qaMilestone(target string) (string, bool) { return strings.CutPrefix(target, "milestone:") }

func qaLabel(target string) string {
	if ms, ok := qaMilestone(target); ok {
		return fmt.Sprintf("milestone %q", ms)
	}
	return "the whole project (all issues)"
}

func qaSpawnHint(target string) string {
	if ms, ok := qaMilestone(target); ok {
		if !plainWordRe.MatchString(ms) {
			ms = shellQuote(ms)
		}
		return fmt.Sprintf("`sup spawn qa --milestone %s`", ms)
	}
	return "`sup spawn qa --all`"
}

// qaTrack returns (creating) a target's acceptance record. Caller holds e.mu.
func (e *Engine) qaTrack(target string) *state.QATrack {
	if e.St.QA == nil {
		e.St.QA = map[string]*state.QATrack{}
	}
	t := e.St.QA[target]
	if t == nil {
		t = &state.QATrack{}
		e.St.QA[target] = t
	}
	return t
}

// qaActive is the running acceptance item of a target, if any.
func (e *Engine) qaActive(target string) *state.Item {
	for _, it := range e.St.Items {
		if it.QATarget == target && it.Active() {
			return it
		}
	}
	return nil
}

// qaTriggers arms targets that have open issues and starts acceptance for
// armed targets that are now done. Caller holds e.mu; issues is the open
// list the tracker just returned.
func (e *Engine) qaTriggers(ctx context.Context, issues []tracker.Issue) {
	if e.Roles["qa"] == nil {
		return
	}
	open := map[string]int{}
	anyWanted := false
	for _, is := range issues {
		if is.Milestone != "" {
			open[is.Milestone]++
		}
		if e.wanted(is) {
			anyWanted = true
			if is.Milestone != "" { // arms only with work the team takes
				e.qaTrack("milestone:" + is.Milestone).Armed = true
			}
		}
	}
	if anyWanted {
		e.qaTrack(qaAll).Armed = true
	}
	if e.St.Paused || e.draining {
		return // armed targets wait
	}
	if e.Cfg.Policy.QAMilestones {
		activeQA := map[string]bool{}
		busyMS := map[string]bool{}
		for _, it := range e.St.Items {
			if !it.Active() {
				continue
			}
			if it.QATarget != "" {
				activeQA[it.QATarget] = true
			}
			if it.Milestone != "" {
				busyMS[it.Milestone] = true
			}
		}
		var targets []string
		for t := range e.St.QA {
			targets = append(targets, t)
		}
		sort.Strings(targets)
		for _, t := range targets {
			ms, ok := qaMilestone(t)
			if !ok || !e.St.QA[t].Armed || open[ms] > 0 || activeQA[t] || busyMS[ms] {
				continue
			}
			// the open list may be cut by its limit: ask about this milestone
			mc, ok := e.Tracker.(tracker.MilestoneCounter)
			if last, asked := e.qaAsked[t]; !ok || (asked && e.Now().Sub(last) < qaConfirmEvery) {
				continue
			}
			n, err := mc.OpenInMilestone(ctx, ms)
			if err != nil || n > 0 {
				if e.qaAsked == nil {
					e.qaAsked = map[string]time.Time{}
				}
				e.qaAsked[t] = e.Now() // not confirmed: ask again later, not every pass
				if err != nil {
					e.logf("qa: milestone %q looks done, but checking it failed: %v", ms, err)
				}
				continue
			}
			delete(e.qaAsked, t)
			if b := e.milestoneOffBase(ms); b != "" {
				// acceptance checks the base branch: the work merged into b is not there
				e.notice("qa-base-"+t, 0, state.MsgFYI, "", fmt.Sprintf(
					"Milestone %q is done, but its acceptance did not start: some of its issues target %s, and acceptance checks %s only. "+
						"Start it yourself if it makes sense: `sup spawn qa --milestone %q`.", ms, b, e.WT.BaseBranch(), ms), false)
				continue
			}
			e.qaAuto(t)
		}
	}
	if e.Cfg.Policy.QAFull {
		// every issue of the repository is the scope: none may be open, in
		// scope or not. The list above may be narrowed by the tracker query
		// itself (jira_jql) or cut by its limit: the tracker confirms.
		if t := e.St.QA[qaAll]; t != nil && t.Armed && len(issues) == 0 && e.qaActive(qaAll) == nil && !e.anyActive() && e.allClosed(ctx) {
			e.qaAuto(qaAll)
		}
	}
}

// allClosed asks the tracker whether the whole repository (or Jira project)
// has no open issue, spaced out like the milestone check. A tracker that
// cannot count says nothing more than the list. Caller holds e.mu.
func (e *Engine) allClosed(ctx context.Context) bool {
	oc, ok := e.Tracker.(tracker.OpenCounter)
	if !ok {
		return true
	}
	if last, asked := e.qaAsked[qaAll]; asked && e.Now().Sub(last) < qaConfirmEvery {
		return false
	}
	n, err := oc.OpenIssues(ctx)
	if err != nil || n > 0 {
		if e.qaAsked == nil {
			e.qaAsked = map[string]time.Time{}
		}
		e.qaAsked[qaAll] = e.Now()
		if err != nil {
			e.logf("qa: every listed issue is done, but counting the whole project's open issues failed: %v", err)
			if !e.qaFullWarned {
				e.qaFullWarned = true
				e.msg(state.MsgFYI, "supervisor", "", fmt.Sprintf("Full acceptance is due, but whether every issue of the project is closed cannot be checked: %v. "+
					"It starts once that works; `sup spawn qa --all` starts it now.", err), false)
			}
		}
		return false
	}
	delete(e.qaAsked, qaAll)
	e.qaFullWarned = false
	return true
}

// milestoneBusy: a local item of the milestone is still going (an issue
// closes at merge, its cleanup comes after).
func (e *Engine) milestoneBusy(ms string) bool {
	for _, it := range e.St.Items {
		if it.Active() && it.Milestone == ms {
			return true
		}
	}
	return false
}

// milestoneOffBase is a branch other than the base that issues of the
// milestone target, or "" (ms "": of any milestone or none).
func (e *Engine) milestoneOffBase(ms string) string {
	for _, it := range e.St.SortedItems() {
		if it.Kind == state.KindIssue && (ms == "" || it.Milestone == ms) && it.Base != "" {
			return it.Base
		}
	}
	return ""
}

func (e *Engine) anyActive() bool {
	for _, it := range e.St.Items {
		if it.Active() && !it.Retro { // (a retro is about past work)
			return true
		}
	}
	return false
}

// qaAuto starts the acceptance a finished target is due. With other
// supervisors on the repository (team mode, foreign claims) it only tells
// the coordinator: each would start one and file the same issues.
func (e *Engine) qaAuto(target string) {
	e.qaTrack(target).Armed = false
	why := ""
	if !e.Cfg.Policy.AutoDispatch {
		why = "auto_dispatch is off"
	}
	if why == "" && e.Cfg.Policy.Mode == "team" {
		why = "this repository is in team mode, so other people's supervisors may start one too"
	}
	for _, it := range e.St.SortedItems() {
		if why == "" && it.Foreign != nil {
			why = fmt.Sprintf("another supervisor works on this repository (%s, %s)", it.ID, describeForeign(it.Foreign))
		}
	}
	if why != "" {
		e.msgNow("supervisor", "", fmt.Sprintf("Every issue of %s is done. Acceptance was not started automatically: %s. Start it on one machine with %s.",
			qaLabel(target), why, qaSpawnHint(target)))
		return
	}
	e.newQA(target, "", false)
}

// newQA queues an acceptance item. Automatic rounds beyond qa_max_rounds
// wait for the coordinator. Caller holds e.mu.
func (e *Engine) newQA(target, extra string, explicit bool) *state.Item {
	t := e.qaTrack(target)
	t.Armed = false
	now := e.Now()
	key := fmt.Sprint(e.St.NextTask)
	e.St.NextTask++
	id := "task-" + key
	task := "Acceptance of " + qaLabel(target)
	if extra = strings.TrimSpace(extra); extra != "" {
		task += "\nExtra instructions from the coordinator: " + extra
	}
	it := &state.Item{ID: id, Kind: state.KindTask, Key: key, Role: "qa", Task: task, QATarget: target, QARound: t.Rounds + 1,
		Phase: state.PhaseQueued, Created: now, Updated: now, Priority: explicit,
		TestsManual: "acceptance", FullTests: "acceptance", FullTestsManual: true}
	e.St.Items[id] = it
	round := fmt.Sprintf("round %d", it.QARound)
	if max := e.Cfg.Policy.QAMaxRounds; !explicit && max > 0 && it.QARound > max {
		it.Held, it.HeldWhy = true, fmt.Sprintf("acceptance filed issues %d rounds in a row", t.Rounds)
		e.msg(state.MsgFailed, "supervisor", id, fmt.Sprintf("Acceptance of %s has filed issues %d rounds in a row (qa_max_rounds = %d), so round %d waits for you. "+
			"Last report (%s):\n%s\nDecide: `sup unhold %s` for another round, or drop it (`sup hold %s \"why\"` keeps it parked).",
			qaLabel(target), t.Rounds, max, it.QARound, t.LastResult, clip(t.LastReport, 1500), id, id), true)
		return it
	}
	e.msg(state.MsgFYI, "supervisor", id, fmt.Sprintf("Acceptance of %s queued (%s, %s).", qaLabel(target), id, round), false)
	e.Kick()
	return it
}

// qaPrompt is the assignment text of an acceptance item.
func (e *Engine) qaPrompt(it *state.Item, t state.QATrack, wt string) string {
	all, inMS, newIssue := tracker.QACommands(e.Tracker.Name(), e.baseOf(it))
	var b strings.Builder
	fmt.Fprintf(&b, "Your assignment (%s): acceptance of %s, round %d.\n", it.ID, qaLabel(it.QATarget), it.QARound)
	if extra, ok := strings.CutPrefix(it.Task, "Acceptance of "+qaLabel(it.QATarget)+"\n"); ok {
		b.WriteString(extra + "\n")
	}
	fmt.Fprintf(&b, "Your worktree %s is a detached checkout of %s: the merged work. Do not commit or push from it.\n", wt, e.WT.BaseRef())
	ms, isMS := qaMilestone(it.QATarget)
	if isMS {
		fmt.Fprintf(&b, "Scope: every issue in milestone %q. List them: %s.\n", ms, strings.ReplaceAll(inMS, "<title>", ms))
		fmt.Fprintf(&b, "File each problem as its own issue IN THAT MILESTONE: %s. ", strings.ReplaceAll(newIssue, "<title>", ms))
	} else {
		fmt.Fprintf(&b, "Scope: every issue of the repository, open and closed. List them: %s.\n", all)
		fmt.Fprintf(&b, "File each problem as its own issue: %s (keep the milestone of the issue it belongs to, or leave it out). ", newIssue)
		if len(e.bases()) > 1 || e.milestoneOffBase("") != "" {
			fmt.Fprintf(&b, "Issues whose branch (ref) is not %s are worked on another branch, not in this checkout: leave them out. ", e.WT.BaseBranch())
		}
	}
	b.WriteString("Start each title with `QA: `.\n")
	if it.QARound == 1 && t.LastResult == "PASS" && t.LastSHA != "" {
		fmt.Fprintf(&b, "\nThe last acceptance of this scope passed at %s (%s). Re-run the full test suite and walk the main flows again, "+
			"but check requirement by requirement only the issues closed since then (`git log %s..HEAD` shows what changed).\n",
			short(t.LastSHA), t.Last.Format("2006-01-02"), t.LastSHA)
	}
	if it.QARound > 1 && t.LastReport != "" {
		fmt.Fprintf(&b, "\nThe previous round (%s, at %s) reported:\n\n%s\n\n"+
			"Its issues have been worked on since. Re-check those findings first, then the flows they touch, and look for regressions. "+
			"Re-check the rest only where the fixes changed it.\n", t.LastResult, short(t.LastSHA), clip(t.LastReport, 4000))
	}
	if it.Respawns > 0 {
		b.WriteString("\nA previous qa agent on this task exited. Before filing anything, look for the `QA: ` issues it already filed, so nothing is filed twice.\n")
	}
	fmt.Fprintf(&b, "\nFollow your role. Report with `sup report done -F <file>`; the report must contain the lines\n"+
		"`Result: PASS` or `Result: FAIL`, and under `Issues:` one line per issue you filed (`- %s <title>`).", IssueRefFormat(e.Tracker.Name()))
	if isMS {
		fmt.Fprintf(&b, " FAIL needs at least one issue, each in milestone %q. A PASS may list non-blocking follow-ups, filed outside the milestone.", ms)
	} else {
		b.WriteString(" FAIL needs at least one issue. A PASS may list non-blocking follow-ups.")
	}
	return b.String()
}

var (
	plainWordRe = regexp.MustCompile(`^[A-Za-z0-9._/+-]+$`)
	qaResultRe  = regexp.MustCompile(`(?im)^[ \t*_>#-]*result[ \t*_]*:[ \t*_]*(pass|fail)\b`)
	qaIssuesRe  = regexp.MustCompile(`(?im)^[ \t*_#]*issues[ \t*_]*:[ \t*_]*$`)
	qaHeadRe    = regexp.MustCompile(`^(#+\s|[A-Za-z][^:\n]{0,40}:\s*$)`)
)

// qaIssueSection is the block under the `Issues:` line, up to the next
// heading.
func qaIssueSection(text string) string {
	loc := qaIssuesRe.FindStringIndex(text)
	if loc == nil {
		return ""
	}
	var out []string
	items := false
	for _, ln := range strings.Split(text[loc[1]:], "\n") {
		t := strings.TrimSpace(ln)
		isItem := itemRe.MatchString(ln)
		switch {
		case t == "":
		case isItem && !strings.HasPrefix(ln, " ") && !strings.HasPrefix(ln, "\t"):
			items = true
		case isItem: // a sub-item belongs to the entry above
		case items || qaHeadRe.MatchString(t):
			return strings.Join(out, "\n") // the list ended
		}
		out = append(out, ln)
	}
	return strings.Join(out, "\n")
}

// qaDone checks an acceptance report and records it. Caller holds e.mu; an
// error refuses the report (the agent fixes it and reports again).
func (e *Engine) qaDone(ctx context.Context, a *state.Agent, it *state.Item, text string) error {
	m := qaResultRe.FindStringSubmatch(text)
	if m == nil {
		return fmt.Errorf("an acceptance report needs a line `Result: PASS` or `Result: FAIL`, and under `Issues:` the issues you filed. Report again")
	}
	pass := strings.EqualFold(m[1], "pass")
	result := "FAIL"
	if pass {
		result = "PASS"
	}
	var refs []string
	if e.Tracker.Name() != "none" {
		var bad []string
		refs, bad = followUpRefs(qaIssueSection(text), tracker.IssueHost(e.Tracker.Name()) == "jira")
		format := IssueRefFormat(e.Tracker.Name())
		if len(bad) > 0 {
			return fmt.Errorf("these `Issues:` entries do not start with an issue: %s. List each as `- %s <title>`, then report again", strings.Join(quoteAll(bad), "; "), format)
		}
		if !pass && len(refs) == 0 {
			return fmt.Errorf("Result: FAIL lists no issue. File each problem as its own issue and list it under `Issues:` as `- %s <title>` (the team only works on issues), then report again", format)
		}
		ms, isMS := qaMilestone(it.QATarget)
		for _, k := range refs {
			is, err := e.Tracker.GetIssue(ctx, k)
			if err != nil {
				return fmt.Errorf("issue %s not found on %s (%v). File it, or fix the number, then report again", k, e.Tracker.Name(), err)
			}
			if is.State != "open" {
				return fmt.Errorf("issue %s is %s; list the open issues you filed for this acceptance", k, is.State)
			}
			if !e.wanted(is) {
				return fmt.Errorf("issue %s is left out by this team's tracker filters (authors, labels), so nobody would work on it. File it so that it is in scope (your account as author, the labels the team takes), then report again", k)
			}
			switch {
			case isMS && !pass && is.Milestone != ms:
				return fmt.Errorf("issue %s is not in milestone %q (it is in %q). Set its milestone, so the next acceptance round waits for it, then report again", k, ms, is.Milestone)
			case isMS && pass && is.Milestone == ms:
				return fmt.Errorf("Result: PASS, but issue %s is open in milestone %q, so the milestone is not done. Report FAIL, or move a non-blocking follow-up out of the milestone", k, ms)
			}
		}
	}
	t := e.qaTrack(it.QATarget)
	sha, err := e.WT.Head(ctx, a.Worktree)
	if err != nil {
		e.logf("qa %s: commit of %s: %v", it.ID, a.Worktree, err)
	}
	it.QASHA = sha
	t.LastResult, t.LastReport, t.LastSHA, t.Last = result, clip(text, 8000), sha, e.Now()
	t.Armed = false // set again by issues still open in the target, not by ones seen while this round ran
	if pass && len(refs) == 0 {
		t.Rounds = 0
	} else {
		t.Rounds = it.QARound
	}
	var named []string
	for _, r := range refs {
		if r[0] >= '0' && r[0] <= '9' {
			r = "#" + r
		}
		named = append(named, r)
	}
	next := ""
	switch {
	case len(named) > 0 && !pass:
		next = fmt.Sprintf(" Filed: %s. They are dispatched like any issue; acceptance runs again when they are done.", strings.Join(named, ", "))
	case len(named) > 0:
		next = fmt.Sprintf(" Non-blocking follow-ups: %s.", strings.Join(named, ", "))
	}
	at := ""
	if sha != "" {
		at = " at " + short(sha)
	}
	e.msgNow(a.Name, it.ID, fmt.Sprintf("Acceptance of %s (round %d)%s: %s.%s\n\n%s", qaLabel(it.QATarget), it.QARound, at, result, next, clip(text, 3000)))
	return nil
}
