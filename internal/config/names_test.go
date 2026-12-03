package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Two repos of the same directory name get different team names, also when
// they never run at the same time; each keeps its own name.
func TestSameDirectoryNameGetsAnotherTeamName(t *testing.T) {
	t.Setenv("SUP_STATE_DIR", t.TempDir())
	a := filepath.Join(t.TempDir(), "app")
	b := filepath.Join(t.TempDir(), "app")
	os.MkdirAll(a, 0o755)
	os.MkdirAll(b, 0o755)
	na, err := BookTeam(a)
	if err != nil || na != "app" {
		t.Fatalf("first repo: %q %v", na, err)
	}
	// a is down now: its name stays booked
	if got := teamFor(b); got == "app" || !strings.HasPrefix(got, "app-") {
		t.Fatalf("second repo reads %q", got)
	}
	nb, err := BookTeam(b)
	if err != nil || nb == na || nb != teamFor(b) {
		t.Fatalf("second repo: %q %v", nb, err)
	}
	if teamFor(a) != "app" || teamFor(b) != nb {
		t.Fatalf("names moved: %q %q", teamFor(a), teamFor(b))
	}
	// a repo that is gone frees its name
	os.RemoveAll(a)
	c := filepath.Join(t.TempDir(), "app")
	os.MkdirAll(c, 0o755)
	if nc, err := BookTeam(c); err != nil || nc != "app" {
		t.Fatalf("name of a removed repo not freed: %q %v", nc, err)
	}
	if teamFor(b) != nb {
		t.Fatalf("second repo's name moved: %q", teamFor(b))
	}
}

// A long directory name still makes a short, distinct name.
func TestTeamNameWithCodeFitsTheLimit(t *testing.T) {
	for _, dir := range []string{"a-very-long-repository-name", "x", "my-repo-"} {
		n := teamNames("/somewhere/" + dir)
		if len(n[1]) > 14 || n[0] == n[1] || strings.Contains(n[1], "--") {
			t.Errorf("%s: %q", dir, n)
		}
	}
}

// Looking a name up books nothing.
func TestTeamLookupWritesNothing(t *testing.T) {
	st := t.TempDir()
	t.Setenv("SUP_STATE_DIR", st)
	root := filepath.Join(t.TempDir(), "app")
	os.MkdirAll(root, 0o755)
	if teamFor(root) != "app" {
		t.Fatal(teamFor(root))
	}
	if _, err := os.Stat(filepath.Join(st, "names")); !os.IsNotExist(err) {
		t.Fatalf("lookup wrote the name book: %v", err)
	}
}
