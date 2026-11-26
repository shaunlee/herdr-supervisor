package tracker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestGiteaBlockedBy(t *testing.T) {
	// one stub answers both calls: the issue's blocked_by, then the state of
	// the dependency in another repository
	out := `{"number":5,"blocked_by":[{"number":3,"repository":"Own/Repo"},{"number":9,"repository":"other/lib"}],"state":"closed"}`
	bin := stubCLI(t, out)
	g := &Gitea{r: runner{dir: t.TempDir(), bin: bin}, repo: "own/repo"}
	deps, err := g.BlockedBy(context.Background(), "5")
	if err != nil {
		t.Fatal(err)
	}
	want := []Dep{{Ref: "#3", Key: "3"}, {Ref: "other/lib#9", State: "closed"}}
	if !reflect.DeepEqual(deps, want) {
		t.Fatalf("%+v, want %+v", deps, want)
	}
	args, _ := os.ReadFile(filepath.Join(filepath.Dir(bin), "args"))
	if !strings.Contains(string(args), "issue view other/lib#9 --json state") {
		t.Errorf("the other repository's dependency was not looked up: %s", args)
	}
}

func TestGitHubBlockedBy(t *testing.T) {
	out := `{"url":"https://github.com/own/repo/issues/5","blockedBy":{"nodes":[
		{"number":3,"state":"OPEN","repository":{"nameWithOwner":"own/repo"}},
		{"number":9,"state":"CLOSED","repository":{"nameWithOwner":"other/lib"}}],"totalCount":2}}`
	g := &GitHub{r: runner{dir: t.TempDir(), bin: stubCLI(t, out)}, repo: "own/repo"}
	deps, err := g.BlockedBy(context.Background(), "5")
	if err != nil {
		t.Fatal(err)
	}
	want := []Dep{{Ref: "#3", Key: "3", State: "open"}, {Ref: "other/lib#9", State: "closed"}}
	if !reflect.DeepEqual(deps, want) {
		t.Fatalf("%+v, want %+v", deps, want)
	}
}

// An unknown-field error from an old CLI is told apart from other failures.
func TestDepsFieldUnsupported(t *testing.T) {
	old := depsField(errors.New(`gh issue view 5 --json url,blockedBy: exit status 1: Unknown JSON field: "blockedBy"`), "gh", "blockedBy")
	if !errors.Is(old, ErrDepsUnsupported) || !strings.Contains(old.Error(), "upgrade gh") {
		t.Fatalf("old gh: %v", old)
	}
	if errors.Is(depsField(errors.New("Error: unknown JSON field \"bogus\"\navailable fields: assignees, blocked_by, number"), "gt", "blocked_by"), ErrDepsUnsupported) {
		t.Error("another unknown field taken for missing dependencies")
	}
	if errors.Is(depsField(errors.New("connection refused"), "gt", "blocked_by"), ErrDepsUnsupported) {
		t.Error("a network error taken for an old CLI")
	}
}

// The branch an issue is about comes with the open list and a lookup.
func TestGiteaIssueRef(t *testing.T) {
	g := &Gitea{r: runner{dir: t.TempDir(), bin: stubCLI(t, `[{"number":5,"title":"t","state":"open","ref":"refs/heads/dev"}]`)}}
	is, err := g.ListOpenIssues(context.Background())
	if err != nil || len(is) != 1 || is[0].Ref != "refs/heads/dev" {
		t.Fatalf("%+v %v", is, err)
	}
	g = &Gitea{r: runner{dir: t.TempDir(), bin: stubCLI(t, `{"number":5,"title":"t","state":"open","ref":"dev"}`)}}
	if one, err := g.GetIssue(context.Background(), "5"); err != nil || one.Ref != "dev" {
		t.Fatalf("%+v %v", one, err)
	}
}

// A gt that does not know the ref field still lists the issues, without
// their branch, and is not asked for it again.
func TestGiteaWithoutRef(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "cli")
	sh := "#!/bin/sh\necho \"$@\" >> \"" + dir + "/args\"\ncase \"$*\" in *,ref*) echo 'Error: unknown JSON field \"ref\"' >&2; exit 1;; esac\n" +
		"echo '[{\"number\":5,\"title\":\"t\",\"state\":\"open\"}]'\n"
	if err := os.WriteFile(bin, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	g := &Gitea{r: runner{dir: t.TempDir(), bin: bin}}
	for range 2 {
		is, err := g.ListOpenIssues(context.Background())
		if err != nil || len(is) != 1 || is[0].Ref != "" {
			t.Fatalf("%+v %v", is, err)
		}
	}
	if g.RefsKnown() {
		t.Fatal("still taken to know refs")
	}
	// upgraded since: asked again after a while
	os.WriteFile(bin, []byte("#!/bin/sh\necho \"$@\" >> \""+dir+"/args\"\necho '[{\"number\":5,\"title\":\"t\",\"state\":\"open\",\"ref\":\"dev\"}]'\n"), 0o755)
	g.noRef = time.Now().Add(-refRetry)
	if is, err := g.ListOpenIssues(context.Background()); err != nil || is[0].Ref != "dev" || !g.RefsKnown() {
		t.Fatalf("after an upgrade: %+v %v", is, err)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	if n := strings.Count(string(args), ",ref"); n != 2 { // the first list, and the retry
		t.Fatalf("asked for ref %d times:\n%s", n, args)
	}
}

// A lookup asks only for what it uses: an older gt may not know `kind` for
// a single issue.
func TestGiteaIssueViewFields(t *testing.T) {
	bin := stubCLI(t, `{"number":5,"title":"t","state":"open"}`)
	g := &Gitea{r: runner{dir: t.TempDir(), bin: bin}}
	if _, err := g.GetIssue(context.Background(), "5"); err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(filepath.Join(filepath.Dir(bin), "args"))
	if strings.Contains(string(args), "kind") {
		t.Fatalf("view asked for kind: %s", args)
	}
}
