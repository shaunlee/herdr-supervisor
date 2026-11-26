package tracker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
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
