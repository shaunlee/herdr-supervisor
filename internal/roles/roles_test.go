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
