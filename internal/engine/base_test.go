package engine

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// giteaTracker is the fake tracker under Gitea's name: issues have a branch
// (unless noRef: a CLI too old to say).
type giteaTracker struct {
	*fakeTracker
	noRef bool
}

func (giteaTracker) Name() string      { return "gitea" }
func (g giteaTracker) RefsKnown() bool { return !g.noRef }

func asGitea(x *harness) { x.e.Tracker = giteaTracker{fakeTracker: x.tr} }

func refIssue(x *harness, key, ref string, labels ...string) {
	openIssue(x, key, labels...)
	setRef(x, key, ref)
}

func setRef(x *harness, key, ref string) {
	x.tr.mu.Lock()
	defer x.tr.mu.Unlock()
	x.tr.issues[key].Ref = ref
}

// An issue about dev is worked from dev and merges into dev: the worktree,
// the prompt, the role text (follow-up issues keep the branch), and a PR
// against another branch is refused.
func TestIssueWorkStaysOnItsBranch(t *testing.T) {
	x := newHarness(t, nil)
	asGitea(x)
	refIssue(x, "5", "refs/heads/dev")
	openIssue(x, "6")
	x.reconcile()
	five, six := x.e.St.Items["issue-5"], x.e.St.Items["issue-6"]
	if five.Base != "dev" || six.Base != "" {
		t.Fatalf("bases: #5 %q, #6 %q", five.Base, six.Base)
	}
	w := five.Worker
	if got := x.wt.from[w]; got != "dev" {
		t.Fatalf("#5's worktree made from %q, not dev", got)
	}
	if got := x.wt.from[six.Worker]; got != "" {
		t.Fatalf("#6's worktree made from %q, not the base branch", got)
	}
	mustContain(t, x.h.lastPrompt(w), "(base dev). This work belongs on dev, not main: open the PR against dev.")
	role, err := x.e.Roles["coder"].Render(x.e.vars(w, "coder", five))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"branch your work merges into, `dev`** (`--ref dev`)", "-F <body-file> --ref dev`"} {
		mustContain(t, role, want)
	}
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-5", BaseRef: "main"}
	if _, err := x.e.Report(context.Background(), w, EvPR, 10, "opened"); err == nil || !strings.Contains(err.Error(), "belongs on dev") {
		t.Fatalf("a PR into main accepted for dev work: %v", err)
	}
	x.tr.prs[10].BaseRef = "dev"
	x.report(t, w, EvPR, 10, "opened")
	if five.PR != 10 {
		t.Fatalf("%+v", five)
	}
}

// With several branches declared, an issue must name one of them; a tag,
// or a branch outside them, is asked about too. Naming one dispatches it.
func TestIssueBranchProblemsAreAsked(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Tracker.Bases = []string{"main", "dev"} })
	asGitea(x)
	openIssue(x, "6")
	refIssue(x, "7", "refs/tags/v1")
	refIssue(x, "8", "stage")
	refIssue(x, "9", "main")
	x.reconcile()
	x.c.add(pendingGrace)
	x.reconcile()
	q := msgsWith(x, state.MsgQuestion, "not worked on")
	if len(q) != 1 {
		t.Fatalf("questions: %+v", q)
	}
	for _, want := range []string{
		"#6 \"issue 6\": it names no branch (ref), and this repository works on `main`, `dev`. To go on: give it the branch its work merges into: `gt issue edit 6 --ref <branch>`",
		"#7 \"issue 7\": its ref `refs/tags/v1` is not a branch",
		"#8 \"issue 8\": its branch `stage` is not one of tracker.bases (`main`, `dev`)",
	} {
		mustContain(t, q[0].Text, want)
	}
	for _, k := range []string{"6", "7", "8"} {
		if it := x.e.St.Items["issue-"+k]; it.Worker != "" {
			t.Errorf("#%s dispatched", k)
		}
	}
	if it := x.e.St.Items["issue-9"]; it.Worker == "" || it.Base != "" {
		t.Fatalf("#9 (main) not dispatched on the base branch: %+v", it)
	}
	setRef(x, "6", "dev")
	x.reconcile()
	if it := x.e.St.Items["issue-6"]; it.Worker == "" || it.Base != "dev" {
		t.Fatalf("#6 not dispatched on dev once named: %+v", it)
	}
	role, _ := x.e.Roles["coordinator"].Render(x.e.vars("c", "coordinator", nil))
	mustContain(t, role, "This repository works on several branches\n(`main`, `dev`)")
}

// One branch only (nothing declared): an issue without a ref is the base
// branch's, as before.
func TestNoRefIsTheBaseBranch(t *testing.T) {
	x := newHarness(t, nil)
	asGitea(x)
	openIssue(x, "6")
	x.reconcile()
	if it := x.e.St.Items["issue-6"]; it.Worker == "" || it.Base != "" || it.BaseWhy != "" {
		t.Fatalf("%+v", it)
	}
}

// The branch follows the issue until work on it starts; changed after
// that, the coordinator decides (no new worker meanwhile), and changing it
// back ends that.
func TestBranchChangedAfterWorkStarted(t *testing.T) {
	x := newHarness(t, nil)
	asGitea(x)
	refIssue(x, "5", "dev", "backlog") // parked: no worker yet
	refIssue(x, "6", "dev")
	x.reconcile()
	setRef(x, "5", "main")
	setLabels(x, "5")
	setRef(x, "6", "main")
	x.reconcile()
	five, six := x.e.St.Items["issue-5"], x.e.St.Items["issue-6"]
	if five.Base != "" || five.BaseWhy != "" {
		t.Fatalf("#5 did not follow its branch before work started: %+v", five)
	}
	if six.Base != "dev" || !strings.Contains(six.BaseWhy, "its branch changed to `main` after work on it started from `dev`") {
		t.Fatalf("#6: %+v", six)
	}
	if o := unworked(x, "6"); o.Class != openPending {
		t.Fatalf("sup status: %+v", o)
	}
	delete(x.h.agents, six.Worker) // it exited: no replacement until the branch is settled
	x.poll()
	x.reconcile()
	if six.Worker != "" {
		t.Fatalf("replaced while its branch is unsettled: %+v", six)
	}
	setRef(x, "6", "dev")
	x.reconcile()
	if six.BaseWhy != "" || six.Worker == "" {
		t.Fatalf("not settled by setting the branch back: %+v", six)
	}
}

// A PR's review compares it with the branch it merges into: the reviewer's
// diff and the scope of its findings.
func TestReviewComparesWithThePRBase(t *testing.T) {
	x := newHarness(t, nil)
	asGitea(x)
	x.tr.prs[7] = &tracker.PR{Number: 7, State: "open", HeadRef: "feature", HeadSHA: "abc", BaseRef: "dev"}
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "reviewer", PR: 7}); err != nil {
		t.Fatal(err)
	}
	it := x.e.St.Items["pr-7"]
	if it == nil || it.Base != "dev" {
		t.Fatalf("%+v", it)
	}
	role, _ := x.e.Roles["reviewer"].Render(x.e.vars("r", "reviewer", it))
	mustContain(t, role, "git diff origin/dev...HEAD")
	if r := x.e.baseRefOf(it); r != "origin/dev" {
		t.Fatalf("review scope compared with %s", r)
	}
	x.e.mu.Lock()
	x.e.lastBaseSync = x.c.now() // the periodic fetch is not due: the spawn's own one counts
	x.e.mu.Unlock()
	x.reconcile()
	if it.Reviewer == "" || !slices.Contains(x.wt.fetched, "dev") {
		t.Fatalf("reviewer %q started without origin/dev fetched (%v)", it.Reviewer, x.wt.fetched)
	}
}

// Acceptance checks the base branch: a milestone with work merged into
// another branch is left to the coordinator.
func TestMilestoneOnAnotherBranchIsNotAccepted(t *testing.T) {
	x := newHarness(t, nil)
	asGitea(x)
	x.tr.issues["2"] = &tracker.Issue{Key: "2", Title: "issue 2", State: "open", Milestone: "v1", Ref: "dev"}
	x.reconcile()
	two := x.e.St.Items["issue-2"]
	if two.Worker == "" {
		t.Fatalf("not dispatched: %+v", two)
	}
	w := two.Worker
	closeAll(x, "2")
	x.reconcile()
	x.report(t, w, EvCleaned, 0, "nothing left")
	reconcileN(x, 3)
	if got := qaItems(x.e, "milestone:v1"); len(got) != 0 {
		t.Fatalf("acceptance of a dev milestone started on main: %+v", got[0])
	}
	if !hasMsg(x, state.MsgFYI, "some of its issues target dev, and acceptance checks main only") {
		t.Fatal("the coordinator was not told")
	}
	full := qaItems(x.e, qaAll)
	if len(full) != 1 {
		t.Fatalf("full acceptance: %+v", full)
	}
	qp := x.e.qaPrompt(full[0], state.QATrack{}, "/wt")
	mustContain(t, qp, "Issues whose branch (ref) is not main are worked on another branch")
	mustContain(t, qp, "--json number,title,state,milestone,ref") // so it can tell
}

// What counts as the PR's own change is measured against the branch it
// merges into, not the base branch (else everything between them would).
func TestReviewScopeMeasuresAgainstItsBranch(t *testing.T) {
	x, it2, _ := scopeRound2(t)
	for _, it := range x.e.St.Items {
		if it.PR == 10 {
			it.Base = "dev"
		}
	}
	x.wt.mergeBase = "mmmm0000"
	x.wt.changed = map[string][][2]int{"a.go": {{10, 12}}}
	it2.post(9, "a.go", 11)
	if err := findings(x, "P2x1\n1. [P2] a.go:11, x (comment:9)"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(x.wt.mergeBaseWith, " "); !strings.Contains(got, "origin/dev") || strings.Contains(got, "origin/main") {
		t.Fatalf("merge base taken with %s", got)
	}
}

// Where the repository chose no branches, a PR is registered whatever it
// merges into, as before: a base branch nobody set may be a guess.
func TestPRBaseUncheckedWithoutBranches(t *testing.T) {
	x := newHarness(t, nil)
	openIssue(x, "1")
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1", BaseRef: "develop"}
	x.report(t, it.Worker, EvPR, 10, "opened")
	if it.PR != 10 {
		t.Fatalf("%+v", it)
	}
}

// A CLI that cannot say which branch an issue is about holds the issues
// back where the repository works on several, saying why.
func TestOldCLIWithBranches(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Tracker.Bases = []string{"main", "dev"} })
	x.e.Tracker = giteaTracker{fakeTracker: x.tr, noRef: true}
	openIssue(x, "6")
	x.reconcile()
	if it := x.e.St.Items["issue-6"]; it.Worker != "" || !strings.Contains(it.BaseWhy, "does not report an issue's branch (ref): upgrade it") {
		t.Fatalf("%+v", it)
	}
}

// The other branches items work on are fetched with the base sync (also
// with sync_base off), so what reviews compare with stays current.
func TestOtherBranchesAreFetched(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.SyncBase = false })
	asGitea(x)
	refIssue(x, "5", "dev")
	x.reconcile()
	x.reconcile()
	x.e.Wait()
	if !slices.Contains(x.wt.fetched, "dev") {
		t.Fatalf("dev not fetched: %v", x.wt.fetched)
	}
	if x.wt.syncs != 0 {
		t.Fatal("the base branch synced with sync_base off")
	}
}

// Cleanup after the merge is past the branch: a changed ref does not keep
// a worker from finishing it.
func TestCleanupIgnoresBranchChange(t *testing.T) {
	x := newHarness(t, nil)
	asGitea(x)
	refIssue(x, "5", "dev")
	x.reconcile()
	five := x.e.St.Items["issue-5"]
	x.e.mu.Lock()
	five.Phase, five.PR = state.PhaseCleanup, 10
	x.e.mu.Unlock()
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "merged", HeadRef: "sup/issue-5", BaseRef: "dev"}
	setRef(x, "5", "main")
	x.reconcile()
	if five.BaseWhy == "" {
		t.Fatalf("setup: branch change not seen: %+v", five)
	}
	delete(x.h.agents, five.Worker)
	x.poll()
	x.reconcile()
	if five.Worker == "" {
		t.Fatalf("cleanup not taken over: %+v", five)
	}
}
