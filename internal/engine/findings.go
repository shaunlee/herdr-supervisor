package engine

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/shaun/supervisor/internal/state"
	"github.com/shaun/supervisor/internal/tracker"
)

// Review findings carry a severity, P0 (most severe) to P3. The supervisor
// counts them from the reviewer's report and states the round's tally
// ("P1x3 P2x2") everywhere the round is mentioned.

var (
	// "Out of scope:" heading line (markdown decoration allowed)
	scopeRe = regexp.MustCompile(`(?im)^[ \t#*_>-]*out[- ]of[- ]scope\b.*$`)
	// issue references: #12, .../issues/12, .../-/issues/12; Jira keys PROJ-12
	issueRefRe = regexp.MustCompile(`(?:#|/issues/)(\d+)\b`)
	jiraRefRe  = regexp.MustCompile(`\b([A-Z][A-Z0-9]+-\d+)\b`)
	// one finding: optional list marker, then the level: [P1], (P1), P1:, **P1**
	findingRe = regexp.MustCompile(`(?m)^[ \t]*(?:\d+[.)][ \t]+|[-*+][ \t]+)?(?:\*\*)?[\[(]?P([0-3])[\])]?(?:\*\*)?(?:[:：]|[ \t])`)
	tallyRe   = regexp.MustCompile(`(?m)^[ \t]*(P[0-3]x\d+(?:[ \t]+P[0-3]x\d+)*)[ \t]*$`)
	// a list item: indentation, marker (1. 1) - * +), text
	itemRe = regexp.MustCompile(`^([ \t]*)(\d+[.)]|[-*+])[ \t]+(.*)$`)
	// a follow-up list item starts with its issue: optional level tag, then #12,
	// an issue URL, or a Jira key
	levelTagRe = regexp.MustCompile(`^(?:\*\*)?[\[(]?P[0-3][\])]?(?:\*\*)?[:：]?[ \t]*`)
	leadRefRe  = regexp.MustCompile(`^(?:#(\d+)|\S*/issues/(\d+))\b`)
	leadJiraRe = regexp.MustCompile(`^([A-Z][A-Z0-9]+-\d+)\b`)
)

// finding is one in-scope finding of a review report.
type finding struct {
	level int    // 0..3, -1 when the item carries no level
	start int    // byte offset of its first line in the in-scope text
	line  string // its first line
}

// parseFindings splits the in-scope part of a report into findings, item by
// item. A finding is a line with a level ([P1], P1:, **P1** …, list marker
// optional), or a list item of the same kind and indentation as the labeled
// ones. Such an item without a level is a finding whose level is missing
// (level -1), not prose to skip: the tally must count every finding.
func parseFindings(in string) []finding {
	type item struct {
		finding
		indent, kind string
	}
	var items []item
	labeled := map[[2]string]bool{} // (indent, marker kind) of labeled list items
	off := 0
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
			it := item{f, m[1], kind}
			items = append(items, it)
			if f.level >= 0 {
				labeled[[2]string{it.indent, kind}] = true
			}
		} else if f.level >= 0 {
			items = append(items, item{f, "\x00", "plain"}) // labeled line without a list marker
		}
		off += len(ln)
	}
	numbered := false
	for k := range labeled {
		numbered = numbered || k[1] == "number"
	}
	var out []finding
	for _, it := range items {
		switch {
		case it.level >= 0:
			out = append(out, it.finding)
		case labeled[[2]string{it.indent, it.kind}]:
			out = append(out, it.finding) // a sibling of labeled findings: level missing
		case it.kind == "number" && it.indent == "" && (numbered || len(labeled) == 0):
			out = append(out, it.finding) // a top-level numbered item is a finding
		}
	}
	return out
}

// Tally counts the findings in a report by level and formats them
// ("P1x3 P2x2", levels in order, only those present). It errors when no
// finding carries a level, or when a tally line in the report disagrees.
func Tally(text string) (string, error) {
	text, _ = SplitScope(text)
	var n [4]int
	total := 0
	var missing []string
	for _, f := range parseFindings(text) {
		if f.level < 0 {
			missing = append(missing, oneLine(f.line, 80))
			continue
		}
		n[f.level]++
		total++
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

// SplitScope separates a review report into the in-scope part and the
// "Out of scope:" section (follow-up issues), if any.
func SplitScope(text string) (in, out string) {
	loc := scopeRe.FindStringIndex(text)
	if loc == nil {
		return text, ""
	}
	return text[:loc[0]], text[loc[0]:]
}

// IssueRefs returns the distinct issue keys referenced in s, in order. Jira
// keys (PROJ-12) are only recognized for Jira: elsewhere "UTF-8" is not an issue.
func IssueRefs(s string, jira bool) []string {
	re := issueRefRe
	if jira {
		re = jiraRefRe
	}
	var out []string
	seen := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(s, -1) {
		k := m[1]
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

// followUpRefs reads the "Out of scope:" section entry by entry: each list
// item must start with its issue (after an optional level tag). Only that
// leading reference counts, so a title that mentions another issue is not
// misread, and an entry without an issue is reported, not hidden by others.
func followUpRefs(out string, jira bool) (refs, bad []string) {
	seen := map[string]bool{}
	for _, ln := range strings.Split(out, "\n") {
		m := itemRe.FindStringSubmatch(strings.TrimRight(ln, "\r"))
		if m == nil || m[1] != "" { // headings, prose and sub-items are not entries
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
			continue
		}
		if !seen[k] {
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

// IssueRefFormat is how a report names an issue on this tracker.
func IssueRefFormat(trackerName string) string { return tracker.IssueRef(trackerName) }

// followUps checks the "Out of scope:" section of a review report: every
// out-of-scope finding must have become an open follow-up issue (not this
// item's own issue). It returns the issue keys ("" section: none).
func (e *Engine) followUps(ctx context.Context, it *state.Item, text string) ([]string, error) {
	_, out := SplitScope(text)
	if out == "" {
		return nil, nil
	}
	if e.Tracker.Name() == "none" {
		return nil, nil // nothing to verify; the section is passed on as text
	}
	jira := tracker.IssueHost(e.Tracker.Name()) == "jira"
	refs, bad := followUpRefs(out, jira)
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

// noteFollowUps tells the coordinator which follow-up issues a review filed.
func (e *Engine) noteFollowUps(agent string, it *state.Item, refs []string, text string) {
	_, out := SplitScope(text)
	if out == "" {
		return
	}
	what := strings.TrimSpace(out)
	if len(refs) > 0 {
		var named []string
		for _, r := range refs {
			if r[0] >= '0' && r[0] <= '9' {
				r = "#" + r
			}
			named = append(named, r)
		}
		what = strings.Join(named, ", ")
	}
	e.msg(state.MsgFYI, agent, it.ID, fmt.Sprintf("Review of PR #%d moved out-of-scope findings to follow-up issue(s): %s. They are dispatched like any new issue.",
		it.PR, oneLine(what, 400)), false)
}

// fullTestLabel returns the first configured full-test label on an issue.
func (e *Engine) fullTestLabel(labels []string) string {
	for _, l := range labels {
		for _, f := range e.Cfg.Policy.FullTestLabels {
			if strings.EqualFold(l, f) {
				return l
			}
		}
	}
	return ""
}

// applyTestScope recomputes an item's effective test scope from its label
// and manual sources and tells its live workers when it changed (queued if
// a worker cannot take it now). Caller holds e.mu.
func (e *Engine) applyTestScope(ctx context.Context, it *state.Item) {
	why := effectiveTestScope(it)
	it.FullTestsManual = it.TestsManual != "" // what an older sup reads: keep its hands off
	if it.FullTests == why {
		return
	}
	it.FullTests = why
	if !it.Active() {
		return
	}
	text := "[supervisor] Test scope for " + e.itemLabel(it) + " changed: " + testScopeText(it) +
		" Apply it before your next report."
	for _, n := range []string{it.Worker, it.Reviewer} {
		if a := e.St.Agents[n]; a != nil && a.Ready {
			e.handoff(ctx, a, text)
		}
	}
	e.logf("%s test scope: %s", it.ID, testScopeText(it))
}

// testScopeText states what tests an item needs.
func testScopeText(it *state.Item) string {
	if it.FullTests != "" {
		return "run the FULL test suite (unit and e2e) before you report (" + it.FullTests + ")."
	}
	return "incremental: run only the tests your change affects (new and changed tests, the touched packages and their direct dependents, " +
		"the e2e cases of the changed flows). Do not run the full suite unless told to."
}

// Tests sets an item's test scope by hand (`sup tests <item> full|incremental`).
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
		if why == "" {
			why = "requested"
		}
		it.TestsManual = "requested: " + why
	case "incremental", "inc":
		it.TestsManual = "incremental" // also beats a full-test label
	case "auto", "label":
		it.TestsManual = "" // back to what the labels say
	default:
		return "", fmt.Errorf("scope must be full, incremental or auto, not %q", scope)
	}
	e.applyTestScope(ctx, it)
	return it.ID + " test scope: " + testScopeText(it), nil
}

var threadRefRe = regexp.MustCompile(`(?i)\b(?:comment|thread)[ \t]*[:#][ \t]*(\d+)`)

// inlineMark returns the highest inline review comment id on a PR (-1 if the
// tracker cannot list them). Taken when a review round starts.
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
		if c.ID > m {
			m = c.ID
		}
	}
	return m
}

// postTally puts the round's count on the PR, as the supervisor checked it
// (the reviewer's summary carries none: a number written before the check
// could not be taken back, Gitea reviews cannot be edited). A failure is
// logged, not fatal.
func (e *Engine) postTally(ctx context.Context, it *state.Item, tally, text string, cited map[int]tracker.ReviewComment) {
	c, ok := e.Tracker.(interface {
		Comment(ctx context.Context, kind, key, body string) error
	})
	if !ok || it.PR <= 0 {
		return
	}
	in, _ := SplitScope(text)
	var lines []string
	for i, f := range parseFindings(in) {
		where := "not checked against inline comments"
		if cm, ok := cited[i]; ok {
			where = fmt.Sprintf("%s:%d, comment %d", cm.Path, cm.Line, cm.ID)
		}
		lines = append(lines, fmt.Sprintf("%d. [P%d] %s", i+1, f.level, where))
	}
	body := fmt.Sprintf("Review round %d: %s\n\nCounted by the supervisor from the findings of this round, each checked against its inline comment:\n%s",
		it.Rounds, tally, strings.Join(lines, "\n"))
	if err := c.Comment(ctx, "pr", strconv.Itoa(it.PR), body); err != nil {
		e.logf("PR #%d: posting the review count: %v", it.PR, err)
	}
}

// commentLevelRe: the level an inline comment starts with ([P1], **P1**, P1: …).
var commentLevelRe = regexp.MustCompile(`^[ \t]*(?:\*\*)?[\[(]?P([0-3])[\])]?(?:\*\*)?(?:[:：\s]|$)`)

// levelMismatch says why finding level lvl disagrees with its inline
// comments ("" when it agrees): the level is the first one stated in order.
// c is the comment the finding cites; a body the tracker did not give is
// not checked.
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

// findingBlocks splits the in-scope part of a report into one text per finding.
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

// inlineCheck verifies that every in-scope finding is an inline review thread
// on the PR with something posted this round: a new inline comment, or a new
// reply in an existing thread (an unfixed finding from an earlier round). The
// report cites each thread as comment:<id>. Trackers that cannot list inline
// comments are not checked. It returns the comment each finding cites, by
// finding index (none when not checked).
func (e *Engine) inlineCheck(ctx context.Context, it *state.Item, text string) (map[int]tracker.ReviewComment, error) {
	rc, ok := e.Tracker.(tracker.ReviewCommenter)
	if !ok || it.PR <= 0 {
		return nil, nil
	}
	cs, err := rc.ReviewComments(ctx, it.PR)
	if errors.Is(err, tracker.ErrNoInline) {
		return nil, nil
	}
	if err != nil {
		e.logf("PR #%d: cannot verify inline findings: %v (accepting the report)", it.PR, err)
		return nil, nil
	}
	byID := map[int64]tracker.ReviewComment{}
	for _, c := range cs {
		if c.Path != "" {
			byID[c.ID] = c
		}
	}
	// a thread: GitHub links replies to it; Gitea does not, and shows the
	// comments on one line as one conversation
	threadOf := func(c tracker.ReviewComment) string {
		if c.Thread != 0 {
			return "t" + strconv.FormatInt(c.Thread, 10)
		}
		return fmt.Sprintf("a%s:%d:%v", c.Path, c.Line, c.Old)
	}
	thisRound := map[string][]int64{} // thread -> its comments posted this round
	first := map[string]tracker.ReviewComment{}
	for _, c := range cs {
		if c.Path == "" {
			continue
		}
		k := threadOf(c)
		if f, ok := first[k]; !ok || c.ID < f.ID {
			first[k] = c
		}
		if it.ReviewMark < 0 || c.ID > it.ReviewMark {
			thisRound[k] = append(thisRound[k], c.ID)
		}
	}
	isNew := func(c tracker.ReviewComment) bool { return it.ReviewMark < 0 || c.ID > it.ReviewMark }
	in, _ := SplitScope(text)
	levels := parseFindings(in)
	blocks := findingBlocks(in)
	type backed struct {
		cited, backing tracker.ReviewComment
		why            string
	}
	res := make([]backed, len(blocks))
	// what each finding cites: one comment per finding, and with reply links
	// one thread per finding
	citedBy := map[int64]int{}
	linked := map[string]int{}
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
	// what backs each finding, a comment posted this round: first the ones
	// it cites directly, then, for one citing an earlier thread, a comment
	// of that thread posted this round that no finding cites (the order the
	// comments were posted in does not matter)
	backs := map[int64]int{}
	for i := range res {
		if c := res[i].cited; res[i].why == "" && isNew(c) {
			res[i].backing, backs[c.ID] = c, i+1
		}
	}
	borrowers := map[string]int{}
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
		switch {
		case res[i].backing.ID != 0:
		case len(taken) == 0:
			res[i].why = fmt.Sprintf("thread %d (%s:%d) got nothing new this round", c.ID, c.Path, c.Line)
		default:
			res[i].why = fmt.Sprintf("the comments posted this round on %s:%d back finding %s already; every finding needs its own inline comment this round", c.Path, c.Line, strings.Join(taken, ", "))
		}
	}
	var bad []string
	cited := map[int]tracker.ReviewComment{} // finding index -> the comment it cites
	for i, b := range blocks {
		r := res[i]
		if r.why == "" {
			k := threadOf(r.cited)
			// the level a borrowed reply states is this finding's only
			// when no other finding borrows from that thread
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
			continue
		}
		cited[i] = r.cited
	}
	if len(bad) == 0 {
		return cited, e.scopeCheck(ctx, it, cs, levels, cited)
	}
	return nil, fmt.Errorf("every finding must be an inline review thread on PR #%d with this round's comment in it:\n%s\n"+
		"Post each new finding inline on the diff (%s). A problem outside the diff goes on the changed line that causes it, naming the real location in the comment. "+
		"For an unfixed finding from an earlier round, reply in its existing thread. Then cite each thread as `comment:<id>` on its finding line and report again. "+
		"If the tracker refuses inline comments, report `failed` with the error instead",
		it.PR, strings.Join(bad, "\n"), tracker.Inline(e.Tracker.Name()).Post)
}

// scopeCheck holds a re-review to what changed since the round before it
// (ScopeBase, which the reviewer's prompt named): a new [P2]/[P3] thread must
// sit on a line changed since then. Replies in earlier threads (unfixed
// findings) are free. Whatever cannot be told is let through: no base, the
// head moved during the round, an unknown mark, a comment on a removed line,
// or a diff git cannot make.
func (e *Engine) scopeCheck(ctx context.Context, it *state.Item, cs []tracker.ReviewComment, fs []finding, cited map[int]tracker.ReviewComment) error {
	if it.ScopeBase == "" || it.ReviewSHA == "" || it.RoundMoved || it.ReviewMark < 0 {
		return nil
	}
	newThread := func(c tracker.ReviewComment) bool {
		if c.ID <= it.ReviewMark || (c.Thread != 0 && c.Thread != c.ID) {
			return false
		}
		if c.Thread == 0 { // no reply links: an older comment on that line is the thread
			for _, x := range cs {
				if x.ID <= it.ReviewMark && x.Path == c.Path && x.Line == c.Line {
					return false
				}
			}
		}
		return true
	}
	changed := map[string][][2]int{}
	failed := map[string]bool{}
	// a base merged in since ScopeBase shows up in its diff: what is in
	// scope also has to be the PR's own change against the base
	own := ""
	if mb, err := e.WT.MergeBase(ctx, e.WT.BaseRef(), it.ReviewSHA); err == nil {
		own = mb
	}
	var bad []string
	for i, f := range fs {
		c, ok := cited[i]
		if !ok || f.level == 0 || f.level == 1 || c.Old || c.Line <= 0 || !newThread(c) || failed[c.Path] {
			continue
		}
		rs, ok := changed[c.Path]
		if !ok {
			var err error
			rs, err = e.WT.ChangedLines(ctx, it.ScopeBase, it.ReviewSHA, c.Path)
			if err != nil {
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
		in := false
		for _, r := range rs {
			in = in || (c.Line >= r[0] && c.Line <= r[1])
		}
		if !in {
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

// overlap: the parts of the line ranges a that are also in b.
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
