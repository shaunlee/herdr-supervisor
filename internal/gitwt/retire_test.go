package gitwt

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// mustKeep: RemoveSafely kept what the checkout holds. It says why (Left:
// in place, or Kept: moved to the attic), the checkout is a worktree git
// knows where it says, and a purge right now (age 0) does not delete it. It
// returns where the checkout is.
func mustKeep(t *testing.T, m *Manager, r Removal, err error, path, why string) string {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	reason := r.Left + r.Kept
	if reason == "" || (why != "" && !strings.Contains(reason, why)) {
		t.Fatalf("not kept (want %q): %+v", why, r)
	}
	dir := path
	if r.Left == "" {
		dir = r.Attic
		if dir == "" || !strings.Contains(dir, string(filepath.Separator)+"attic"+string(filepath.Separator)) {
			t.Fatalf("moved where? %+v", r)
		}
		if _, serr := os.Stat(path); serr == nil {
			t.Fatalf("Attic set but %s still there", path)
		}
	}
	if !m.registered(ctx, dir) {
		t.Fatalf("%s is not a worktree git knows", dir)
	}
	gone, kept, perr := m.PurgeAttic(ctx)
	if perr != nil {
		t.Fatal(perr)
	}
	for _, g := range gone {
		if evalDir(g) == evalDir(dir) {
			t.Fatalf("purged at once: %s", dir)
		}
	}
	if r.Left == "" && kept[dir] == "" {
		// a gate error (cannot tell) also keeps it, but then without a reason
		if _, serr := os.Stat(dir); serr != nil {
			t.Fatalf("gone from the attic: %v", serr)
		}
	}
	return dir
}

func mustRead(t *testing.T, path, want string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil || string(b) != want {
		t.Fatalf("%s: %q %v, want %q", path, b, err, want)
	}
}

func mustPurge(t *testing.T, m *Manager, dir string) {
	t.Helper()
	gone, kept, err := m.PurgeAttic(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range gone {
		if evalDir(g) == evalDir(dir) {
			return
		}
	}
	t.Fatalf("not purged: %s (kept: %q)", dir, kept[dir])
}

func atticWorktrees(t *testing.T, m *Manager) []string {
	t.Helper()
	ents, _ := os.ReadDir(m.atticDir())
	var out []string
	for _, e := range ents {
		p := filepath.Join(m.atticDir(), e.Name())
		if m.registered(ctx, p) {
			out = append(out, p)
		}
	}
	return out
}

// Untracked and ignored files go to the attic with the checkout, whatever
// status.showUntrackedFiles says; the untracked one keeps it there, the
// ignored one does not: once the untracked one is gone, the purge deletes it.
func TestRemoveSafelyKeepsIgnoredAndUntracked(t *testing.T) {
	m := newRepo(t)
	run(t, m.Root, "config", "status.showUntrackedFiles", "no")
	p, err := m.Branch(ctx, "tm-dev-1", "sup/issue-1", "")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(m.Root, ".git", "info", "exclude"), []byte("private.cfg\n"), 0o644)
	os.WriteFile(filepath.Join(p, "notes.txt"), []byte("mine\n"), 0o644)
	os.WriteFile(filepath.Join(p, "private.cfg"), []byte("secret\n"), 0o644)
	r, err := m.RemoveSafely(ctx, p, "sup/issue-1", true, "")
	dir := mustKeep(t, m, r, err, p, "notes.txt")
	mustRead(t, filepath.Join(dir, "notes.txt"), "mine\n")
	mustRead(t, filepath.Join(dir, "private.cfg"), "secret\n")
	if l, _ := m.List(ctx); len(l) != 0 {
		t.Fatalf("the attic copy is listed with the agents' worktrees: %v", l)
	}
	if cur, _ := gitIn(ctx, dir, "branch", "--show-current"); cur != "" {
		t.Fatalf("the attic copy still has branch %s", cur)
	}
	os.Remove(filepath.Join(dir, "notes.txt"))
	mustPurge(t, m, dir)
}

// A detached checkout's commit that nothing else holds keeps it.
func TestRemoveSafelyDetachedCommit(t *testing.T) {
	m := newRepo(t)
	p, err := m.Detached(ctx, "tm-res-1", "main")
	if err != nil {
		t.Fatal(err)
	}
	// nothing in it at all: deleted at once, not kept in the attic
	r, err := m.RemoveSafely(ctx, p, "", false, "")
	if err != nil || r.Left != "" || r.Kept != "" || r.Attic != "" {
		t.Fatalf("detached at origin/main: %+v %v", r, err)
	}
	if _, err := os.Stat(p); err == nil || len(atticWorktrees(t, m)) != 0 {
		t.Fatal("a clean checkout was not deleted")
	}
	p, _ = m.Detached(ctx, "tm-res-2", "main")
	os.WriteFile(filepath.Join(p, "x.txt"), []byte("x\n"), 0o644)
	run(t, p, "add", ".")
	run(t, p, "commit", "-qm", "local, on no branch")
	sha := run(t, p, "rev-parse", "HEAD")
	r, err = m.RemoveSafely(ctx, p, "", false, "")
	dir := mustKeep(t, m, r, err, p, "on no branch")
	if got := run(t, dir, "rev-parse", "HEAD"); got != sha {
		t.Fatalf("attic copy at %s, want %s", got, sha)
	}
}

// Uncommitted work keeps the checkout; a branch whose commit is only local
// is kept; a pushed one goes.
func TestRemoveSafely(t *testing.T) {
	m := newRepo(t)
	p, err := m.Branch(ctx, "tm-dev-1", "sup/issue-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if l, _ := m.List(ctx); l[p] != "sup/issue-1" {
		t.Fatalf("list %v", l)
	}
	os.WriteFile(filepath.Join(p, "wip.txt"), []byte("wip\n"), 0o644)
	r, err := m.RemoveSafely(ctx, p, "sup/issue-1", true, "")
	dir := mustKeep(t, m, r, err, p, "wip.txt")
	mustRead(t, filepath.Join(dir, "wip.txt"), "wip\n")

	p2, err := m.Branch(ctx, "tm-dev-2", "sup/issue-1", "")
	if err != nil {
		t.Fatalf("branch not free after its checkout was retired: %v", err)
	}
	os.WriteFile(filepath.Join(p2, "c.txt"), []byte("c\n"), 0o644)
	run(t, p2, "add", ".")
	run(t, p2, "commit", "-qm", "local only")
	r, err = m.RemoveSafely(ctx, p2, "sup/issue-1", true, "")
	if err != nil || r.Branch == "" || !m.refExists(ctx, "refs/heads/sup/issue-1") {
		t.Fatalf("unpushed branch: %+v %v", r, err)
	}
	p3, _ := m.Branch(ctx, "tm-dev-3", "sup/issue-1", "")
	run(t, p3, "push", "-q", "origin", "sup/issue-1")
	if r, err := m.RemoveSafely(ctx, p3, "sup/issue-1", true, ""); err != nil || r.Branch != "" {
		t.Fatalf("pushed: %+v %v", r, err)
	}
	if m.refExists(ctx, "refs/heads/sup/issue-1") {
		t.Fatal("pushed branch not deleted")
	}
}

// With origin unreachable, nothing can be told: the checkout is moved, not
// deleted, and the purge keeps it.
func TestRemoveSafelyOriginUnreachable(t *testing.T) {
	m, push := syncRepo(t)
	push("newer.txt") // origin/main moves ahead of local main
	run(t, m.Root, "fetch", "-q", "origin")
	p, err := m.Detached(ctx, "tm-res-1", "main")
	if err != nil {
		t.Fatal(err)
	}
	head := run(t, p, "rev-parse", "HEAD")
	run(t, m.Root, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))
	run(t, m.Root, "update-ref", "-d", "refs/remotes/origin/main")
	run(t, m.Root, "update-ref", "-d", "refs/sup/origin/main")
	r, err := m.RemoveSafely(ctx, p, "", false, "")
	if err != nil || r.Attic == "" {
		t.Fatalf("%+v %v", r, err)
	}
	gone, _, _ := m.PurgeAttic(ctx)
	if len(gone) != 0 {
		t.Fatalf("purged although origin could not be asked: %v", gone)
	}
	if got := run(t, r.Attic, "rev-parse", "HEAD"); got != head {
		t.Fatal("moved copy changed")
	}
}

// An agent that detached HEAD in a branch worktree and committed there.
func TestRemoveSafelyDetachedInsideBranchWorktree(t *testing.T) {
	m := newRepo(t)
	p, err := m.Branch(ctx, "tm-dev-1", "sup/issue-1", "")
	if err != nil {
		t.Fatal(err)
	}
	run(t, p, "checkout", "-q", "--detach")
	os.WriteFile(filepath.Join(p, "x.txt"), []byte("x\n"), 0o644)
	run(t, p, "add", ".")
	run(t, p, "commit", "-qm", "on no branch")
	r, err := m.RemoveSafely(ctx, p, "sup/issue-1", true, "")
	dir := mustKeep(t, m, r, err, p, "on no branch")
	mustRead(t, filepath.Join(dir, "x.txt"), "x\n")
}

// Changes at the last moment (right before the move) go with the checkout.
func TestRemoveSafelyLateChanges(t *testing.T) {
	cases := []struct {
		name, why string
		change    func(t *testing.T, path string)
		check     func(t *testing.T, dir string)
	}{
		{"file", "late.txt", func(t *testing.T, path string) {
			os.WriteFile(filepath.Join(path, "late.txt"), []byte("late\n"), 0o644)
		}, func(t *testing.T, dir string) { mustRead(t, filepath.Join(dir, "late.txt"), "late\n") }},
		{"detached commit", "on no branch", func(t *testing.T, path string) {
			run(t, path, "checkout", "-q", "--detach")
			run(t, path, "commit", "-q", "--allow-empty", "-m", "late")
		}, func(t *testing.T, dir string) {
			if got := run(t, dir, "log", "-1", "--format=%s"); got != "late" {
				t.Fatalf("HEAD %q", got)
			}
		}},
		{"rebase", "rebase", func(t *testing.T, path string) {
			base := run(t, path, "rev-parse", "HEAD")
			run(t, path, "checkout", "-q", "--detach")
			run(t, path, "commit", "-q", "--allow-empty", "-m", "side")
			ed := filepath.Join(t.TempDir(), "todo.sh")
			os.WriteFile(ed, []byte("#!/bin/sh\necho break > \"$1\"\n"), 0o755)
			t.Setenv("GIT_SEQUENCE_EDITOR", ed)
			run(t, path, "rebase", "-q", "-i", base)
		}, func(t *testing.T, dir string) {
			if op, _ := opUnderWay(ctx, dir); op == "" {
				t.Fatal("the rebase was lost")
			}
			if _, err := gitIn(ctx, dir, "rev-parse", "--verify", "--quiet", "ORIG_HEAD"); err != nil {
				t.Fatal("ORIG_HEAD lost")
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := newRepo(t)
			p := pushedBranch(t, m, "tm-dev-1")
			afterRemoveChecks = func(path string) { c.change(t, path) }
			defer func() { afterRemoveChecks = nil }()
			r, err := m.RemoveSafely(ctx, p, "sup/issue-1", true, "")
			afterRemoveChecks = nil
			c.check(t, mustKeep(t, m, r, err, p, c.why))
		})
	}
}

// A removal an older version interrupted after its rename into the attic
// (.removing-*) is put back and then retired like any other.
func TestRemoveSafelyInterruptedAfterMove(t *testing.T) {
	m := newRepo(t)
	p := pushedBranch(t, m, "tm-dev-1")
	attic := m.atticDir()
	os.MkdirAll(filepath.Join(attic, ".removing-tm-dev-10-20260101-000000"), 0o755)
	stage := filepath.Join(attic, ".removing-tm-dev-1-20260101-000000")
	if err := os.Rename(p, stage); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(stage, "notes.txt"), []byte("mine\n"), 0o644)
	if gone, _, err := m.PurgeAttic(ctx); err != nil || len(gone) != 0 {
		t.Fatalf("purge took an interrupted removal: %v %v", gone, err)
	}
	r, err := m.RemoveSafely(ctx, p, "sup/issue-1", true, "")
	dir := mustKeep(t, m, r, err, p, "notes.txt")
	mustRead(t, filepath.Join(dir, "notes.txt"), "mine\n")
	if _, err := os.Stat(filepath.Join(attic, ".removing-tm-dev-10-20260101-000000")); err != nil {
		t.Fatal("the sibling's staging dir was touched")
	}
	// git forgot a staged checkout meanwhile: files come back, left alone
	p2 := pushedBranch2(t, m, "tm-dev-2", "sup/issue-2")
	stage2 := filepath.Join(attic, ".removing-tm-dev-2-20260101-000000")
	if err := os.Rename(p2, stage2); err != nil {
		t.Fatal(err)
	}
	run(t, m.Root, "worktree", "prune")
	r, err = m.RemoveSafely(ctx, p2, "sup/issue-2", true, "")
	if err != nil || r.Left == "" {
		t.Fatalf("unregistered leftover: %+v %v", r, err)
	}
	if _, err := os.Stat(filepath.Join(p2, "a.txt")); err != nil {
		t.Fatalf("files not moved back: %v", err)
	}
}

func pushedBranch2(t *testing.T, m *Manager, name, branch string) string {
	t.Helper()
	p, err := m.Branch(ctx, name, branch, "")
	if err != nil {
		t.Fatal(err)
	}
	run(t, p, "push", "-q", "origin", branch)
	return p
}

// Detached never reuses an earlier checkout at its path: it is retired, its
// changes and commits kept in the attic, and a new one is made at origin's
// commit now.
func TestDetachedExistingCheckoutReplaced(t *testing.T) {
	m, push := syncRepo(t)
	f, _ := os.OpenFile(filepath.Join(m.Root, ".git", "info", "exclude"), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	f.WriteString("*.cfg\n")
	f.Close()
	remote, _ := gitIn(ctx, m.Root, "remote", "get-url", "origin")
	p, err := m.Detached(ctx, "tm-qa-1", "main")
	if err != nil {
		t.Fatal(err)
	}
	// changes, an ignored file, a local-only commit, a hidden change, a
	// branch, a paused rebase: each time a new checkout, the old one kept
	// (an ignored file only, or merely being on a branch that keeps its
	// commit, loses nothing: deleted at once)
	steps := []func(dir string){
		func(dir string) { os.WriteFile(filepath.Join(dir, "scratch.txt"), []byte("x\n"), 0o644) },
		func(dir string) { os.WriteFile(filepath.Join(dir, "local.cfg"), []byte("secret\n"), 0o644) },
		func(dir string) {
			run(t, dir, "commit", "-q", "--allow-empty", "-m", "only here")
		},
		func(dir string) {
			run(t, dir, "update-index", "--assume-unchanged", "a.txt")
			os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hidden\n"), 0o644)
		},
		func(dir string) { run(t, dir, "switch", "-q", "-c", "mine") },
		func(dir string) {
			base := run(t, dir, "rev-parse", "HEAD")
			run(t, dir, "commit", "-q", "--allow-empty", "-m", "side")
			ed := filepath.Join(t.TempDir(), "todo.sh")
			os.WriteFile(ed, []byte("#!/bin/sh\necho break > \"$1\"\n"), 0o755)
			t.Setenv("GIT_SEQUENCE_EDITOR", ed)
			run(t, dir, "rebase", "-q", "-i", base)
		},
	}
	for i, step := range steps {
		step(p)
		push("newer" + string(rune('a'+i)) + ".txt")
		before := len(atticWorktrees(t, m))
		clean := i == 1 || i == 4
		p2, err := m.Detached(ctx, "tm-qa-1", "main")
		if err != nil || evalDir(p2) != evalDir(p) {
			t.Fatalf("step %d: %s %v", i, p2, err)
		}
		if got, want := run(t, p2, "rev-parse", "HEAD"), run(t, remote, "rev-parse", "main"); got != want {
			t.Fatalf("step %d: new checkout at %s, origin's main is %s", i, got, want)
		}
		if st := run(t, p2, "status", "--porcelain", "--untracked-files=all"); st != "" {
			t.Fatalf("step %d: new checkout not clean: %s", i, st)
		}
		if after := len(atticWorktrees(t, m)); (!clean && after != before+1) || (clean && after != before) {
			t.Fatalf("step %d: the old checkout is not in the attic (%d -> %d)", i, before, after)
		}
	}
	// everything is still somewhere
	var found []string
	for _, d := range atticWorktrees(t, m) {
		found = append(found, d)
	}
	has := func(what string, ok func(dir string) bool) {
		for _, d := range found {
			if ok(d) {
				return
			}
		}
		t.Fatalf("%s lost", what)
	}
	has("scratch.txt", func(d string) bool { _, err := os.Stat(filepath.Join(d, "scratch.txt")); return err == nil })
	has("the local-only commit", func(d string) bool { s, _ := gitIn(ctx, d, "log", "-1", "--format=%s"); return s == "only here" })
	has("the hidden change", func(d string) bool {
		b, _ := os.ReadFile(filepath.Join(d, "a.txt"))
		return string(b) == "hidden\n"
	})
	has("the rebase", func(d string) bool { op, _ := opUnderWay(ctx, d); return op != "" })
	if !m.refExists(ctx, "refs/heads/mine") {
		t.Fatal("branch mine lost")
	}
	// and the purge keeps all of these
	gone, kept, _ := m.PurgeAttic(ctx)
	if len(gone) != 0 || len(kept) != len(found) || !m.refExists(ctx, "refs/heads/mine") {
		t.Fatalf("purge: gone %v kept %v", gone, kept)
	}
}

// Round 14 #1: the ref that saved a retired checkout's commit is deleted
// after the move: the purge judges again and keeps it.
func TestPurgeJudgesAgain(t *testing.T) {
	m := newRepo(t)
	p, err := m.Detached(ctx, "tm-res-1", "main")
	if err != nil {
		t.Fatal(err)
	}
	run(t, p, "commit", "-q", "--allow-empty", "-m", "held by a branch")
	sha := run(t, p, "rev-parse", "HEAD")
	run(t, m.Root, "branch", "keep", sha)
	dir, err := m.retire(ctx, p, "") // in the attic while the branch saved it
	if err != nil {
		t.Fatal(err)
	}
	run(t, m.Root, "branch", "-D", "keep")
	gone, kept, _ := m.PurgeAttic(ctx)
	if len(gone) != 0 || !strings.Contains(kept[dir], "on no branch") {
		t.Fatalf("purged after its only ref went: gone %v kept %v", gone, kept)
	}
	if got := run(t, dir, "rev-parse", "HEAD"); got != sha {
		t.Fatal("commit lost")
	}
}

// Round 14 #2, #3 (and 13 #3): a checkout with an initialized submodule is
// not moved (git cannot): it stays in place, with whatever the submodule
// holds (hidden changes, a rebase, commits its remote lacks).
func TestRemoveSafelySubmoduleStaysInPlace(t *testing.T) {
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
	run(t, p, "commit", "-qm", "add sub")
	run(t, filepath.Join(p, "sub"), "commit", "-q", "--allow-empty", "-m", "only in the submodule")
	r, err := m.RemoveSafely(ctx, p, "sup/issue-1", true, "")
	mustKeep(t, m, r, err, p, "submodule")
	if got := run(t, filepath.Join(p, "sub"), "log", "-1", "--format=%s"); got != "only in the submodule" {
		t.Fatal("submodule commit lost")
	}
	if !m.refExists(ctx, "refs/heads/sup/issue-1") {
		t.Fatal("the branch of a checkout kept in place was deleted")
	}
}

// Round 14 #4 (and 13 #2): files the index marks assume-unchanged or
// skip-worktree keep a retired checkout whatever changed in them (content,
// mode), and also when nothing did: the purge does not judge them.
func TestRemoveSafelyIndexFlagsKeep(t *testing.T) {
	cases := map[string]func(dir string){
		"assume-unchanged content": func(dir string) {
			run(t, dir, "update-index", "--assume-unchanged", "a.txt")
			os.WriteFile(filepath.Join(dir, "a.txt"), []byte("local change\n"), 0o644)
		},
		"skip-worktree content": func(dir string) {
			run(t, dir, "update-index", "--skip-worktree", "a.txt")
			os.WriteFile(filepath.Join(dir, "a.txt"), []byte("local change\n"), 0o644)
		},
		"assume-unchanged mode": func(dir string) {
			run(t, dir, "config", "core.filemode", "true")
			run(t, dir, "update-index", "--assume-unchanged", "a.txt")
			os.Chmod(filepath.Join(dir, "a.txt"), 0o755)
		},
		"flag only": func(dir string) { run(t, dir, "update-index", "--skip-worktree", "a.txt") },
	}
	for name, set := range cases {
		t.Run(name, func(t *testing.T) {
			m := newRepo(t)
			p := pushedBranch(t, m, "tm-dev-1")
			set(p)
			r, err := m.RemoveSafely(ctx, p, "sup/issue-1", true, "")
			mustKeep(t, m, r, err, p, "assume-unchanged or skip-worktree")
		})
	}
}

// Round 13 #6: a locked checkout stays in place, with the lock's reason.
func TestRemoveSafelyLocked(t *testing.T) {
	m := newRepo(t)
	p := pushedBranch(t, m, "tm-dev-1")
	run(t, m.Root, "worktree", "lock", "--reason", "on a usb disk", p)
	r, err := m.RemoveSafely(ctx, p, "sup/issue-1", false, "")
	mustKeep(t, m, r, err, p, "usb disk")
	run(t, m.Root, "worktree", "unlock", p)
	if r, err := m.RemoveSafely(ctx, p, "sup/issue-1", false, ""); err != nil || r.Left != "" {
		t.Fatalf("unlocked, still kept: %+v %v", r, err)
	}
	if _, err := os.Stat(p); err == nil {
		t.Fatal("still in place after the unlock")
	}
}

// Round 14 #7: the reviewer's head commit, already here, needs no fetch: a
// hung fetch does not stop the checkout.
func TestPRHeadLocalCommitNoFetch(t *testing.T) {
	m := newRepo(t)
	run(t, m.Root, "checkout", "-q", "-b", "feat")
	os.WriteFile(filepath.Join(m.Root, "b.txt"), []byte("b\n"), 0o644)
	run(t, m.Root, "add", ".")
	run(t, m.Root, "commit", "-qm", "feat")
	sha := run(t, m.Root, "rev-parse", "HEAD")
	run(t, m.Root, "checkout", "-q", "main")
	real := run(t, m.Root, "--exec-path") + "/git"
	if _, err := os.Stat(real); err != nil {
		t.Skip("no git binary in --exec-path")
	}
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\ncase \"$1\" in fetch) sleep 30;; esac\nexec "+real+" \"$@\"\n"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	start := time.Now()
	p, err := m.PRHead(ctx, "rev-1", 7, "feat", sha)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("waited %s on a fetch", d)
	}
	if got := run(t, p, "rev-parse", "HEAD"); got != sha {
		t.Fatalf("at %s, want %s", got, sha)
	}
	// a short sha is not trusted that way: it waits for the PR's own ref
}

// Ignored files (build output, caches) are not work: a checkout with only
// those goes at once, merged or not, with nothing waiting in the attic.
func TestRemoveSafelyIgnoredOnlyGoesAtOnce(t *testing.T) {
	m := newRepo(t)
	p, err := m.Branch(ctx, "tm-dev-1", "sup/issue-1", "")
	if err != nil {
		t.Fatal(err)
	}
	run(t, p, "commit", "-q", "--allow-empty", "-m", "not merged")
	run(t, p, "push", "-q", "origin", "sup/issue-1")
	os.WriteFile(filepath.Join(m.Root, ".git", "info", "exclude"), []byte("target/\n.env\n"), 0o644)
	os.MkdirAll(filepath.Join(p, "target", "debug"), 0o755)
	os.WriteFile(filepath.Join(p, "target", "debug", "app"), []byte("bin\n"), 0o644)
	os.WriteFile(filepath.Join(p, ".env"), []byte("K=v\n"), 0o644)
	r, err := m.RemoveSafely(ctx, p, "sup/issue-1", true, "")
	if err != nil || r.Left != "" || r.Kept != "" || r.Attic != "" {
		t.Fatalf("ignored files only: %+v %v", r, err)
	}
	if _, err := os.Stat(p); err == nil || len(atticWorktrees(t, m)) != 0 {
		t.Fatal("still on disk")
	}
}

// What an older version left in the attic (ignored files only, not a
// worktree) goes at the next purge, whatever its age.
func TestPurgeAtticOldCopyAtOnce(t *testing.T) {
	m := newRepo(t)
	old := filepath.Join(m.atticDir(), "tm-dev-1-"+time.Now().Format(stampLayout))
	os.MkdirAll(filepath.Join(old, "node_modules"), 0o755)
	os.WriteFile(filepath.Join(old, "node_modules", "x.js"), []byte("x\n"), 0o644)
	mustPurge(t, m, old)
	if _, err := os.Stat(old); err == nil {
		t.Fatal("old copy still there")
	}
}

// When git cannot list the worktrees (a cancelled context on shutdown, a
// timeout), the purge cannot tell a kept checkout from an old plain copy:
// it deletes nothing that round. A directory with a .git that git does not
// list is not an old copy either: it stays.
func TestPurgeAtticCannotTellDeletesNothing(t *testing.T) {
	m := newRepo(t)
	p, err := m.Branch(ctx, "tm-dev-1", "sup/issue-1", "")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(p, "wip.txt"), []byte("mine\n"), 0o644)
	r, err := m.RemoveSafely(ctx, p, "sup/issue-1", true, "")
	dir := mustKeep(t, m, r, err, p, "wip.txt")
	gone, _, err := m.PurgeAttic(canceledCtx())
	if err == nil || len(gone) != 0 {
		t.Fatalf("git failed, but the purge went on: gone %v err %v", gone, err)
	}
	mustRead(t, filepath.Join(dir, "wip.txt"), "mine\n")

	stray := filepath.Join(m.atticDir(), "stray-20260101-000000")
	os.MkdirAll(stray, 0o755)
	os.WriteFile(filepath.Join(stray, ".git"), []byte("gitdir: /nowhere\n"), 0o644)
	os.WriteFile(filepath.Join(stray, "notes.txt"), []byte("mine\n"), 0o644)
	gone, kept, err := m.PurgeAttic(ctx)
	if err != nil || len(gone) != 0 || kept[stray] == "" {
		t.Fatalf("unlisted checkout: gone %v kept %v err %v", gone, kept, err)
	}
	mustRead(t, filepath.Join(stray, "notes.txt"), "mine\n")
}

func canceledCtx() context.Context {
	c, cancel := context.WithCancel(context.Background())
	cancel()
	return c
}
