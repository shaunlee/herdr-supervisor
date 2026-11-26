package gitwt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Round 12 #4: a checkout already at the agent's path is handed out for a
// branch only when it is on that branch.
func TestBranchExistingPathOtherBranch(t *testing.T) {
	m := newRepo(t)
	p, err := m.Branch(ctx, "tm-dev-1", "sup/old", "")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(p, "wip.txt"), []byte("old work\n"), 0o644)
	if got, err := m.Branch(ctx, "tm-dev-1", "sup/new", ""); err == nil {
		cur := run(t, got, "branch", "--show-current")
		t.Fatalf("asked for sup/new, got %s on %s", got, cur)
	}
	if b, _ := os.ReadFile(filepath.Join(p, "wip.txt")); string(b) != "old work\n" {
		t.Fatal("the old checkout was touched")
	}
	if cur := run(t, p, "branch", "--show-current"); cur != "sup/old" {
		t.Fatalf("the old checkout moved to %q", cur)
	}
	// its own branch is still reused, work and all
	if got, err := m.Branch(ctx, "tm-dev-1", "sup/old", ""); err != nil || evalDir(got) != evalDir(p) {
		t.Fatalf("own branch not reused: %s %v", got, err)
	}
	// a plain directory there is not taken for a checkout
	plain := filepath.Join(m.Dir, "tm-dev-2")
	os.MkdirAll(plain, 0o755)
	if _, err := m.Branch(ctx, "tm-dev-2", "sup/x", ""); err == nil {
		t.Fatal("a plain directory handed out as a branch checkout")
	}
}

// Round 12 #9: a reviewer's existing checkout at the PR head is reused only
// when nothing from earlier work is in it.
func TestPRHeadExistingNotFresh(t *testing.T) {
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
	// a fresh one is reused as is
	if p2, err := m.PRHead(ctx, "rev-1", 7, "feat", sha); err != nil || evalDir(p2) != evalDir(p) {
		t.Fatalf("fresh checkout not reused: %s %v", p2, err)
	}
	os.WriteFile(filepath.Join(p, "leftover.txt"), []byte("from earlier work\n"), 0o644)
	p3, err := m.PRHead(ctx, "rev-1", 7, "feat", sha)
	if err == nil {
		if _, serr := os.Stat(filepath.Join(p3, "leftover.txt")); serr == nil {
			t.Fatal("checkout with an earlier untracked file handed to the reviewer")
		}
	} else if _, serr := os.Stat(filepath.Join(p, "leftover.txt")); serr != nil {
		t.Fatalf("refused (%v) but the file was lost", err)
	}
	// a checkout switched to a branch at the head commit is not fresh either
	p4, err := m.PRHead(ctx, "rev-2", 7, "feat", sha)
	if err != nil {
		t.Fatal(err)
	}
	run(t, p4, "switch", "-q", "-c", "mine")
	p5, err := m.PRHead(ctx, "rev-2", 7, "feat", sha)
	if err == nil && strings.TrimSpace(run(t, p5, "branch", "--show-current")) != "" {
		t.Fatal("a branch checkout handed to the reviewer as the PR head")
	}
}
