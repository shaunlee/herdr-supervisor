package tracker

import (
	"context"
	"os"
	"strconv"
	"testing"
)

// Reads a PR on a throwaway Gitea repo:
//
//	SUP_LIVE_GITEA=owner/repo SUP_LIVE_GITEA_PR=N SUP_LIVE_GITEA_SHA=<head commit> go test ./internal/tracker -run LiveGiteaPRHead -v
func TestLiveGiteaPRHead(t *testing.T) {
	repo, n, sha := os.Getenv("SUP_LIVE_GITEA"), os.Getenv("SUP_LIVE_GITEA_PR"), os.Getenv("SUP_LIVE_GITEA_SHA")
	if repo == "" || n == "" {
		t.Skip("set SUP_LIVE_GITEA, SUP_LIVE_GITEA_PR, SUP_LIVE_GITEA_SHA")
	}
	num, _ := strconv.Atoi(n)
	g := &Gitea{r: runner{dir: t.TempDir(), bin: "gt"}, repo: repo}
	p, err := g.GetPR(context.Background(), num)
	if err != nil {
		t.Fatal(err)
	}
	if p.HeadSHA != sha || p.HeadRef == "" {
		t.Fatalf("head: %+v want sha %s", p, sha)
	}
	prs, err := g.ListOpenPRs(context.Background())
	if err != nil || len(prs) == 0 || prs[0].HeadSHA != sha {
		t.Fatalf("list: %+v %v", prs, err)
	}
}

// Reads inline review comments of a PR (read-only):
//
//	SUP_LIVE_GITEA=owner/repo SUP_LIVE_GITEA_REVIEW_PR=N go test ./internal/tracker -run LiveGiteaReviewComments -v
func TestLiveGiteaReviewComments(t *testing.T) {
	repo, n := os.Getenv("SUP_LIVE_GITEA"), os.Getenv("SUP_LIVE_GITEA_REVIEW_PR")
	if repo == "" || n == "" {
		t.Skip("set SUP_LIVE_GITEA and SUP_LIVE_GITEA_REVIEW_PR")
	}
	num, _ := strconv.Atoi(n)
	g := &Gitea{r: runner{dir: t.TempDir(), bin: "gt"}, repo: repo}
	cs, err := g.ReviewComments(context.Background(), num)
	if err != nil || len(cs) == 0 {
		t.Fatalf("%v %v", cs, err)
	}
	for _, c := range cs {
		if c.ID == 0 || c.Path == "" || c.Author == "" {
			t.Fatalf("incomplete comment %+v", c)
		}
	}
	t.Logf("%d inline comments, first %+v", len(cs), cs[0])
}
