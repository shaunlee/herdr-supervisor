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
