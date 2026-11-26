package gitwt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// pushedBranch makes a branch worktree whose commit is on origin (saved), so
// only what a test adds can keep it.
func pushedBranch(t *testing.T, m *Manager, name string) string {
	t.Helper()
	p, err := m.Branch(ctx, name, "sup/issue-1", "")
	if err != nil {
		t.Fatal(err)
	}
	run(t, p, "push", "-q", "origin", "sup/issue-1")
	return p
}

func mustStay(t *testing.T, r Removal, err error, p string) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if r.Left == "" {
		t.Fatalf("removed: %+v", r)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("checkout gone although Left: %v", err)
	}
}

// Round 13 #3: changes inside a submodule whose .gitmodules says
// ignore = all keep the checkout.
func TestRemoveSafelyIgnoredSubmoduleChanges(t *testing.T) {
	m := newRepo(t)
	sub := filepath.Join(t.TempDir(), "sub")
	run(t, filepath.Dir(sub), "init", "-q", "-b", "main", sub)
	os.WriteFile(filepath.Join(sub, "x.txt"), []byte("x\n"), 0o644)
	run(t, sub, "add", ".")
	run(t, sub, "commit", "-qm", "sub")
	p, err := m.Branch(ctx, "tm-dev-1", "sup/issue-1", "")
	if err != nil {
		t.Fatal(err)
	}
	run(t, p, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "sub")
	run(t, p, "config", "-f", ".gitmodules", "submodule.sub.ignore", "all")
	run(t, p, "add", ".")
	run(t, p, "commit", "-qm", "add sub")
	run(t, p, "push", "-q", "origin", "sup/issue-1")
	os.WriteFile(filepath.Join(p, "sub", "x.txt"), []byte("changed in the submodule\n"), 0o644)
	if st := run(t, p, "status", "--porcelain"); st != "" {
		t.Fatalf("setup: status shows %q", st)
	}
	r, err := m.RemoveSafely(ctx, p, "sup/issue-1", false, "")
	mustStay(t, r, err, p)
	if b, _ := os.ReadFile(filepath.Join(p, "sub", "x.txt")); !strings.Contains(string(b), "changed") {
		t.Fatal("the change was lost")
	}
}

// Round 13 #5: when the PR's head cannot be had, an existing reviewer
// checkout is left alone.
func TestPRHeadMissingKeepsExisting(t *testing.T) {
	m := newRepo(t)
	run(t, m.Root, "checkout", "-q", "-b", "feat")
	os.WriteFile(filepath.Join(m.Root, "b.txt"), []byte("b\n"), 0o644)
	run(t, m.Root, "add", ".")
	run(t, m.Root, "commit", "-qm", "feat")
	run(t, m.Root, "push", "-q", "origin", "feat", "feat:refs/pull/7/head")
	run(t, m.Root, "checkout", "-q", "main")
	sha := run(t, m.Root, "rev-parse", "feat")
	p, err := m.PRHead(ctx, "rev-1", 7, "feat", sha)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.PRHead(ctx, "rev-1", 7, "feat", "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"); err == nil {
		t.Fatal("a head that is nowhere was checked out")
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatal("the existing checkout was removed before the head was found")
	}
}
