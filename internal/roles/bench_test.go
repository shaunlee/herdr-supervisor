package roles

import "testing"

func BenchmarkRoleRender(b *testing.B) {
	rs, err := Load("")
	if err != nil {
		b.Fatal(err)
	}
	r := rs["coder"]
	v := Vars{
		Team: "demo", Agent: "demo-dev-1", Role: "coder", Repo: "/tmp/repo", Sup: "/usr/local/bin/sup",
		Tracker: "github", IssueCmd: "gh issue", PRCmd: "gh pr", BaseBranch: "main", BaseRef: "origin/main",
		MaxRounds: 5, CoverageTarget: 90,
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := r.Render(v); err != nil {
			b.Fatal(err)
		}
	}
}
