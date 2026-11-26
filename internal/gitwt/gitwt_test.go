package gitwt

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var ctx = context.Background()

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newRepo makes a "remote" bare repo and a clone with one commit on main.
func newRepo(t *testing.T) *Manager {
	t.Helper()
	base := t.TempDir()
	remote := filepath.Join(base, "remote.git")
	run(t, base, "init", "-q", "--bare", "-b", "main", remote)
	root := filepath.Join(base, "repo")
	run(t, base, "clone", "-q", remote, root)
	os.WriteFile(filepath.Join(root, "a.txt"), []byte("a\n"), 0o644)
	run(t, root, "add", ".")
	run(t, root, "commit", "-qm", "init")
	run(t, root, "push", "-q", "origin", "HEAD:main")
	run(t, root, "remote", "set-head", "origin", "main")
	return &Manager{Root: root, Dir: filepath.Join(root, ".supervisor", "worktrees")}
}

func TestReplacementReusesCheckedOutBranch(t *testing.T) {
	m := newRepo(t)
	if b := m.BaseBranch(); b != "main" {
		t.Fatalf("base %q", b)
	}
	p1, err := m.Branch(ctx, "tm-dev-1", "sup/issue-1", "")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(p1, "wip.txt"), []byte("work in progress\n"), 0o644)
	// tm-dev-1 died; its replacement asks for the same branch under a new name
	p2, err := m.Branch(ctx, "tm-dev-2", "sup/issue-1", "")
	if err != nil {
		t.Fatalf("replacement could not get the branch: %v", err)
	}
	if evalDir(p2) != evalDir(p1) {
		t.Fatalf("expected reuse of %s, got %s", p1, p2)
	}
	if _, err := os.Stat(filepath.Join(p2, "wip.txt")); err != nil {
		t.Fatal("work in progress lost")
	}
	// removing without deleteBranch keeps the branch for a later worker
	if err := m.Remove(ctx, p2, "sup/issue-1", false); err != nil {
		t.Fatal(err)
	}
	if !m.refExists(ctx, "refs/heads/sup/issue-1") {
		t.Fatal("branch deleted")
	}
	p3, err := m.Branch(ctx, "tm-dev-3", "sup/issue-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Remove(ctx, p3, "sup/issue-1", true); err != nil {
		t.Fatal(err)
	}
	if m.refExists(ctx, "refs/heads/sup/issue-1") {
		t.Fatal("branch not deleted")
	}
}

func TestDetachedBaseAndPRHead(t *testing.T) {
	m := newRepo(t)
	// a PR branch on the remote
	run(t, m.Root, "checkout", "-qb", "feature/x")
	os.WriteFile(filepath.Join(m.Root, "x.txt"), []byte("x\n"), 0o644)
	run(t, m.Root, "add", ".")
	run(t, m.Root, "commit", "-qm", "x")
	run(t, m.Root, "push", "-q", "origin", "feature/x")
	run(t, m.Root, "checkout", "-q", "main")

	pr, err := m.Detached(ctx, "tm-rev-1", "feature/x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(pr, "x.txt")); err != nil {
		t.Fatal("reviewer worktree not at PR head")
	}
	base, err := m.Detached(ctx, "tm-res-1", m.BaseBranch())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(base, "x.txt")); err == nil {
		t.Fatal("base worktree should not contain the PR change")
	}
	for _, p := range []string{pr, base} {
		if err := m.Remove(ctx, p, "", false); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("%s not removed", p)
		}
	}
	// never touches paths outside its dir
	if err := m.Remove(ctx, m.Root, "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(m.Root, "a.txt")); err != nil {
		t.Fatal("main checkout touched")
	}
}

// #2: the reviewer checkout is the PR head or nothing; never the base branch.
func TestPRHeadVerifiedNoBaseFallback(t *testing.T) {
	m := newRepo(t)
	remote := run(t, m.Root, "remote", "get-url", "origin")
	base := run(t, m.Root, "rev-parse", "HEAD")

	// same-repo PR branch
	run(t, m.Root, "checkout", "-qb", "feat")
	os.WriteFile(filepath.Join(m.Root, "f.txt"), []byte("f\n"), 0o644)
	run(t, m.Root, "add", ".")
	run(t, m.Root, "commit", "-qm", "feat")
	feat := run(t, m.Root, "rev-parse", "HEAD")
	run(t, m.Root, "push", "-q", "origin", "feat")
	p, err := m.PRHead(ctx, "tm-rev-1", 1, "feat", feat)
	if err != nil {
		t.Fatal(err)
	}
	if got := run(t, p, "rev-parse", "HEAD"); got != feat {
		t.Fatalf("checked out %s, want %s", got, feat)
	}

	// fork PR: the branch is not on origin, only refs/pull/2/head is
	run(t, m.Root, "checkout", "-qb", "forkwork", base)
	os.WriteFile(filepath.Join(m.Root, "k.txt"), []byte("k\n"), 0o644)
	run(t, m.Root, "add", ".")
	run(t, m.Root, "commit", "-qm", "fork")
	fork := run(t, m.Root, "rev-parse", "HEAD")
	run(t, m.Root, "push", "-q", remote, "HEAD:refs/pull/2/head")
	run(t, m.Root, "checkout", "-q", "main")
	run(t, m.Root, "branch", "-qD", "forkwork")
	p, err = m.PRHead(ctx, "tm-rev-2", 2, "someone:forkwork", fork)
	if err != nil {
		t.Fatalf("fork PR: %v", err)
	}
	if got := run(t, p, "rev-parse", "HEAD"); got != fork {
		t.Fatalf("fork PR checked out %s, want %s", got, fork)
	}

	// unavailable head: error, and no worktree on the base branch
	if p, err := m.PRHead(ctx, "tm-rev-3", 3, "gone", "0123456789abcdef0123456789abcdef01234567"); err == nil {
		t.Fatalf("missing PR head produced a worktree %s", p)
	}
	if _, err := os.Stat(filepath.Join(m.Dir, "tm-rev-3")); err == nil {
		t.Fatal("worktree created for a missing head")
	}
	// stale branch (tracker head moved on, not fetched): refuse
	if _, err := m.PRHead(ctx, "tm-rev-4", 1, "feat", "fedcba9876543210fedcba9876543210fedcba98"); err == nil {
		t.Fatal("head mismatch accepted")
	}
	// Detached never substitutes the base for a missing ref
	if _, err := m.Detached(ctx, "tm-x", "no-such-branch"); err == nil {
		t.Fatal("Detached fell back to another ref")
	}
	if p, err := m.Detached(ctx, "tm-base", m.BaseBranch()); err != nil || run(t, p, "rev-parse", "HEAD") != base {
		t.Fatalf("base checkout: %v", err)
	}
}

// F06: only direct children of the worktree directory are ours; a sibling
// whose path merely starts with it is never force-removed.
func TestF06RemoveOnlyOwnWorktrees(t *testing.T) {
	m := newRepo(t)
	sib := m.Dir + "-old"
	os.MkdirAll(sib, 0o755)
	other := filepath.Join(sib, "x")
	run(t, m.Root, "worktree", "add", "-q", "--detach", other, "HEAD")
	os.WriteFile(filepath.Join(other, "work.txt"), []byte("uncommitted\n"), 0o644)
	for _, p := range []string{other, filepath.Join(m.Dir, "..", "worktrees-old", "x"), m.Dir, filepath.Join(m.Dir, "..")} {
		if err := m.Remove(ctx, p, "", false); err != nil {
			t.Fatalf("Remove(%s): %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(other, "work.txt")); err != nil {
		t.Fatalf("a checkout outside the worktree dir was removed: %v", err)
	}
	// a direct child that is not a registered worktree is refused, not force-removed
	stray := filepath.Join(m.Dir, "stray")
	os.MkdirAll(stray, 0o755)
	if err := m.Remove(ctx, stray, "", false); err == nil {
		t.Fatal("non-worktree directory accepted for removal")
	}
	// our own worktree is removed
	p, err := m.Detached(ctx, "rev-1", "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Remove(ctx, p, "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("own worktree not removed")
	}
}

// F18: without the tracker's head commit only the PR's own ref is trusted,
// not a same-named origin branch or an existing checkout.
func TestF18NoSHANoBranchFallback(t *testing.T) {
	m := newRepo(t)
	run(t, m.Root, "checkout", "-q", "-b", "feat")
	os.WriteFile(filepath.Join(m.Root, "b.txt"), []byte("b\n"), 0o644)
	run(t, m.Root, "add", ".")
	run(t, m.Root, "commit", "-qm", "feat")
	run(t, m.Root, "push", "-q", "origin", "feat")
	run(t, m.Root, "checkout", "-q", "main")
	if p, err := m.PRHead(ctx, "rev-1", 7, "feat", ""); err == nil {
		t.Fatalf("unverified origin/feat accepted as PR #7's head: %s", p)
	}
	// with the PR's own ref on origin it works
	sha := run(t, m.Root, "rev-parse", "feat")
	run(t, m.Root, "push", "-q", "origin", "feat:refs/pull/7/head")
	p, err := m.PRHead(ctx, "rev-2", 7, "feat", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := run(t, p, "rev-parse", "HEAD"); got != sha {
		t.Fatalf("checked out %s, want %s", got, sha)
	}
	// without the sha an existing checkout is judged against the PR's own
	// ref: reused while it is a fresh checkout of that commit...
	if p2, err := m.PRHead(ctx, "rev-2", 7, "feat", ""); err != nil || evalDir(p2) != evalDir(p) {
		t.Fatalf("verified fresh checkout not reused: %s %v", p2, err)
	}
	// ...and made again once the PR moved on
	run(t, m.Root, "checkout", "-q", "feat")
	os.WriteFile(filepath.Join(m.Root, "c.txt"), []byte("c\n"), 0o644)
	run(t, m.Root, "add", ".")
	run(t, m.Root, "commit", "-qm", "more")
	run(t, m.Root, "push", "-q", "origin", "feat:refs/pull/7/head")
	run(t, m.Root, "checkout", "-q", "main")
	sha2 := run(t, m.Root, "rev-parse", "feat")
	p3, err := m.PRHead(ctx, "rev-2", 7, "feat", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := run(t, p3, "rev-parse", "HEAD"); got != sha2 {
		t.Fatalf("existing worktree reused without verification: at %s, want %s", got, sha2)
	}
}

// F30: a hung git is bounded by the caller's context.
func TestF30HungGitBounded(t *testing.T) {
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nsleep 60\n"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	m := &Manager{Root: t.TempDir(), Dir: filepath.Join(t.TempDir(), "wt")}
	c, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	if _, err := m.Branch(c, "dev-1", "sup/x", ""); err == nil {
		t.Fatal("hung git reported success")
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("Branch blocked %s on a hung git", d)
	}
}

// syncRepo is newRepo with the main checkout on a local main that tracks
// origin/main, plus a second clone that pushes other people's merges.
func syncRepo(t *testing.T) (*Manager, func(file string)) {
	t.Helper()
	m := newRepo(t)
	run(t, m.Root, "checkout", "-q", "-B", "main", "origin/main")
	remote := run(t, m.Root, "remote", "get-url", "origin")
	other := filepath.Join(t.TempDir(), "other")
	run(t, filepath.Dir(other), "clone", "-q", "-b", "main", remote, other)
	push := func(file string) {
		os.WriteFile(filepath.Join(other, file), []byte(file+"\n"), 0o644)
		run(t, other, "add", ".")
		run(t, other, "commit", "-qm", "merge "+file)
		run(t, other, "push", "-q", "origin", "HEAD:main")
	}
	return m, push
}

func skipOf(t *testing.T, err error) *SyncSkip {
	t.Helper()
	s, ok := err.(*SyncSkip)
	if !ok {
		t.Fatalf("want a SyncSkip, got %v", err)
	}
	return s
}

// The main checkout on a clean main is fast-forwarded, files included.
func TestSyncBaseFastForwardsCleanCheckout(t *testing.T) {
	m, push := syncRepo(t)
	push("b.txt")
	push("c.txt")
	done, err := m.SyncBase(ctx)
	if err != nil || !strings.Contains(done, "by 2 commit(s)") {
		t.Fatalf("done %q err %v", done, err)
	}
	if run(t, m.Root, "rev-parse", "main") != run(t, m.Root, "rev-parse", "origin/main") {
		t.Fatal("main not at origin/main")
	}
	if _, err := os.Stat(filepath.Join(m.Root, "c.txt")); err != nil {
		t.Fatal("working tree not updated")
	}
	if done, err := m.SyncBase(ctx); done != "" || err != nil {
		t.Fatalf("second sync: %q %v", done, err)
	}
}

// Local changes in the main checkout (staged or not) are never touched.
func TestSyncBaseLeavesDirtyCheckout(t *testing.T) {
	m, push := syncRepo(t)
	push("b.txt")
	before := run(t, m.Root, "rev-parse", "main")
	os.WriteFile(filepath.Join(m.Root, "a.txt"), []byte("my edit\n"), 0o644)
	_, err := m.SyncBase(ctx)
	if s := skipOf(t, err); s.NeedsHuman || !strings.Contains(s.Reason, "local changes") {
		t.Fatalf("skip %+v", s)
	}
	if run(t, m.Root, "rev-parse", "main") != before {
		t.Fatal("dirty checkout moved")
	}
	if b, _ := os.ReadFile(filepath.Join(m.Root, "a.txt")); string(b) != "my edit\n" {
		t.Fatalf("local edit lost: %q", b)
	}
}

// An untracked file the update would overwrite stops the fast-forward.
func TestSyncBaseKeepsUntrackedFile(t *testing.T) {
	m, push := syncRepo(t)
	push("b.txt")
	os.WriteFile(filepath.Join(m.Root, "b.txt"), []byte("mine\n"), 0o644)
	_, err := m.SyncBase(ctx)
	skipOf(t, err)
	if b, _ := os.ReadFile(filepath.Join(m.Root, "b.txt")); string(b) != "mine\n" {
		t.Fatalf("untracked file overwritten: %q", b)
	}
}

// With the main checkout on another branch, only the main ref moves.
func TestSyncBaseMovesRefWhenNotCheckedOut(t *testing.T) {
	m, push := syncRepo(t)
	run(t, m.Root, "checkout", "-q", "-b", "feature")
	os.WriteFile(filepath.Join(m.Root, "a.txt"), []byte("feature wip\n"), 0o644)
	push("b.txt")
	if _, err := m.SyncBase(ctx); err != nil {
		t.Fatal(err)
	}
	if run(t, m.Root, "rev-parse", "main") != run(t, m.Root, "rev-parse", "origin/main") {
		t.Fatal("main ref not moved")
	}
	if run(t, m.Root, "rev-parse", "--abbrev-ref", "HEAD") != "feature" {
		t.Fatal("checkout switched")
	}
	if b, _ := os.ReadFile(filepath.Join(m.Root, "a.txt")); string(b) != "feature wip\n" {
		t.Fatalf("work on the other branch touched: %q", b)
	}
}

// Diverged needs a human; local commits ahead of origin are left alone.
func TestSyncBaseNeverRewrites(t *testing.T) {
	m, push := syncRepo(t)
	os.WriteFile(filepath.Join(m.Root, "mine.txt"), []byte("x\n"), 0o644)
	run(t, m.Root, "add", ".")
	run(t, m.Root, "commit", "-qm", "local only")
	mine := run(t, m.Root, "rev-parse", "main")
	_, err := m.SyncBase(ctx)
	if s := skipOf(t, err); s.NeedsHuman || !strings.Contains(s.Reason, "ahead") {
		t.Fatalf("ahead: %+v", s)
	}
	push("b.txt")
	_, err = m.SyncBase(ctx)
	if s := skipOf(t, err); !s.NeedsHuman || !strings.Contains(s.Reason, "diverged") {
		t.Fatalf("diverged: %+v", s)
	}
	if run(t, m.Root, "rev-parse", "main") != mine {
		t.Fatal("local commit rewritten")
	}
}

// G01: an ignored local file that origin now tracks would be replaced by the
// fast-forward (git treats ignored files as expendable): leave main alone.
func TestG01SyncBaseKeepsIgnoredFile(t *testing.T) {
	m, push := syncRepo(t)
	os.WriteFile(filepath.Join(m.Root, ".git", "info", "exclude"), []byte("local.cfg\n"), 0o644)
	os.WriteFile(filepath.Join(m.Root, "local.cfg"), []byte("my secrets\n"), 0o644)
	before := run(t, m.Root, "rev-parse", "main")
	push("local.cfg")
	_, err := m.SyncBase(ctx)
	if s, ok := err.(*SyncSkip); !ok || !strings.Contains(s.Reason, "local.cfg") {
		t.Fatalf("want a skip naming local.cfg, got %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(m.Root, "local.cfg")); string(b) != "my secrets\n" {
		t.Fatalf("ignored file replaced: %q", b)
	}
	if run(t, m.Root, "rev-parse", "main") != before {
		t.Fatal("main moved")
	}
}

// G07: without a configured base and without origin/HEAD the base is unknown:
// the checked-out topic branch is never fast-forwarded as if it were the base.
func TestG07SyncBaseNeedsKnownBase(t *testing.T) {
	m, _ := syncRepo(t)
	run(t, m.Root, "remote", "set-head", "origin", "-d")
	run(t, m.Root, "checkout", "-q", "-b", "topic")
	run(t, m.Root, "push", "-q", "-u", "origin", "topic")
	remote := run(t, m.Root, "remote", "get-url", "origin")
	other := filepath.Join(t.TempDir(), "o2")
	run(t, filepath.Dir(other), "clone", "-q", "-b", "topic", remote, other)
	os.WriteFile(filepath.Join(other, "t.txt"), []byte("t\n"), 0o644)
	run(t, other, "add", ".")
	run(t, other, "commit", "-qm", "someone else's topic work")
	run(t, other, "push", "-q", "origin", "HEAD:topic")
	before := run(t, m.Root, "rev-parse", "topic")
	done, err := m.SyncBase(ctx)
	if run(t, m.Root, "rev-parse", "topic") != before {
		t.Fatalf("topic branch moved: %q %v", done, err)
	}
}

// G01 (recheck): a file name with glob characters is a literal path, not a
// pattern: "*.cfg" is not "tracked" because existing.cfg is.
func TestG01GlobNamedIgnoredFile(t *testing.T) {
	m, push := syncRepo(t)
	push("existing.cfg") // tracked, and synced into the main checkout
	if _, err := m.SyncBase(ctx); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(m.Root, ".git", "info", "exclude"), []byte("\\*.cfg\n"), 0o644)
	os.WriteFile(filepath.Join(m.Root, "*.cfg"), []byte("mine\n"), 0o644)
	push("*.cfg")
	_, err := m.SyncBase(ctx)
	if _, ok := err.(*SyncSkip); !ok {
		t.Fatalf("want a skip, got %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(m.Root, "*.cfg")); string(b) != "mine\n" {
		t.Fatalf("file named *.cfg replaced: %q", b)
	}
}

// G01 (third recheck): a file name with a leading blank is kept too. The first
// name of `git diff -z` must not lose its blanks to output trimming.
func TestG01LeadingBlankIgnoredFile(t *testing.T) {
	m, push := syncRepo(t)
	os.WriteFile(filepath.Join(m.Root, ".git", "info", "exclude"), []byte(" local.cfg\n"), 0o644)
	os.WriteFile(filepath.Join(m.Root, " local.cfg"), []byte("mine\n"), 0o644)
	push(" local.cfg")
	_, err := m.SyncBase(ctx)
	if sk, ok := err.(*SyncSkip); !ok || !strings.Contains(sk.Reason, " local.cfg") {
		t.Fatalf("want a skip naming \" local.cfg\", got %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(m.Root, " local.cfg")); string(b) != "mine\n" {
		t.Fatalf("file \" local.cfg\" replaced: %q", b)
	}
}

// Finding 14: "merged" deletes the branch only while its tip is the merged
// work; a local commit made after the PR head keeps it, and a stale
// origin/... ref of a branch deleted on the remote does not count.
func TestRemoveSafelyBranchNeedsSavedTip(t *testing.T) {
	m := newRepo(t)
	p, err := m.Branch(ctx, "tm-dev-1", "sup/issue-1", "")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(p, "pr-work.txt"), []byte("pr\n"), 0o644)
	run(t, p, "add", ".")
	run(t, p, "commit", "-qm", "the PR")
	head, _ := gitIn(ctx, p, "rev-parse", "HEAD")
	run(t, p, "push", "-q", "origin", "HEAD:main") // merged
	os.WriteFile(filepath.Join(p, "later.txt"), []byte("later\n"), 0o644)
	run(t, p, "add", ".")
	run(t, p, "commit", "-qm", "local only, after the PR")
	// pushed once, then deleted on the remote: the local origin/ ref is stale
	run(t, p, "push", "-q", "origin", "HEAD:refs/heads/sup/issue-1")
	run(t, m.Root, "fetch", "-q", "origin")
	remote := run(t, m.Root, "remote", "get-url", "origin")
	run(t, remote, "branch", "-D", "sup/issue-1") // gone on the remote; origin/sup/issue-1 here is stale
	if !m.refExists(ctx, "refs/remotes/origin/sup/issue-1") {
		t.Fatal("setup: no stale remote-tracking ref")
	}
	r, err := m.RemoveSafely(ctx, p, "sup/issue-1", true, head)
	if err != nil || r.Left != "" || r.Branch == "" {
		t.Fatalf("clean worktree: %+v %v", r, err)
	}
	if !m.refExists(ctx, "refs/heads/sup/issue-1") {
		t.Fatal("branch with an unpushed commit deleted (merged flag or stale origin ref)")
	}
	// at the merged head (or behind it), the branch goes
	p2, _ := m.Branch(ctx, "tm-dev-2", "sup/issue-1", "")
	run(t, p2, "reset", "-q", "--hard", head)
	if r, err := m.RemoveSafely(ctx, p2, "sup/issue-1", true, head); err != nil || r.Branch != "" {
		t.Fatalf("at merged head: %+v %v", r, err)
	}
	if m.refExists(ctx, "refs/heads/sup/issue-1") {
		t.Fatal("merged branch kept")
	}
}

// The remote branch is deleted only while it is at the merged commit.
func TestDeleteRemoteBranch(t *testing.T) {
	m := newRepo(t)
	p, _ := m.Branch(ctx, "tm-dev-1", "sup/issue-1", "")
	os.WriteFile(filepath.Join(p, "b.txt"), []byte("b\n"), 0o644)
	run(t, p, "add", ".")
	run(t, p, "commit", "-qm", "b")
	run(t, p, "push", "-q", "origin", "sup/issue-1")
	merged := run(t, p, "rev-parse", "HEAD")
	os.WriteFile(filepath.Join(p, "c.txt"), []byte("c\n"), 0o644)
	run(t, p, "add", ".")
	run(t, p, "commit", "-qm", "pushed after the merge")
	run(t, p, "push", "-q", "origin", "sup/issue-1")
	if err := m.DeleteRemoteBranch(ctx, "sup/issue-1", merged); err == nil {
		t.Fatal("deleted a branch that moved after the merge")
	}
	head := run(t, p, "rev-parse", "HEAD")
	if err := m.DeleteRemoteBranch(ctx, "sup/issue-1", head); err != nil {
		t.Fatal(err)
	}
	if out := run(t, m.Root, "ls-remote", "origin", "refs/heads/sup/issue-1"); out != "" {
		t.Fatalf("remote branch still there: %s", out)
	}
	if err := m.DeleteRemoteBranch(ctx, "sup/issue-1", head); err != nil {
		t.Fatalf("already gone should be fine: %v", err)
	}
}

// 14 (recheck): only origin is pruned, so another remote's stale
// remote-tracking ref does not count as a copy.
func TestRemoveSafelyIgnoresOtherRemotesStaleRefs(t *testing.T) {
	m := newRepo(t)
	backup := filepath.Join(t.TempDir(), "backup.git")
	run(t, m.Root, "init", "-q", "--bare", backup)
	run(t, m.Root, "remote", "add", "backup", backup)
	p, err := m.Branch(ctx, "tm-dev-1", "sup/issue-1", "")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(p, "w.txt"), []byte("w\n"), 0o644)
	run(t, p, "add", ".")
	run(t, p, "commit", "-qm", "only local and on backup")
	run(t, p, "push", "-q", "backup", "HEAD:refs/heads/sup/issue-1")
	run(t, m.Root, "fetch", "-q", "backup")
	run(t, backup, "branch", "-D", "sup/issue-1") // gone there; backup/sup/issue-1 here is stale
	r, err := m.RemoveSafely(ctx, p, "sup/issue-1", true, "")
	if err != nil || r.Branch == "" || !m.refExists(ctx, "refs/heads/sup/issue-1") {
		t.Fatalf("branch deleted on another remote's stale ref: %+v %v", r, err)
	}
}

// 25: a commit made after the checks keeps the branch.
func TestRemoveSafelyBranchMovedAfterCheck(t *testing.T) {
	m := newRepo(t)
	p, err := m.Branch(ctx, "tm-dev-1", "sup/issue-1", "")
	if err != nil {
		t.Fatal(err)
	}
	run(t, p, "push", "-q", "origin", "sup/issue-1") // saved: the checks pass
	afterRemoveChecks = func(path string) {
		os.WriteFile(filepath.Join(path, "late.txt"), []byte("late\n"), 0o644)
		run(t, path, "add", ".")
		run(t, path, "commit", "-qm", "made after the checks")
	}
	defer func() { afterRemoveChecks = nil }()
	r, err := m.RemoveSafely(ctx, p, "sup/issue-1", true, "")
	// (the second check sees the new commit too: the checkout stays as well)
	if err != nil || (r.Branch == "" && r.Left == "") || !m.refExists(ctx, "refs/heads/sup/issue-1") {
		t.Fatalf("branch deleted after it moved: %+v %v", r, err)
	}
	if out, _ := gitIn(ctx, m.Root, "log", "-1", "--format=%s", "sup/issue-1"); out != "made after the checks" {
		t.Fatalf("branch tip %q", out)
	}
}

// 26: a base checkout whose fetch fails is refused, not cut from a stale copy.
func TestDetachedNeedsFetch(t *testing.T) {
	m, push := syncRepo(t)
	push("newer.txt")
	run(t, m.Root, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))
	if p, err := m.Detached(ctx, "tm-qa-1", "main"); err == nil {
		t.Fatalf("checkout made from a stale copy: %s", p)
	}
}

// 14 (round 6): with remote.origin.fetch narrowed to main, a successful
// `fetch --prune` never touches origin/sup/issue-1, so a stale copy of it
// must not count as the branch being saved.
func TestRemoveSafelyNarrowRefspecStaleRef(t *testing.T) {
	m := newRepo(t)
	p, err := m.Branch(ctx, "tm-dev-1", "sup/issue-1", "")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(p, "w.txt"), []byte("w\n"), 0o644)
	run(t, p, "add", ".")
	run(t, p, "commit", "-qm", "pushed, then the remote branch went")
	run(t, p, "push", "-q", "origin", "HEAD:refs/heads/sup/issue-1")
	run(t, m.Root, "fetch", "-q", "origin")
	run(t, m.Root, "config", "remote.origin.fetch", "+refs/heads/main:refs/remotes/origin/main")
	remote, _ := gitIn(ctx, m.Root, "remote", "get-url", "origin")
	run(t, remote, "branch", "-D", "sup/issue-1")
	if !m.refExists(ctx, "refs/remotes/origin/sup/issue-1") {
		t.Fatal("setup: the stale tracking ref should still be there")
	}
	r, err := m.RemoveSafely(ctx, p, "sup/issue-1", true, "")
	if err != nil || r.Branch == "" || !m.refExists(ctx, "refs/heads/sup/issue-1") {
		t.Fatalf("branch deleted on a stale origin ref outside the refspec: %+v %v", r, err)
	}
}

// 25 (round 6): a file written after the checks, right before the move,
// is judged in the attic: an untracked one keeps the checkout there.
func TestRemoveSafelyFileWrittenAfterCheck(t *testing.T) {
	m := newRepo(t)
	p, err := m.Branch(ctx, "tm-dev-1", "sup/issue-1", "")
	if err != nil {
		t.Fatal(err)
	}
	run(t, p, "push", "-q", "origin", "sup/issue-1")
	afterRemoveChecks = func(path string) {
		os.WriteFile(filepath.Join(path, "late.txt"), []byte("mine\n"), 0o644)
	}
	defer func() { afterRemoveChecks = nil }()
	r, err := m.RemoveSafely(ctx, p, "sup/issue-1", true, "")
	dir := mustKeep(t, m, r, err, p, "late.txt")
	mustRead(t, filepath.Join(dir, "late.txt"), "mine\n")
}

// 26 (round 6): with remote.origin.fetch not covering main, the fetch works
// but origin/main stays old; the qa checkout must still be origin's main now.
func TestDetachedNarrowRefspecGetsCurrentBase(t *testing.T) {
	m, push := syncRepo(t)
	run(t, m.Root, "config", "remote.origin.fetch", "+refs/heads/other:refs/remotes/origin/other")
	push("newer.txt")
	remote, _ := gitIn(ctx, m.Root, "remote", "get-url", "origin")
	want, _ := gitIn(ctx, remote, "rev-parse", "main")
	if old, _ := gitIn(ctx, m.Root, "rev-parse", "origin/main"); old == want {
		t.Fatal("setup: origin/main should be stale")
	}
	p, err := m.Detached(ctx, "tm-qa-1", "main")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := gitIn(ctx, p, "rev-parse", "HEAD"); got != want {
		t.Fatalf("qa checkout at %s, origin's main is %s", got, want)
	}
}

// 25 (round 6): when the second check itself fails, the worktree is put back
// and an error returned (retried), not reported as left alone for good.
func TestRemoveSafelySecondCheckFails(t *testing.T) {
	m := newRepo(t)
	p, err := m.Branch(ctx, "tm-dev-1", "sup/issue-1", "")
	if err != nil {
		t.Fatal(err)
	}
	run(t, p, "push", "-q", "origin", "sup/issue-1")
	afterRemoveChecks = func(path string) {
		os.WriteFile(filepath.Join(path, ".git"), []byte("gitdir: /nonexistent\n"), 0o644) // breaks git in it
	}
	defer func() { afterRemoveChecks = nil }()
	r, err := m.RemoveSafely(ctx, p, "sup/issue-1", true, "")
	if err == nil || r.Left != "" {
		t.Fatalf("want a retryable error, got %+v %v", r, err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("not put back: %v", err)
	}
}

// 26 (round 7): origin switched its default branch and deleted main; the
// fetch works, but the local main is an old copy: no qa checkout from it.
func TestDetachedBaseGoneFromOrigin(t *testing.T) {
	m, push := syncRepo(t)
	push("newer.txt")
	remote, _ := gitIn(ctx, m.Root, "remote", "get-url", "origin")
	run(t, remote, "branch", "-m", "main", "trunk")
	if p, err := m.Detached(ctx, "tm-qa-1", "main"); err == nil {
		t.Fatalf("checkout made from the local copy of a branch origin no longer has: %s", p)
	}
	if p, err := m.Detached(ctx, "tm-qa-2", "trunk"); err != nil {
		t.Fatalf("origin's branch: %v", err)
	} else if got, _ := gitIn(ctx, p, "rev-parse", "HEAD"); got != run(t, remote, "rev-parse", "trunk") {
		t.Fatalf("at %s", got)
	}
}

// Round 9 #1: a plain directory where the checkout would go (inside the main
// checkout, not a registered worktree) is neither used nor touched; the main
// checkout's HEAD stays where it was.
func TestDetachedPlainDirNotTouched(t *testing.T) {
	m, push := syncRepo(t)
	push("newer.txt")
	plain := filepath.Join(m.Dir, "tm-qa-1")
	os.MkdirAll(plain, 0o755)
	os.WriteFile(filepath.Join(plain, "mine.txt"), []byte("x\n"), 0o644)
	before, _ := gitIn(ctx, m.Root, "rev-parse", "HEAD")
	if _, err := m.Detached(ctx, "tm-qa-1", "main"); err == nil {
		t.Fatal("a plain directory was taken for a worktree")
	}
	if after, _ := gitIn(ctx, m.Root, "rev-parse", "HEAD"); after != before {
		t.Fatalf("main checkout moved: %s -> %s", before, after)
	}
	if _, err := os.Stat(filepath.Join(plain, "mine.txt")); err != nil {
		t.Fatalf("plain directory touched: %v", err)
	}
}

// Round 11 #4: when git cannot say whether the checkout is on a branch, it is
// not taken for a fresh detached one.
func TestDetachedBranchQueryFails(t *testing.T) {
	m, _ := syncRepo(t)
	p, err := m.Detached(ctx, "tm-qa-1", "main")
	if err != nil {
		t.Fatal(err)
	}
	run(t, p, "switch", "-q", "-c", "mine")
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := "#!/bin/sh\ncase \"$*\" in *show-current*|*symbolic-ref*) echo 'fatal: broken' >&2; exit 128;; esac\nexec " + real + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	p2, err := m.Detached(ctx, "tm-qa-1", "main")
	if err == nil {
		if cur, _ := exec.Command(real, "-C", p2, "branch", "--show-current").Output(); strings.TrimSpace(string(cur)) != "" {
			t.Fatalf("a checkout on branch %s handed back as detached", strings.TrimSpace(string(cur)))
		}
	}
}

// Work for another branch starts from origin's copy of it, even with a fetch
// refspec that leaves it out; a branch origin lacks is refused, not swapped
// for the base.
func TestBranchFromAnotherBase(t *testing.T) {
	m := newRepo(t)
	run(t, m.Root, "checkout", "-q", "-b", "dev")
	os.WriteFile(filepath.Join(m.Root, "dev.txt"), []byte("dev\n"), 0o644)
	run(t, m.Root, "add", ".")
	run(t, m.Root, "commit", "-qm", "dev only")
	run(t, m.Root, "push", "-q", "origin", "dev")
	devHead := run(t, m.Root, "rev-parse", "HEAD")
	run(t, m.Root, "checkout", "-q", "main")
	run(t, m.Root, "branch", "-q", "-D", "dev")
	run(t, m.Root, "update-ref", "-d", "refs/remotes/origin/dev")
	run(t, m.Root, "config", "remote.origin.fetch", "+refs/heads/main:refs/remotes/origin/main")
	p, err := m.Branch(ctx, "tm-dev-1", "sup/issue-5", "dev")
	if err != nil {
		t.Fatal(err)
	}
	if got := run(t, p, "rev-parse", "HEAD"); got != devHead {
		t.Fatalf("started from %s, not dev's %s", got, devHead)
	}
	if r := m.BaseRefOf("dev"); r != "origin/dev" {
		t.Fatalf("BaseRefOf(dev) = %q", r)
	}
	if _, err := m.Branch(ctx, "tm-dev-2", "sup/issue-6", "stage"); err == nil || !strings.Contains(err.Error(), "origin does not have") {
		t.Fatalf("a missing base: %v", err)
	}
	if m.refExists(ctx, "refs/heads/sup/issue-6") {
		t.Fatal("a branch was made from something else")
	}
}
