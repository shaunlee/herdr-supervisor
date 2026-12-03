package tracker

import (
	"context"
	"fmt"
	"os"
	"testing"
)

// Writes to a throwaway Gitea repo:
//
//	SUP_LIVE_GITEA=owner/repo SUP_LIVE_GITEA_ISSUE=1 go test ./internal/tracker -run LiveGitea -v
func TestLiveGiteaClaims(t *testing.T) {
	repo, key := os.Getenv("SUP_LIVE_GITEA"), os.Getenv("SUP_LIVE_GITEA_ISSUE")
	if repo == "" || key == "" {
		t.Skip("set SUP_LIVE_GITEA=owner/repo and SUP_LIVE_GITEA_ISSUE=N (throwaway repo)")
	}
	g := &Gitea{r: runner{dir: t.TempDir(), bin: "gt"}, repo: repo}
	ctx := context.Background()
	login, err := g.Whoami(ctx)
	if err != nil || login == "" {
		t.Fatalf("whoami: %q %v", login, err)
	}
	if err := g.Assign(ctx, "issue", key); err != nil {
		t.Fatal(err)
	}
	is, err := g.GetIssue(ctx, key)
	if err != nil || len(is.Assignees) == 0 || is.Assignees[0] != login || is.Updated.IsZero() {
		t.Fatalf("assign/get: %+v %v", is, err)
	}
	c := Claim{Instance: "live-test", Host: "h", Team: "t", Agent: "t-dev-1", Role: "coder", Session: "sess-1", State: "active"}
	if err := g.Comment(ctx, "issue", key, FormatClaim(c)); err != nil {
		t.Fatal(err)
	}
	cs, err := g.Comments(ctx, "issue", key)
	if err != nil {
		t.Fatal(err)
	}
	owner, ok := Owner(ParseClaims(cs), WorkerRole)
	if !ok || owner.Instance != "live-test" || owner.Login != login || owner.At.IsZero() || owner.CommentID == 0 {
		t.Fatalf("owner: %+v ok=%v comments=%+v", owner, ok, cs)
	}
	// heartbeat: edit the claim comment in place
	c.Beat, c.Status = "2030-01-02T03:04:05Z", "held"
	if err := g.EditComment(ctx, "issue", key, owner.CommentID, FormatClaim(c)); err != nil {
		t.Fatal(err)
	}
	cs, _ = g.Comments(ctx, "issue", key)
	hb, _ := Owner(ParseClaims(cs), WorkerRole)
	if hb.Status != "held" || hb.BeatAt.Year() != 2030 || hb.CommentID != owner.CommentID || len(cs) != 1 {
		t.Fatalf("heartbeat edit: %+v (%d comments)", hb, len(cs))
	}
	issues, err := g.ListOpenIssues(ctx)
	if err != nil || len(issues) == 0 || len(issues[0].Assignees) == 0 {
		t.Fatalf("list with assignees: %+v %v", issues, err)
	}
	t.Logf("login=%s owner=%s session=%s at=%s", login, owner.Agent, owner.Session, owner.At)
}

// Milestones on a throwaway Gitea repo with milestone "v1.0" holding open
// issue #1 and closed issue #2, and issue #3 in no milestone:
//
//	SUP_LIVE_GITEA_MS=owner/repo go test ./internal/tracker -run LiveGiteaMilestone -v
func TestLiveGiteaMilestone(t *testing.T) {
	repo := os.Getenv("SUP_LIVE_GITEA_MS")
	if repo == "" {
		t.Skip("set SUP_LIVE_GITEA_MS=owner/repo (throwaway repo, see the comment)")
	}
	g := &Gitea{r: runner{dir: t.TempDir(), bin: "gt"}, repo: repo}
	ctx := context.Background()
	open, err := g.ListOpenIssues(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ms := map[string]string{}
	for _, is := range open {
		ms[is.Key] = is.Milestone
	}
	if ms["1"] != "v1.0" || ms["3"] != "" {
		t.Fatalf("list milestones: %v", ms)
	}
	if is, err := g.GetIssue(ctx, "2"); err != nil || is.Milestone != "v1.0" || is.State != "closed" {
		t.Fatalf("view #2: %+v %v", is, err)
	}
	if n, err := g.OpenInMilestone(ctx, "v1.0"); err != nil || n != 1 {
		t.Fatalf("open in v1.0 with #1 open: %d %v", n, err)
	}
	if n, err := g.OpenInMilestone(ctx, "v9"); err == nil && n != 0 {
		t.Fatalf("open in a milestone with no issue: %d", n)
	}
}

// Attachments reads what `gt <kind> attachment list` returns on a real
// Gitea: names and sizes, for an issue and a PR (SUP_LIVE_GITEA_PR, holding
// the same file as the issue: SUP_LIVE_GITEA_FILE=name:size).
func TestLiveGiteaAttachments(t *testing.T) {
	repo, key, pr, file := os.Getenv("SUP_LIVE_GITEA"), os.Getenv("SUP_LIVE_GITEA_ISSUE"), os.Getenv("SUP_LIVE_GITEA_PR"), os.Getenv("SUP_LIVE_GITEA_FILE")
	if repo == "" || key == "" || pr == "" || file == "" {
		t.Skip("set SUP_LIVE_GITEA=owner/repo, SUP_LIVE_GITEA_ISSUE=N, SUP_LIVE_GITEA_PR=N and SUP_LIVE_GITEA_FILE=name:size (throwaway repo)")
	}
	g := &Gitea{r: runner{dir: t.TempDir(), bin: "gt"}, repo: repo}
	for kind, k := range map[string]string{"issue": key, "pr": pr} {
		as, err := g.Attachments(context.Background(), kind, k)
		if err != nil {
			t.Fatalf("%s %s: %v", kind, k, err)
		}
		found := false
		for _, a := range as {
			found = found || fmt.Sprintf("%s:%d", a.Name, a.Size) == file
		}
		if !found {
			t.Fatalf("%s %s: %s not among %+v", kind, k, file, as)
		}
	}
}
