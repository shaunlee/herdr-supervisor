package roles

import (
	"strings"
	"testing"
)

func TestBuiltinRolesRender(t *testing.T) {
	rs, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"coordinator", "coder", "reviewer", "researcher", "writer", "qa", "designer", "ux-audit"} {
		r := rs[n]
		if r == nil {
			t.Fatalf("missing role %s", n)
		}
		out, err := r.Render(Vars{Team: "tm", Agent: "tm-x-1", Role: n, Repo: "/r", Sup: "/bin/sup", Tracker: "gitea",
			IssueCmd: "gt issue", PRCmd: "gt pr", BaseBranch: "main", MaxRounds: 5})
		if err != nil {
			t.Fatalf("%s: %v", n, err)
		}
		if n != "coordinator" && !strings.Contains(out, "sup report") {
			t.Fatalf("%s: worker protocol missing", n)
		}
		// temp files go to the per-agent scratch dir, which the supervisor removes
		if n != "coordinator" && (!strings.Contains(out, "$SUP_SCRATCH") || !strings.Contains(out, "never in `/tmp`")) {
			t.Fatalf("%s: protocol does not point at $SUP_SCRATCH", n)
		}
		if strings.Contains(out, "{{") {
			t.Fatalf("%s: unrendered template", n)
		}
	}
	if rs["writer"].Worktree != WorktreeBranch || rs["reviewer"].Worktree != WorktreePR ||
		rs["designer"].Worktree != WorktreeBranch || rs["ux-audit"].Worktree != WorktreeBase {
		t.Fatal("worktree modes wrong")
	}
}

// The label rule is in every worker's protocol when labels pick roles, and
// left out (no dangling text) when none do.
func TestProtocolLabelRule(t *testing.T) {
	rs, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	v := Vars{Agent: "tm-dev-1", Role: "coder", RoleLabels: "`docs` → writer; anything else → coder",
		LabelAdd: "`--label <name>`", LabelCreate: "`gt label create <name>`"}
	out, err := rs["coder"].Render(v)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"`docs` → writer", "`--label <name>`", "`gt label create <name>`"} {
		if !strings.Contains(out, want) {
			t.Errorf("protocol lacks %q", want)
		}
	}
	v.RoleLabels = ""
	if out, _ = rs["coder"].Render(v); strings.Contains(out, "The label picks") {
		t.Error("label rule rendered with no role labels")
	}
	v.RoleLabels, v.LabelAdd, v.LabelCreate = "`docs` → writer; anything else → coder", "", "" // no tracker
	if out, _ = rs["coder"].Render(v); strings.Contains(out, "The label picks") || strings.Contains(out, "()") {
		t.Error("label rule rendered without a tracker to label on")
	}
}

// Dependencies are marked where the tracker has them; the coordinator also
// learns the park label.
func TestDependencyRule(t *testing.T) {
	rs, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	v := Vars{Agent: "tm-dev-1", Role: "coder", DepAdd: "`--blocked-by <M>` on `gt issue create`", ParkLabel: "backlog"}
	for _, r := range []string{"coder", "coordinator"} {
		out, err := rs[r].Render(v)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "`--blocked-by <M>` on `gt issue create`") {
			t.Errorf("%s: no dependency rule", r)
		}
		if r == "coordinator" && !strings.Contains(out, "label it `backlog` to\n  leave it for later") {
			t.Errorf("coordinator: no park label:\n%s", out)
		}
		// waiting for another issue found mid-work: release, not hold
		if want := map[string]string{"coder": "then `sup report failed` saying so", "coordinator": "mark the dependency and `sup release` the"}[r]; !strings.Contains(out, want) {
			t.Errorf("%s: no rule for an issue found to wait mid-work", r)
		}
		if r == "coordinator" && !strings.Contains(out, "and still do now what the question says") {
			t.Errorf("coordinator: may answer a question with \"later\":\n%s", out)
		}
	}
	v.DepAdd, v.ParkLabel = "", ""
	for _, r := range []string{"coder", "coordinator"} {
		if out, _ := rs[r].Render(v); strings.Contains(out, "starts it when those are") || strings.Contains(out, "waits until they are closed") ||
			strings.Contains(out, "has to wait for another one") || strings.Contains(out, "has to wait for another issue") ||
			strings.Contains(out, "with the label") || strings.Contains(out, "label it ``") {
			t.Errorf("%s: dependency or park text without a tracker that has them", r)
		}
	}
}

// Agents leave $SUP_SCRATCH to the supervisor: a cleanup step that reads as
// "delete your scratch files" has them run rm -rf $SUP_SCRATCH/*, which stops
// for the human's confirmation every time.
func TestCleanupLeavesScratchToSupervisor(t *testing.T) {
	rs, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	for n, r := range rs {
		if n == "coordinator" {
			continue
		}
		out, err := r.Render(Vars{Agent: "tm-x-1", Role: n})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "leave `$SUP_SCRATCH` to the supervisor") {
			t.Errorf("%s: not told to leave $SUP_SCRATCH alone", n)
		}
		if !strings.Contains(out, "make a new one (`mktemp -d \"$SUP_SCRATCH/run.XXXX\"`)") {
			t.Errorf("%s: not told how to get an empty dir without deleting", n)
		}
		if strings.Contains(out, "scratch files") {
			t.Errorf("%s: told to delete scratch files", n)
		}
		if !strings.Contains(out, "leave nothing behind (`$SUP_SCRATCH` is the supervisor's") {
			t.Errorf("%s: resource rule has no exception for $SUP_SCRATCH", n)
		}
	}
	// the cleanup steps that name temp files outside the worktree say so too
	for _, n := range []string{"coder", "designer"} {
		if !strings.Contains(rs[n].Body, "(except `$SUP_SCRATCH`") {
			t.Errorf("%s: cleanup step deletes temp files without excepting $SUP_SCRATCH", n)
		}
	}
	for _, n := range []string{"writer", "reviewer"} {
		if !strings.Contains(rs[n].Body, "leave `$SUP_SCRATCH` to the supervisor") {
			t.Errorf("%s: cleanup step does not leave $SUP_SCRATCH alone", n)
		}
	}
}

// rm names what it deletes: a path from a variable is deleted only if the
// variable is set (an empty "$DIR" turns rm -rf "$DIR"/* into rm -rf /*), and
// nothing is deleted by a relative path after a cd that may have failed.
func TestRmGuardsVariablePaths(t *testing.T) {
	rs, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	for n, r := range rs {
		if n == "coordinator" {
			continue
		}
		out, err := r.Render(Vars{Agent: "tm-x-1", Role: n})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "`rm -rf \"${DIR:?}\"`") {
			t.Errorf("%s: no rule to guard variable paths in rm", n)
		}
		// a script that clears old files with rm -f "$S"/* is not a cleanup:
		// the rule covers every rm, and a script stopped once is fixed, not rerun
		if !strings.Contains(out, "**Every `rm` names what it deletes**, wherever it runs") {
			t.Errorf("%s: the rm rule does not cover every rm", n)
		}
		if !strings.Contains(out, "`rm -f \"${DIR:?}/draft.png\"`") {
			t.Errorf("%s: no rm -f example of a guarded variable path", n)
		}
		if !strings.Contains(out, "fix the script before you run it") {
			t.Errorf("%s: no rule to fix a script whose rm was stopped", n)
		}
		// a repository's script is not the worker's own to change in place
		if !strings.Contains(out, "in your scope, otherwise file a follow-up issue") {
			t.Errorf("%s: no rule for an rm stopped in the repository's own script", n)
		}
		// the guarded form is still a delete in scratch, which the coordinator turns down
		if !strings.Contains(out, "In `$SUP_SCRATCH`, delete nothing at all,") {
			t.Errorf("%s: the rm rule does not keep deletes out of $SUP_SCRATCH", n)
		}
		// clearing a directory to reuse it is what puts rm into scripts
		if !strings.Contains(out, "To start clean, never empty a directory:") {
			t.Errorf("%s: no rule to make a new directory instead of emptying one", n)
		}
		// a new directory goes in scratch, not /tmp; a tool's fixed output path is deleted by name
		if !strings.Contains(out, "`mktemp -d \"$SUP_SCRATCH/run.XXXX\"`) and leave the old one until you clean") {
			t.Errorf("%s: the new directory to start clean is not made in $SUP_SCRATCH", n)
		}
		if !strings.Contains(out, "where a tool fixes the path (build output, `test-results/`), delete") {
			t.Errorf("%s: no rule for directories at a path a tool fixes", n)
		}
		// cd there && rm -rf ./* deletes the worktree when the cd fails
		if !strings.Contains(out, "delete a relative path (`rm -rf ./*`") {
			t.Errorf("%s: no rule against deleting relative paths after cd", n)
		}
	}
}

// The coordinator, answering a worker's blocked rm, asks for the same form
// the workers are told to use.
func TestCoordinatorAsksForGuardedRm(t *testing.T) {
	rs, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	out, err := rs["coordinator"].Render(Vars{Team: "tm", Agent: "tm-coord", Role: "coordinator", Repo: "/r", Sup: "/bin/sup",
		Tracker: "gitea", IssueCmd: "gt issue", PRCmd: "gt pr", BaseBranch: "main", MaxRounds: 5})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"When you turn down an `rm`", "`\"${DIR:?}\"`", "no `cd` followed by a", "nothing deleted in `$SUP_SCRATCH`",
		"fix that line in the script before", "is its to fix: no issue for it, and nothing to ask the",
		"otherwise it files a follow-up issue", "Turn down an `rm` that empties a", "or deletes screenshots (`.supervisor/run/*-shots/`),",
		"tell the worker to make a new subdirectory instead."} {
		if !strings.Contains(out, want) {
			t.Errorf("coordinator: blocked-dialog rule lacks %q", want)
		}
	}
}

// The designer shows its screenshots as images (the tracker's way), and the
// coordinator passes on a human's pick, never makes one.
func TestDesignDirectionInRoles(t *testing.T) {
	rs, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	v := Vars{Team: "tm", Agent: "tm-des-1", Role: "designer", Repo: "/r", Sup: "/bin/sup", Tracker: "gitea",
		IssueCmd: "gt issue", PRCmd: "gt pr", BaseBranch: "main", MaxRounds: 5, Images: "IMAGES-HOWTO"}
	out, err := rs["designer"].Render(v)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"human can open on any device (IMAGES-HOWTO)", "`sup report options`", "`options` (design"} {
		if !strings.Contains(out, want) {
			t.Errorf("designer lacks %q", want)
		}
	}
	v.Role = "ux-audit"
	if out, err = rs["ux-audit"].Render(v); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "severity 1 or 2, where your fix says exactly what to change") {
		t.Error("ux-audit not told to label small fixes design-fix")
	}
	v.Role = "coordinator"
	if out, err = rs["coordinator"].Render(v); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"`sup pick <item> \"the human's choice\"`", "yourself, not even to keep the team moving"} {
		if !strings.Contains(out, want) {
			t.Errorf("coordinator lacks %q", want)
		}
	}
}

// A screenshot directory is the record and is never cleared for a retake:
// a script that empties it first (rm -f "$S"/*) loses the before shots and
// stops for approval on every run.
func TestScreenshotsAreNeverCleared(t *testing.T) {
	rs, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	wants := map[string][]string{
		"designer": {"one subdirectory per round (`before/`, `options/`, `after/`,", "and look at it. Never delete or empty anything there:", "A new round gets a new"},
		"ux-audit": {"Open each image and look at it. Never delete or empty anything there:", "To capture again, use a new subdirectory."},
	}
	for n, ws := range wants {
		out, err := rs[n].Render(Vars{Team: "tm", Agent: "tm-x-1", Role: n, Repo: "/r", Sup: "/bin/sup", Tracker: "gitea",
			IssueCmd: "gt issue", PRCmd: "gt pr", BaseBranch: "main", MaxRounds: 5})
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range ws {
			if !strings.Contains(out, w) {
				t.Errorf("%s: screenshot rule lacks %q", n, w)
			}
		}
	}
}
