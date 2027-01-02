package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

const qaAll = "all"

var (
	qaConfirmEvery = 5 * time.Minute
	plainWordRe    = regexp.MustCompile(`^[A-Za-z0-9._/+-]+$`)
	qaResultRe     = regexp.MustCompile(`(?im)^[ \t*_>#-]*result[ \t*_]*:[ \t*_]*(pass|fail)\b`)
	qaIssuesRe     = regexp.MustCompile(`(?im)^[ \t*_#]*issues[ \t*_]*:[ \t*_]*$`)
	qaHeadRe       = regexp.MustCompile(`^(#+\s|[A-Za-z][^:\n]{0,40}:\s*$)`)
	scopeRe        = regexp.MustCompile(`(?im)^[ \t#*_>-]*out[- ]of[- ]scope\b.*$`)
	issueRefRe     = regexp.MustCompile(`(?:#|/issues/)(\d+)\b`)
	jiraRefRe      = regexp.MustCompile(`\b([A-Z][A-Z0-9]+-\d+)\b`)
	findingRe      = regexp.MustCompile(`(?m)^[ \t]*(?:\d+[.)][ \t]+|[-*+][ \t]+)?(?:\*\*)?[\[(]?P([0-3])[\])]?(?:\*\*)?(?:[:：]|[ \t])`)
	tallyRe        = regexp.MustCompile(`(?m)^[ \t]*(P[0-3]x\d+(?:[ \t]+P[0-3]x\d+)*)[ \t]*$`)
	itemRe         = regexp.MustCompile(`^([ \t]*)(\d+[.)]|[-*+])[ \t]+(.*)$`)
	levelTagRe     = regexp.MustCompile(`^(?:\*\*)?[\[(]?P[0-3][\])]?(?:\*\*)?[:：]?[ \t]*`)
	leadRefRe      = regexp.MustCompile(`^(?:#(\d+)|\S*/issues/(\d+))\b`)
	leadJiraRe     = regexp.MustCompile(`^([A-Z][A-Z0-9]+-\d+)\b`)
	threadRefRe    = regexp.MustCompile(`(?i)\b(?:comment|thread)[ \t]*[:#][ \t]*(\d+)`)
	commentLevelRe = regexp.MustCompile(`^[ \t]*(?:\*\*)?[\[(]?P([0-3])[\])]?(?:\*\*)?(?:[:：\s]|$)`)
)

func formatRefs(refs []string) string {
	named := make([]string, len(refs))
	for i, r := range refs {
		if r[0] >= '0' && r[0] <= '9' {
			r = "#" + r
		}
		named[i] = r
	}
	return strings.Join(named, ", ")
}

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

func (e *Engine) qaTrack(target string) *state.QATrack {
	if e.St.QA == nil {
		e.St.QA = map[string]*state.QATrack{}
	}
	if e.St.QA[target] == nil {
		e.St.QA[target] = &state.QATrack{}
	}
	return e.St.QA[target]
}

func (e *Engine) qaActive(target string) *state.Item {
	for _, it := range e.St.Items {
		if it.QATarget == target && it.Active() {
			return it
		}
	}
	return nil
}

func (e *Engine) qaTriggers(ctx context.Context, issues []tracker.Issue) {
	if e.Roles["qa"] == nil {
		return
	}
	open, anyWanted := map[string]int{}, false
	for _, is := range issues {
		if is.Milestone != "" {
			open[is.Milestone]++
		}
		if e.wanted(is) {
			anyWanted = true
			if is.Milestone != "" {
				e.qaTrack("milestone:" + is.Milestone).Armed = true
			}
		}
	}
	if anyWanted {
		e.qaTrack(qaAll).Armed = true
	}
	if e.St.Paused || e.draining {
		return
	}
	if e.Cfg.Policy.QAMilestones {
		activeQA, busyMS := map[string]bool{}, map[string]bool{}
		for _, it := range e.St.Items {
			if it.Active() {
				if it.QATarget != "" {
					activeQA[it.QATarget] = true
				}
				if it.Milestone != "" {
					busyMS[it.Milestone] = true
				}
			}
		}
		for _, t := range slices.Sorted(maps.Keys(e.St.QA)) {
			ms, ok := qaMilestone(t)
			if !ok || !e.St.QA[t].Armed || open[ms] > 0 || activeQA[t] || busyMS[ms] {
				continue
			}
			mc, ok := e.Tracker.(tracker.MilestoneCounter)
			if last, asked := e.qaAsked[t]; !ok || (asked && e.Now().Sub(last) < qaConfirmEvery) {
				continue
			}
			if n, err := mc.OpenInMilestone(ctx, ms); err != nil || n > 0 {
				if e.qaAsked == nil {
					e.qaAsked = map[string]time.Time{}
				}
				e.qaAsked[t] = e.Now()
				if err != nil {
					e.logf("qa: milestone %q looks done, but checking it failed: %v", ms, err)
				}
				continue
			}
			delete(e.qaAsked, t)
			if b := e.milestoneOffBase(ms); b != "" {
				e.notice("qa-base-"+t, 0, state.MsgFYI, "", fmt.Sprintf(
					"Milestone %q is done, but its acceptance did not start: some of its issues target %s, and acceptance checks %s only. "+
						"Start it yourself if it makes sense: `sup spawn qa --milestone %q`.", ms, b, e.WT.BaseBranch(), ms), false)
				continue
			}
			e.qaAuto(t)
		}
	}
	if e.Cfg.Policy.QAFull {
		if t := e.St.QA[qaAll]; t != nil && t.Armed && len(issues) == 0 && e.qaActive(qaAll) == nil && !e.anyActive() && e.allClosed(ctx) {
			e.qaAuto(qaAll)
		}
	}
}

func (e *Engine) allClosed(ctx context.Context) bool {
	oc, ok := e.Tracker.(tracker.OpenCounter)
	if !ok {
		return true
	}
	if last, asked := e.qaAsked[qaAll]; asked && e.Now().Sub(last) < qaConfirmEvery {
		return false
	}
	if n, err := oc.OpenIssues(ctx); err != nil || n > 0 {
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

func (e *Engine) milestoneBusy(ms string) bool {
	for _, it := range e.St.Items {
		if it.Active() && it.Milestone == ms {
			return true
		}
	}
	return false
}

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
		if it.Active() && !it.Retro {
			return true
		}
	}
	return false
}

func (e *Engine) qaAuto(target string) {
	e.qaTrack(target).Armed = false
	why := ""
	switch {
	case !e.Cfg.Policy.AutoDispatch:
		why = "auto_dispatch is off"
	case e.Cfg.Policy.Mode == "team":
		why = "this repository is in team mode, so other people's supervisors may start one too"
	default:
		for _, it := range e.St.SortedItems() {
			if it.Foreign != nil {
				why = fmt.Sprintf("another supervisor works on this repository (%s, %s)", it.ID, describeForeign(it.Foreign))
				break
			}
		}
	}
	if why != "" {
		e.msgNow("supervisor", "", fmt.Sprintf("Every issue of %s is done. Acceptance was not started automatically: %s. Start it on one machine with %s.",
			qaLabel(target), why, qaSpawnHint(target)))
		return
	}
	e.newQA(target, "", false)
}

func (e *Engine) newQA(target, extra string, explicit bool) *state.Item {
	t := e.qaTrack(target)
	t.Armed = false
	now, key := e.Now(), strconv.Itoa(e.St.NextTask)
	e.St.NextTask++
	id, task := "task-"+key, "Acceptance of "+qaLabel(target)
	if extra = strings.TrimSpace(extra); extra != "" {
		task += "\nExtra instructions from the coordinator: " + extra
	}
	it := &state.Item{ID: id, Kind: state.KindTask, Key: key, Role: "qa", Task: task, QATarget: target, QARound: t.Rounds + 1,
		Phase: state.PhaseQueued, Created: now, Updated: now, Priority: explicit,
		TestsManual: "acceptance", FullTests: "acceptance", FullTestsManual: true}
	e.St.Items[id] = it
	if max := e.Cfg.Policy.QAMaxRounds; !explicit && max > 0 && it.QARound > max {
		it.Held, it.HeldWhy = true, fmt.Sprintf("acceptance filed issues %d rounds in a row", t.Rounds)
		e.msg(state.MsgFailed, "supervisor", id, fmt.Sprintf("Acceptance of %s has filed issues %d rounds in a row (qa_max_rounds = %d), so round %d waits for you. "+
			"Last report (%s):\n%s\nDecide: `sup unhold %s` for another round, or drop it (`sup close %s \"why\"`).",
			qaLabel(target), t.Rounds, max, it.QARound, t.LastResult, clip(t.LastReport, 1500), id, id), true)
		return it
	}
	e.msg(state.MsgFYI, "supervisor", id, fmt.Sprintf("Acceptance of %s queued (%s, round %d).", qaLabel(target), id, it.QARound), false)
	e.Kick()
	return it
}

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
		fmt.Fprintf(&b, "Scope: every issue in milestone %q. List them: %s.\nFile each problem as its own issue IN THAT MILESTONE: %s. ",
			ms, strings.ReplaceAll(inMS, "<title>", ms), strings.ReplaceAll(newIssue, "<title>", ms))
	} else {
		fmt.Fprintf(&b, "Scope: every issue of the repository, open and closed. List them: %s.\nFile each problem as its own issue: %s (keep the milestone of the issue it belongs to, or leave it out). ", all, newIssue)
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
	if it.Respawns > 0 || len(it.WorkerSessions) > 0 {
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

func qaIssueSection(text string) string {
	loc := qaIssuesRe.FindStringIndex(text)
	if loc == nil {
		return ""
	}
	var out []string
	items := false
	for _, ln := range strings.Split(text[loc[1]:], "\n") {
		t, isItem := strings.TrimSpace(ln), itemRe.MatchString(ln)
		switch {
		case t == "":
		case isItem && !strings.HasPrefix(ln, " ") && !strings.HasPrefix(ln, "\t"):
			items = true
		case isItem:
		case items || qaHeadRe.MatchString(t):
			return strings.Join(out, "\n")
		}
		out = append(out, ln)
	}
	return strings.Join(out, "\n")
}

func (e *Engine) qaDone(ctx context.Context, a *state.Agent, it *state.Item, text string) error {
	m := qaResultRe.FindStringSubmatch(text)
	if m == nil {
		return fmt.Errorf("an acceptance report needs a line `Result: PASS` or `Result: FAIL`, and under `Issues:` the issues you filed. Report again")
	}
	pass, result := strings.EqualFold(m[1], "pass"), "FAIL"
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
			switch {
			case err != nil:
				return fmt.Errorf("issue %s not found on %s (%v). File it, or fix the number, then report again", k, e.Tracker.Name(), err)
			case is.State != "open":
				return fmt.Errorf("issue %s is %s; list the open issues you filed for this acceptance", k, is.State)
			case !e.wanted(is):
				return fmt.Errorf("issue %s is left out by this team's tracker filters (authors, labels), so nobody would work on it. File it so that it is in scope (your account as author, the labels the team takes), then report again", k)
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
	t.LastResult, t.LastReport, t.LastSHA, t.Last, t.Armed, t.Rounds = result, clip(text, 8000), sha, e.Now(), false, it.QARound
	if pass && len(refs) == 0 {
		t.Rounds = 0
	}
	next, at := "", ""
	if len(refs) > 0 && !pass {
		next = fmt.Sprintf(" Filed: %s. They are dispatched like any issue; acceptance runs again when they are done.", formatRefs(refs))
	} else if len(refs) > 0 {
		next = fmt.Sprintf(" Non-blocking follow-ups: %s.", formatRefs(refs))
	}
	if sha != "" {
		at = " at " + short(sha)
	}
	e.msgNow(a.Name, it.ID, fmt.Sprintf("Acceptance of %s (round %d)%s: %s.%s\n\n%s", qaLabel(it.QATarget), it.QARound, at, result, next, clip(text, 3000)))
	return nil
}

type finding struct {
	level, start int
	line         string
}

func parseFindings(in string) []finding {
	type item struct {
		finding
		indent, kind string
	}
	var items []item
	labeled, off := map[[2]string]bool{}, 0
	for _, ln := range strings.SplitAfter(in, "\n") {
		text := strings.TrimRight(ln, "\r\n")
		f := finding{level: -1, start: off, line: strings.TrimSpace(text)}
		if m := findingRe.FindStringSubmatch(text + " "); m != nil {
			f.level = int(m[1][0] - '0')
		}
		if m := itemRe.FindStringSubmatch(text); m != nil {
			kind := "bullet"
			if m[2][0] >= '0' && m[2][0] <= '9' {
				kind = "number"
			}
			items = append(items, item{f, m[1], kind})
			if f.level >= 0 {
				labeled[[2]string{m[1], kind}] = true
			}
		} else if f.level >= 0 {
			items = append(items, item{f, "\x00", "plain"})
		}
		off += len(ln)
	}
	numbered := false
	for k := range labeled {
		numbered = numbered || k[1] == "number"
	}
	var out []finding
	for _, it := range items {
		if it.level >= 0 || labeled[[2]string{it.indent, it.kind}] || (it.kind == "number" && it.indent == "" && (numbered || len(labeled) == 0)) {
			out = append(out, it.finding)
		}
	}
	return out
}

func Tally(text string) (string, error) {
	text, _ = SplitScope(text)
	var n [4]int
	var missing []string
	total := 0
	for _, f := range parseFindings(text) {
		if f.level < 0 {
			missing = append(missing, oneLine(f.line, 80))
		} else {
			n[f.level]++
			total++
		}
	}
	if total > 0 && len(missing) > 0 {
		return "", fmt.Errorf("%d finding(s) have no severity: %s. Start every finding with its level ([P0]…[P3]), fix the tally, and report again",
			len(missing), strings.Join(quoteAll(missing), "; "))
	}
	if total == 0 {
		return "", fmt.Errorf("no finding has a severity. Start every finding with its level: [P0] blocks merge (security, data loss, broken build/tests, crash), " +
			"[P1] real bug or missing requirement, [P2] should fix (error handling the change gets wrong, a missing test for changed code, an edge case the issue covers or the change breaks), [P3] minor, in the changed lines. " +
			"Put the tally (e.g. `P1x3 P2x2`) on the first line, then report again")
	}
	var parts []string
	for lvl, c := range n {
		if c > 0 {
			parts = append(parts, fmt.Sprintf("P%dx%d", lvl, c))
		}
	}
	got := strings.Join(parts, " ")
	if m := tallyRe.FindStringSubmatch(text); m != nil {
		if stated := strings.Join(strings.Fields(m[1]), " "); stated != got {
			return "", fmt.Errorf("the tally line says %q, but the findings listed count %q. Fix the tally and report again", stated, got)
		}
	}
	return got, nil
}

func SplitScope(text string) (in, out string) {
	if loc := scopeRe.FindStringIndex(text); loc != nil {
		return text[:loc[0]], text[loc[0]:]
	}
	return text, ""
}

func IssueRefs(s string, jira bool) []string {
	re := issueRefRe
	if jira {
		re = jiraRefRe
	}
	var out []string
	seen := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(s, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

func followUpRefs(out string, jira bool) (refs, bad []string) {
	seen := map[string]bool{}
	for _, ln := range strings.Split(out, "\n") {
		m := itemRe.FindStringSubmatch(strings.TrimRight(ln, "\r"))
		if m == nil || m[1] != "" {
			continue
		}
		body := levelTagRe.ReplaceAllString(strings.TrimSpace(m[3]), "")
		k := ""
		if jira {
			if r := leadJiraRe.FindStringSubmatch(body); r != nil {
				k = r[1]
			}
		} else if r := leadRefRe.FindStringSubmatch(body); r != nil {
			k = r[1] + r[2]
		}
		if k == "" {
			bad = append(bad, oneLine(body, 80))
		} else if !seen[k] {
			seen[k] = true
			refs = append(refs, k)
		}
	}
	return refs, bad
}

func quoteAll(xs []string) []string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = strconv.Quote(x)
	}
	return out
}

func IssueRefFormat(trackerName string) string { return tracker.IssueRef(trackerName) }

func (e *Engine) followUps(ctx context.Context, it *state.Item, text string) ([]string, error) {
	_, out := SplitScope(text)
	if out == "" || e.Tracker.Name() == "none" {
		return nil, nil
	}
	refs, bad := followUpRefs(out, tracker.IssueHost(e.Tracker.Name()) == "jira")
	format := IssueRefFormat(e.Tracker.Name())
	if len(bad) > 0 {
		return nil, fmt.Errorf("these Out of scope entries do not start with an issue: %s. File one new issue per out-of-scope finding and list each as `- %s <title>`, then report again",
			strings.Join(quoteAll(bad), "; "), format)
	}
	if len(refs) == 0 {
		return nil, fmt.Errorf("the Out of scope section lists no issue. File one new issue per out-of-scope finding and list each as `- %s <title>`, then report again", format)
	}
	for _, k := range refs {
		if it.Kind == state.KindIssue && k == it.Key {
			return nil, fmt.Errorf("#%s is this item's own issue, not a follow-up. File a new issue for the out-of-scope finding", k)
		}
		is, err := e.Tracker.GetIssue(ctx, k)
		if err != nil {
			return nil, fmt.Errorf("follow-up issue %s not found on %s (%v). File it, or fix the number, then report again", k, e.Tracker.Name(), err)
		}
		if is.State != "open" {
			return nil, fmt.Errorf("follow-up issue %s is %s; out-of-scope findings need an open issue", k, is.State)
		}
	}
	return refs, nil
}

func (e *Engine) noteFollowUps(agent string, it *state.Item, refs []string, text string) {
	_, out := SplitScope(text)
	if out == "" {
		return
	}
	what := strings.TrimSpace(out)
	if len(refs) > 0 {
		what = formatRefs(refs)
	}
	e.msg(state.MsgFYI, agent, it.ID, fmt.Sprintf("Review of PR #%d moved out-of-scope findings to follow-up issue(s): %s. They are dispatched like any new issue.",
		it.PR, oneLine(what, 400)), false)
}

func (e *Engine) fullTestLabel(labels []string) string {
	for _, l := range labels {
		if anyFold([]string{l}, e.Cfg.Policy.FullTestLabels) {
			return l
		}
	}
	return ""
}

func (e *Engine) applyTestScope(ctx context.Context, it *state.Item) {
	why := effectiveTestScope(it)
	it.FullTestsManual = it.TestsManual != ""
	if it.FullTests == why {
		return
	}
	it.FullTests = why
	if !it.Active() {
		return
	}
	text := "[supervisor] Test scope for " + e.itemLabel(it) + " changed: " + testScopeText(it) + " Apply it before your next report."
	for _, n := range []string{it.Worker, it.Reviewer} {
		if a := e.St.Agents[n]; a != nil && a.Ready {
			e.handoff(ctx, a, text)
		}
	}
	e.logf("%s test scope: %s", it.ID, testScopeText(it))
}

func testScopeText(it *state.Item) string {
	if it.FullTests != "" {
		return "run the FULL test suite (unit and e2e) before you report (" + it.FullTests + ")."
	}
	return "incremental: run only the tests your change affects (new and changed tests, the touched packages and their direct dependents, " +
		"the e2e cases of the changed flows). Do not run the full suite unless told to."
}

func (e *Engine) Tests(ctx context.Context, key, scope, why string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	it := e.findItem(key)
	if it == nil {
		return "", fmt.Errorf("no item %q", key)
	}
	migrateTestScope(it)
	switch scope {
	case "full":
		it.TestsManual = "requested: " + cmp.Or(why, "requested")
	case "incremental", "inc":
		it.TestsManual = "incremental"
	case "auto", "label":
		it.TestsManual = ""
	default:
		return "", fmt.Errorf("scope must be full, incremental or auto, not %q", scope)
	}
	e.applyTestScope(ctx, it)
	return it.ID + " test scope: " + testScopeText(it), nil
}

func (e *Engine) inlineMark(ctx context.Context, pr int) int64 {
	rc, ok := e.Tracker.(tracker.ReviewCommenter)
	if !ok || pr <= 0 {
		return -1
	}
	cs, err := rc.ReviewComments(ctx, pr)
	if err != nil {
		if !errors.Is(err, tracker.ErrNoInline) {
			e.logf("PR #%d: listing inline comments: %v", pr, err)
		}
		return -1
	}
	var m int64
	for _, c := range cs {
		m = max(m, c.ID)
	}
	return m
}

func levelMismatch(lvl int, c tracker.ReviewComment, order []tracker.ReviewComment) string {
	if c.Body == "" || lvl < 0 {
		return ""
	}
	var src tracker.ReviewComment
	var m []string
	for _, x := range order {
		if m = commentLevelRe.FindStringSubmatch(x.Body); m != nil {
			src = x
			break
		}
	}
	if m == nil {
		return fmt.Sprintf("inline comment %d does not start with its level ([P0]…[P3]); edit it to start with [P%d], or cite the comment that states the level", c.ID, lvl)
	}
	if got := int(m[1][0] - '0'); got != lvl {
		return fmt.Sprintf("the finding is [P%d], but inline comment %d says [P%d]; the coder sees the comment, so make the two agree (and the tally) and report again. "+
			"To change an unfixed finding's level, start this round's reply in its thread with the new level and cite that reply", lvl, src.ID, got)
	}
	return ""
}

func findingBlocks(in string) []string {
	fs := parseFindings(in)
	out := make([]string, len(fs))
	for i, f := range fs {
		end := len(in)
		if i+1 < len(fs) {
			end = fs[i+1].start
		}
		out[i] = in[f.start:end]
	}
	return out
}

func (e *Engine) inlineCheck(ctx context.Context, it *state.Item, text string) error {
	rc, ok := e.Tracker.(tracker.ReviewCommenter)
	if !ok || it.PR <= 0 {
		return nil
	}
	cs, err := rc.ReviewComments(ctx, it.PR)
	if errors.Is(err, tracker.ErrNoInline) {
		return nil
	}
	if err != nil {
		e.logf("PR #%d: cannot verify inline findings: %v (accepting the report)", it.PR, err)
		return nil
	}
	threadOf := func(c tracker.ReviewComment) string {
		if c.Thread != 0 {
			return "t" + strconv.FormatInt(c.Thread, 10)
		}
		return fmt.Sprintf("a%s:%d:%v", c.Path, c.Line, c.Old)
	}
	isNew := func(c tracker.ReviewComment) bool { return it.ReviewMark < 0 || c.ID > it.ReviewMark }
	byID, thisRound, first := map[int64]tracker.ReviewComment{}, map[string][]int64{}, map[string]tracker.ReviewComment{}
	for _, c := range cs {
		if c.Path == "" {
			continue
		}
		byID[c.ID] = c
		k := threadOf(c)
		if f, ok := first[k]; !ok || c.ID < f.ID {
			first[k] = c
		}
		if isNew(c) {
			thisRound[k] = append(thisRound[k], c.ID)
		}
	}
	in, _ := SplitScope(text)
	levels, blocks := parseFindings(in), findingBlocks(in)
	type backed struct {
		cited, backing tracker.ReviewComment
		why            string
	}
	res, citedBy, linked := make([]backed, len(blocks)), map[int64]int{}, map[string]int{}
	for i, b := range blocks {
		why := "no `comment:<id>` given"
		for _, r := range threadRefRe.FindAllStringSubmatch(b, -1) {
			id, _ := strconv.ParseInt(r[1], 10, 64)
			c, exists := byID[id]
			switch {
			case !exists:
				why = fmt.Sprintf("comment %d is not an inline review comment on PR #%d", id, it.PR)
				continue
			case citedBy[id] != 0:
				why = fmt.Sprintf("comment %d is cited by finding %d already; every finding needs its own inline comment", id, citedBy[id])
				continue
			case c.Thread != 0 && linked[threadOf(c)] != 0:
				why = fmt.Sprintf("comment %d is the thread of finding %d already; every finding needs its own inline thread", id, linked[threadOf(c)])
				continue
			}
			citedBy[id] = i + 1
			if c.Thread != 0 {
				linked[threadOf(c)] = i + 1
			}
			res[i].cited, why = c, ""
			break
		}
		res[i].why = why
	}
	backs, borrowers := map[int64]int{}, map[string]int{}
	for i := range res {
		if c := res[i].cited; res[i].why == "" && isNew(c) {
			res[i].backing, backs[c.ID] = c, i+1
		}
	}
	for i := range res {
		c := res[i].cited
		if res[i].why != "" || isNew(c) {
			continue
		}
		k := threadOf(c)
		var taken []string
		for _, id := range thisRound[k] {
			if f := backs[id]; f != 0 {
				taken = append(taken, strconv.Itoa(f))
				continue
			}
			res[i].backing, backs[id] = byID[id], i+1
			borrowers[k]++
			break
		}
		if res[i].backing.ID == 0 {
			if len(taken) == 0 {
				res[i].why = fmt.Sprintf("thread %d (%s:%d) got nothing new this round", c.ID, c.Path, c.Line)
			} else {
				res[i].why = fmt.Sprintf("the comments posted this round on %s:%d back finding %s already; every finding needs its own inline comment this round", c.Path, c.Line, strings.Join(taken, ", "))
			}
		}
	}
	var bad []string
	cited := map[int]tracker.ReviewComment{}
	for i, b := range blocks {
		r := res[i]
		if r.why == "" {
			k := threadOf(r.cited)
			order := []tracker.ReviewComment{r.cited, first[k]}
			if r.backing.ID != r.cited.ID && borrowers[k] == 1 {
				order = append([]tracker.ReviewComment{r.backing}, order...)
			}
			r.why = levelMismatch(levels[i].level, r.cited, order)
			if r.why != "" && order[0].ID == r.backing.ID && r.backing.ID != r.cited.ID && commentLevelRe.MatchString(r.backing.Body) {
				r.why += fmt.Sprintf(". If comment %d (posted this round on %s:%d) is a finding of its own, list it in the report too, and reply in this finding's thread: "+
					"comment %d then backs that finding, and your reply this one", r.backing.ID, r.backing.Path, r.backing.Line, r.backing.ID)
			}
		}
		if r.why != "" {
			bad = append(bad, fmt.Sprintf("- finding %d (%s): %s", i+1, oneLine(strings.TrimSpace(b), 90), r.why))
		} else {
			cited[i] = r.cited
		}
	}
	if len(bad) == 0 {
		return e.scopeCheck(ctx, it, cs, levels, cited)
	}
	return fmt.Errorf("every finding must be an inline review thread on PR #%d with this round's comment in it:\n%s\n"+
		"Post each new finding inline on the diff (%s). A problem outside the diff goes on the changed line that causes it, naming the real location in the comment. "+
		"For an unfixed finding from an earlier round, reply in its existing thread. Then cite each thread as `comment:<id>` on its finding line and report again. "+
		"If the tracker refuses inline comments, report `failed` with the error instead",
		it.PR, strings.Join(bad, "\n"), tracker.Inline(e.Tracker.Name()).Post)
}

func (e *Engine) scopeCheck(ctx context.Context, it *state.Item, cs []tracker.ReviewComment, fs []finding, cited map[int]tracker.ReviewComment) error {
	if it.ScopeBase == "" || it.ReviewSHA == "" || it.RoundMoved || it.ReviewMark < 0 {
		return nil
	}
	type pathLine struct {
		path string
		line int
	}
	var olderAt map[pathLine]bool
	newThread := func(c tracker.ReviewComment) bool {
		if c.ID <= it.ReviewMark || (c.Thread != 0 && c.Thread != c.ID) {
			return false
		}
		if c.Thread == 0 {
			if olderAt == nil {
				olderAt = make(map[pathLine]bool, len(cs))
				for _, x := range cs {
					if x.ID <= it.ReviewMark {
						olderAt[pathLine{x.Path, x.Line}] = true
					}
				}
			}
			if olderAt[pathLine{c.Path, c.Line}] {
				return false
			}
		}
		return true
	}
	changed, failed := map[string][][2]int{}, map[string]bool{}
	own := ""
	if mb, err := e.WT.MergeBase(ctx, e.baseRefOf(it), it.ReviewSHA); err == nil {
		own = mb
	}
	var bad []string
	for i, f := range fs {
		c, ok := cited[i]
		if !ok || f.level <= 1 || c.Old || c.Line <= 0 || !newThread(c) || failed[c.Path] {
			continue
		}
		rs, ok := changed[c.Path]
		if !ok {
			var err error
			if rs, err = e.WT.ChangedLines(ctx, it.ScopeBase, it.ReviewSHA, c.Path); err != nil {
				e.logf("PR #%d: re-review scope of %s not checked: %v", it.PR, c.Path, err)
				failed[c.Path] = true
				continue
			}
			if own != "" && own != it.ScopeBase {
				if prs, err := e.WT.ChangedLines(ctx, own, it.ReviewSHA, c.Path); err == nil {
					rs = overlap(rs, prs)
				}
			}
			changed[c.Path] = rs
		}
		if !slices.ContainsFunc(rs, func(r [2]int) bool { return c.Line >= r[0] && c.Line <= r[1] }) {
			bad = append(bad, fmt.Sprintf("- finding %d (%s): new thread %d on %s:%d, a line this PR has not changed since %s",
				i+1, oneLine(f.line, 90), c.ID, c.Path, c.Line, short(it.ScopeBase)))
		}
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf("this re-review raises new findings on code an earlier round already reviewed at %s and this PR has not changed since "+
		"(the base branch merged in does not count):\n%s\n"+
		"A re-review covers only the lines changed since %s (`git diff %s %s`) and earlier findings still unfixed. "+
		"For each finding above: if it is an earlier finding that is still unfixed, reply in its original thread instead and cite that thread's id; "+
		"if it is [P0] or [P1], it is fixed in this PR: label it so and report again; "+
		"otherwise file a follow-up issue for it, reply in its thread with the issue number and resolve the thread, "+
		"remove it from the findings, fix the tally, and list the issue under `Out of scope:`. "+
		"If what is left has no in-scope finding, merge and report `merged`; otherwise report `findings` again. "+
		"A problem the new changes cause in unchanged code goes on the changed line that causes it",
		short(it.ScopeBase), strings.Join(bad, "\n"), short(it.ScopeBase), it.ScopeBase, it.ReviewSHA)
}

func overlap(a, b [][2]int) [][2]int {
	var out [][2]int
	for _, x := range a {
		for _, y := range b {
			if lo, hi := max(x[0], y[0]), min(x[1], y[1]); lo <= hi {
				out = append(out, [2]int{lo, hi})
			}
		}
	}
	return out
}
