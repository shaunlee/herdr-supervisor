package tracker

import (
	"context"
	"os"
	"testing"
)

// Read-only checks against a real public GitHub repo:
//
//	SUP_LIVE_GITHUB=cli/cli go test ./internal/tracker -run Live -v
func TestLiveGitHubParse(t *testing.T) {
	repo := os.Getenv("SUP_LIVE_GITHUB")
	if repo == "" {
		t.Skip("set SUP_LIVE_GITHUB=owner/repo")
	}
	g := &GitHub{r: runner{dir: t.TempDir(), bin: "gh"}, repo: repo}
	ctx := context.Background()
	is, err := g.ListOpenIssues(ctx)
	if err != nil {
		t.Fatal(err)
	}
	prs, err := g.ListOpenPRs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d open issues, %d open PRs", len(is), len(prs))
	if len(is) > 0 {
		i := is[0]
		if i.Key == "" || i.Title == "" || i.State != "open" || i.Author == "" {
			t.Fatalf("issue parse: %+v", i)
		}
		got, err := g.GetIssue(ctx, i.Key)
		if err != nil || got.Key != i.Key {
			t.Fatalf("GetIssue: %+v %v", got, err)
		}
		t.Logf("issue #%s %q labels=%v author=%s", i.Key, i.Title, i.Labels, i.Author)
	}
	if len(prs) > 0 {
		p := prs[0]
		if p.Number == 0 || p.HeadRef == "" || p.BaseRef == "" || p.State != "open" {
			t.Fatalf("pr parse: %+v", p)
		}
		got, err := g.GetPR(ctx, p.Number)
		if err != nil || got.HeadRef != p.HeadRef {
			t.Fatalf("GetPR: %+v %v", got, err)
		}
		t.Logf("PR #%d head=%s base=%s", p.Number, p.HeadRef, p.BaseRef)
	}
}
