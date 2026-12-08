// Package gitwt manages per-agent git worktrees under .supervisor/worktrees.
package gitwt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Manager struct {
	Root string // main checkout
	Dir  string // where worktrees live
	Base string // configured base branch (optional)
	mu   sync.Mutex
}

// Every git call is bounded: by the caller's context (a spawn's timeout, a
// shutdown) and, without a deadline, by a default timeout. A hung fetch must
// not block a spawn, the team or a hot upgrade.
const (
	gitTimeout   = time.Minute
	fetchTimeout = 3 * time.Minute
)

func (m *Manager) git(ctx context.Context, args ...string) (string, error) {
	return gitIn(ctx, m.Root, args...)
}

func gitIn(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := gitRaw(ctx, dir, args...)
	return strings.TrimSpace(out), err
}

// gitRaw returns git's output as is: NUL-separated lists (-z) must keep the
// leading and trailing blanks of their file names.
func gitRaw(ctx context.Context, dir string, args ...string) (string, error) {
	out, _, err := gitCode(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	return out, nil
}

// gitCode is gitRaw that also hands back the exit status. A non-zero exit
// is still an error; out holds what git printed before it.
func gitCode(ctx context.Context, dir string, args ...string) (string, int, error) {
	if _, ok := ctx.Deadline(); !ok {
		d := gitTimeout
		if len(args) > 0 && args[0] == "fetch" {
			d = fetchTimeout
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0") // never wait for a credential prompt
	cmd.WaitDelay = 5 * time.Second                         // don't wait on pipes a killed git left open
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		code := -1
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}
		if ctx.Err() != nil {
			err = fmt.Errorf("%v (%v)", err, ctx.Err())
		}
		return string(out), code, fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), 0, nil
}

func (m *Manager) hasRemote(ctx context.Context) bool {
	_, err := m.git(ctx, "remote", "get-url", "origin")
	return err == nil
}

// owned reports whether path is one of our worktrees: a direct child of Dir,
// compared after resolving symlinks. A string prefix is not enough: a sibling
// like "<Dir>-old/x" or "<Dir>/../x" must never be force-removed.
func (m *Manager) owned(path string) bool {
	if path == "" || m.Dir == "" {
		return false
	}
	clean := filepath.Clean(path)
	name := filepath.Base(clean)
	if name == "." || name == ".." || name == string(filepath.Separator) {
		return false
	}
	return evalDir(filepath.Dir(clean)) == evalDir(filepath.Clean(m.Dir))
}

// registered reports whether path is a worktree of this repository.
func (m *Manager) registered(ctx context.Context, path string) bool {
	ps, err := m.worktreePaths(ctx)
	return err == nil && ps[evalDir(path)]
}

// worktreePaths: the worktrees git lists (evalDir'd paths).
func (m *Manager) worktreePaths(ctx context.Context) (map[string]bool, error) {
	out, err := m.git(ctx, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	ps := map[string]bool{}
	for _, l := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(l, "worktree "); ok {
			ps[evalDir(p)] = true
		}
	}
	return ps, nil
}

// HasCommit reports whether the worktree at path contains commit sha (its
// HEAD is sha or a descendant).
func (m *Manager) HasCommit(ctx context.Context, path, sha string) (bool, error) {
	if _, err := gitIn(ctx, path, "merge-base", "--is-ancestor", sha, "HEAD"); err != nil {
		if strings.Contains(err.Error(), "exit status 1") {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// BaseBranch returns the branch PRs target (e.g. "main").
func (m *Manager) BaseBranch() string { return m.baseBranch(context.Background()) }

// BaseRef is what work is compared with and merged from: origin's base branch
// when there is a remote (worktrees are created from it), else the local one.
// The local base branch can lag behind origin.
func (m *Manager) BaseRef() string { return m.BaseRefOf("") }

// FetchBranch updates origin/<branch> from origin, even where the fetch
// refspec leaves it out (a single-branch clone). Without a remote there is
// nothing to fetch.
func (m *Manager) FetchBranch(ctx context.Context, branch string) error {
	if !m.hasRemote(ctx) {
		return nil
	}
	_, err := m.git(ctx, "fetch", "--quiet", "--no-tags", "origin", "+refs/heads/"+branch+":refs/remotes/origin/"+branch)
	return err
}

// BaseRefOf is BaseRef for branch ("" = the base branch).
func (m *Manager) BaseRefOf(branch string) string {
	ctx := context.Background()
	if branch == "" {
		branch = m.baseBranch(ctx)
	}
	if m.hasRemote(ctx) {
		return "origin/" + branch
	}
	return branch
}

// SyncSkip is why SyncBase left the local base branch alone. NeedsHuman is
// set when it can only be resolved by hand (the branches diverged).
type SyncSkip struct {
	Reason     string
	NeedsHuman bool
}

func (s *SyncSkip) Error() string { return s.Reason }

// NeedsHumanFix lets callers ask without importing this package.
func (s *SyncSkip) NeedsHumanFix() bool { return s.NeedsHuman }

// SyncBase fast-forwards the local base branch (e.g. main) to origin's after
// a fetch, so it does not fall behind as PRs merge. Only a fast-forward, and
// only where nobody can lose work: the branch is checked out nowhere (the ref
// is moved), or in the main checkout with no staged or unstaged changes (git
// merge --ff-only, which also refuses to overwrite untracked files). Anything
// else is a *SyncSkip. It returns what it did, or "" when nothing was needed.
func (m *Manager) SyncBase(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.hasRemote(ctx) {
		return "", nil
	}
	base, ok := m.knownBase(ctx)
	if !ok {
		// baseBranch would fall back to the current branch: that may be a
		// topic branch, which this must never move
		return "", &SyncSkip{Reason: "the base branch is unknown (no base_branch in the config and no origin/HEAD); " +
			"set base_branch or run `git remote set-head origin --auto`"}
	}
	if _, err := m.git(ctx, "fetch", "--quiet", "origin", base); err != nil {
		return "", fmt.Errorf("fetch origin %s: %w", base, err)
	}
	local, err := m.git(ctx, "rev-parse", "--verify", "--quiet", "refs/heads/"+base)
	if err != nil || local == "" {
		return "", nil // no local base branch to keep current
	}
	remote, err := m.git(ctx, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+base)
	if err != nil || remote == "" || remote == local {
		return "", nil
	}
	if _, err := m.git(ctx, "merge-base", "--is-ancestor", local, remote); err != nil {
		if _, aerr := m.git(ctx, "merge-base", "--is-ancestor", remote, local); aerr == nil {
			return "", &SyncSkip{Reason: fmt.Sprintf("local %s is ahead of origin/%s (unpushed commits); left as is", base, base)}
		}
		return "", &SyncSkip{Reason: fmt.Sprintf("local %s and origin/%s have diverged; reconcile them by hand", base, base), NeedsHuman: true}
	}
	n, _ := m.git(ctx, "rev-list", "--count", local+".."+remote)
	switch where := m.checkedOut(ctx, base); {
	case where == "":
		if _, err := m.git(ctx, "update-ref", "-m", "sup: fast-forward to origin/"+base, "refs/heads/"+base, remote, local); err != nil {
			return "", err
		}
	case samePath(where, m.Root):
		st, err := m.git(ctx, "status", "--porcelain", "--untracked-files=no")
		if err != nil {
			return "", err
		}
		if st != "" {
			return "", &SyncSkip{Reason: fmt.Sprintf("%s is %s commit(s) behind origin/%s, but %s has local changes; not touching it", base, n, base, m.Root)}
		}
		// git replaces ignored files freely: never let it take a local one
		if p := m.untrackedInTheWay(ctx, local, remote); p != "" {
			return "", &SyncSkip{Reason: fmt.Sprintf("%s is %s commit(s) behind origin/%s, but the update would replace %s, a local file git does not track (ignored or untracked); not touching it", base, n, base, p)}
		}
		if _, err := m.git(ctx, "merge", "--ff-only", "--quiet", "refs/remotes/origin/"+base); err != nil {
			return "", &SyncSkip{Reason: fmt.Sprintf("%s could not be fast-forwarded in %s: %v", base, m.Root, err)}
		}
	default:
		return "", &SyncSkip{Reason: fmt.Sprintf("%s is checked out at %s; not touching that checkout", base, where)}
	}
	return fmt.Sprintf("fast-forwarded %s by %s commit(s) to %.7s", base, n, remote), nil
}

// knownBase is the base branch when it is really known: configured, or
// origin/HEAD. (baseBranch falls back to the checked-out branch.)
func (m *Manager) knownBase(ctx context.Context) (string, bool) {
	if m.Base != "" {
		return m.Base, true
	}
	if s, err := m.git(ctx, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil && strings.HasPrefix(s, "origin/") {
		return strings.TrimPrefix(s, "origin/"), true
	}
	return "", false
}

// tracked: git tracks path in the main checkout (false when it cannot tell).
func (m *Manager) tracked(ctx context.Context, path string) bool {
	// literal: a path named "*.cfg" is that path, not a pattern matching tracked ones
	out, err := m.git(ctx, "--literal-pathspecs", "ls-files", "--", path)
	return err == nil && out != ""
}

// untrackedInTheWay returns a path the update local..remote writes that
// exists in the main checkout without being tracked there ("" = none). On
// error it returns a description, so the caller skips rather than risks it.
func (m *Manager) untrackedInTheWay(ctx context.Context, local, remote string) string {
	out, err := gitRaw(ctx, m.Root, "diff", "-z", "--name-only", "--no-renames", local, remote)
	if err != nil {
		return "(changed files unknown: " + err.Error() + ")"
	}
	var files, dirs []string
	for _, p := range strings.Split(out, "\x00") {
		if p == "" {
			continue
		}
		fi, err := os.Lstat(filepath.Join(m.Root, p))
		if err != nil {
			continue
		}
		if fi.IsDir() {
			dirs = append(dirs, p)
		} else {
			files = append(files, p)
		}
	}
	// Batch file checks into one git ls-files call per chunk instead of one
	// subprocess per changed file.
	const chunkSize = 500
	for i := 0; i < len(files); i += chunkSize {
		end := min(i+chunkSize, len(files))
		chunk := files[i:end]
		args := make([]string, 0, len(chunk)+4)
		args = append(args, "--literal-pathspecs", "ls-files", "-z", "--")
		args = append(args, chunk...)
		ls, err := gitRaw(ctx, m.Root, args...)
		if err != nil {
			return "(tracked files unknown: " + err.Error() + ")"
		}
		tracked := make(map[string]struct{}, len(chunk))
		for _, t := range strings.Split(ls, "\x00") {
			if t != "" {
				tracked[t] = struct{}{}
			}
		}
		for _, p := range chunk {
			if _, ok := tracked[p]; !ok {
				return p
			}
		}
	}
	for _, p := range dirs {
		if !m.tracked(ctx, p) {
			return p
		}
	}
	return ""
}

func samePath(a, b string) bool {
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	if err1 != nil || err2 != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return ra == rb
}

func (m *Manager) baseBranch(ctx context.Context) string {
	if m.Base != "" {
		return m.Base
	}
	if s, err := m.git(ctx, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil && s != "" {
		return strings.TrimPrefix(s, "origin/")
	}
	if s, err := m.git(ctx, "rev-parse", "--abbrev-ref", "HEAD"); err == nil && s != "" && s != "HEAD" {
		return s
	}
	return "main"
}

func (m *Manager) fetch(ctx context.Context, refs ...string) error {
	if m.hasRemote(ctx) {
		_, err := m.git(ctx, append([]string{"fetch", "--quiet", "--prune", "origin"}, refs...)...)
		return err
	}
	return nil
}

// Path is where the checkout called name goes.
func (m *Manager) Path(name string) string { return filepath.Join(m.Dir, name) }

// mirrorPrefix is where fetchHeads keeps a copy of origin's branches.
const mirrorPrefix = "refs/sup/origin/"

// fetchHeads fetches every branch of origin into refs/sup/origin/*, pruning
// the ones origin no longer has. Unlike refs/remotes/origin/*, this copy does
// not depend on remote.origin.fetch: a narrow refspec (only main, say) can
// neither leave a deleted branch behind here nor keep a branch from being
// updated. Callers that judge what origin has use this, not the tracking refs.
func (m *Manager) fetchHeads(ctx context.Context) error {
	_, err := m.git(ctx, "fetch", "--quiet", "--prune", "--no-tags", "origin", "+refs/heads/*:"+mirrorPrefix+"*")
	return err
}

func (m *Manager) refExists(ctx context.Context, ref string) bool {
	_, err := m.git(ctx, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	return err == nil
}

// existingRefs checks which of the given branch/remote refs exist and point at
// a commit, in a single git invocation. When that fails, each is checked on
// its own: a failed batch is not every ref missing.
func (m *Manager) existingRefs(ctx context.Context, refs ...string) map[string]bool {
	found := make(map[string]bool, len(refs))
	out, err := m.git(ctx, append([]string{"for-each-ref", "--format=%(objecttype)\t%(refname)"}, refs...)...)
	if err != nil {
		for _, r := range refs {
			found[r] = m.refExists(ctx, r)
		}
		return found
	}
	for _, line := range strings.Split(out, "\n") {
		if typ, name, ok := strings.Cut(line, "\t"); ok && typ == "commit" {
			found[name] = true
		}
	}
	return found
}

// checkedOut returns the worktree path where branch is checked out, if any.
func (m *Manager) checkedOut(ctx context.Context, branch string) string {
	out, err := m.git(ctx, "worktree", "list", "--porcelain")
	if err != nil {
		return ""
	}
	path := ""
	for _, l := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(l, "worktree "):
			path = strings.TrimPrefix(l, "worktree ")
		case l == "branch refs/heads/"+branch:
			return path
		}
	}
	return ""
}

// Branch creates (or reuses) a worktree on branch, starting from base if new
// ("" = the base branch). If the branch is already checked out in one of our
// worktrees (e.g. left by a worker that died), that worktree is reused so the
// replacement keeps the work. A base other than the base branch must exist
// on origin (or locally, without a remote): work never starts from a guess.
func (m *Manager) Branch(ctx context.Context, name, branch, base string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	path := filepath.Join(m.Dir, name)
	if _, err := os.Stat(path); err == nil {
		// reused only when git says it is that branch's checkout: another
		// branch there (or a failed query) is never handed out as this one
		if !m.owned(path) || !m.registered(ctx, path) {
			return "", fmt.Errorf("%s exists but is not one of the supervisor's git worktrees; not using or touching it", path)
		}
		cur, err := gitIn(ctx, path, "branch", "--show-current")
		if err != nil {
			return "", fmt.Errorf("worktree %s: cannot tell its branch (%v); not using it for %s", path, err, branch)
		}
		if cur != branch {
			on := "a detached HEAD"
			if cur != "" {
				on = "branch " + cur
			}
			return "", fmt.Errorf("worktree %s is on %s, not %s; not using or touching it", path, on, branch)
		}
		return path, nil
	}
	if p := m.checkedOut(ctx, branch); p != "" {
		if m.owned(p) {
			return p, nil
		}
		return "", fmt.Errorf("branch %s is checked out at %s (outside supervisor worktrees)", branch, p)
	}
	if err := os.MkdirAll(m.Dir, 0o755); err != nil {
		return "", err
	}
	_ = m.fetch(ctx) // best effort: a stale base is rebased later
	defBase := m.baseBranch(ctx)
	chosen := base != "" && base != defBase
	if chosen {
		_ = m.FetchBranch(ctx, base)
	}
	if base == "" {
		base = defBase
	}
	haveRef := m.existingRefs(ctx, "refs/heads/"+branch, "refs/remotes/origin/"+branch, "refs/remotes/origin/"+base, "refs/heads/"+base)
	var err error
	switch {
	case haveRef["refs/heads/"+branch]:
		_, err = m.git(ctx, "worktree", "add", path, branch)
	case haveRef["refs/remotes/origin/"+branch]:
		_, err = m.git(ctx, "worktree", "add", "--track", "-b", branch, path, "origin/"+branch)
	case haveRef["refs/remotes/origin/"+base]:
		_, err = m.git(ctx, "worktree", "add", "--no-track", "-b", branch, path, "origin/"+base)
	case chosen && (m.hasRemote(ctx) || !haveRef["refs/heads/"+base]):
		return "", fmt.Errorf("the work for %s starts from branch %s, which origin does not have", branch, base)
	default:
		_, err = m.git(ctx, "worktree", "add", "-b", branch, path, base)
	}
	if err != nil {
		return "", err
	}
	return path, nil
}

// Detached creates a detached worktree at origin's branch headRef as it is
// now (qa, research and other base checkouts). Agent names are unique, so
// a checkout already at that path is a leftover: it is retired to the attic
// (RemoveSafely: moved, nothing deleted) and made again; never reused.
func (m *Manager) Detached(ctx context.Context, name, headRef string) (string, error) {
	path := filepath.Join(m.Dir, name)
	if headRef == "" {
		return "", fmt.Errorf("detached worktree %s: no ref given", name)
	}
	want, err := m.originHead(ctx, name, headRef)
	if err != nil {
		return "", err
	}
	if err := m.retireExisting(ctx, path); err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := os.MkdirAll(m.Dir, 0o755); err != nil {
		return "", err
	}
	if _, err := m.git(ctx, "worktree", "add", "--detach", path, want); err != nil {
		return "", err
	}
	return path, nil
}

// retireExisting moves a checkout already at path (one of ours) to the attic
// so a new one can be made there. Anything else at path is left alone and
// refused.
func (m *Manager) retireExisting(ctx context.Context, path string) error {
	if _, err := os.Lstat(path); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !m.owned(path) || !m.registered(ctx, path) {
		return fmt.Errorf("%s exists but is not one of the supervisor's git worktrees; not using or touching it", path)
	}
	r, err := m.RemoveSafely(ctx, path, "", false, "")
	if err != nil {
		return fmt.Errorf("an earlier checkout at %s could not be moved out of the way: %v", path, err)
	}
	if r.Left != "" {
		return fmt.Errorf("an earlier checkout at %s is kept in place: %s", path, r.Left)
	}
	return nil
}

var opPaths = []struct{ path, op string }{
	{"rebase-merge", "a rebase"}, {"rebase-apply", "a rebase or am"}, {"MERGE_HEAD", "a merge"},
	{"CHERRY_PICK_HEAD", "a cherry-pick"}, {"REVERT_HEAD", "a revert"}, {"sequencer", "a cherry-pick or revert"},
	{"BISECT_LOG", "a bisect"},
}

// opUnderWay names a git operation left half done in the checkout at dir
// (git keeps its state in the worktree's git dir), or "".
func opUnderWay(ctx context.Context, dir string) (string, error) {
	args := make([]string, 0, 1+len(opPaths)*2)
	args = append(args, "rev-parse")
	for _, f := range opPaths {
		args = append(args, "--git-path", f.path)
	}
	out, err := gitIn(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	lines := strings.Split(out, "\n")
	if len(lines) == len(opPaths) {
		return checkOpPaths(dir, lines)
	}
	// Fallback when a path contains a newline.
	for _, f := range opPaths {
		p, err := gitIn(ctx, dir, "rev-parse", "--git-path", f.path)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		if _, err := os.Lstat(p); err == nil {
			return f.op, nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
	}
	return "", nil
}

func checkOpPaths(dir string, paths []string) (string, error) {
	for i, p := range paths {
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		if _, err := os.Lstat(p); err == nil {
			return opPaths[i].op, nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
	}
	return "", nil
}

// originHead resolves the commit of origin's branch headRef now: fetched
// first (fetchHeads), never a local branch of that name when there is an
// origin. Without an origin, the local ref. Never another ref.
func (m *Manager) originHead(ctx context.Context, name, headRef string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	remote := m.hasRemote(ctx)
	ref := headRef
	if remote {
		if err := m.fetchHeads(ctx); err != nil {
			return "", fmt.Errorf("detached worktree %s: fetching origin failed, so %s could be out of date: %v", name, headRef, err)
		}
		ref = mirrorPrefix + headRef
		if !m.refExists(ctx, ref) {
			// deleted, or the default branch was renamed: a local branch of
			// that name is an old copy, not what to judge
			return "", fmt.Errorf("detached worktree %s: origin has no branch %q (deleted or renamed?); set base_branch, or run `git remote set-head origin --auto`", name, headRef)
		}
	} else if !m.refExists(ctx, ref) {
		return "", fmt.Errorf("detached worktree %s: ref %q not found locally or on origin", name, headRef)
	}
	sha, err := m.git(ctx, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("detached worktree %s: %s: %v", name, headRef, err)
	}
	return sha, nil
}

// PRHead checks out a PR's head commit in a detached worktree and verifies it.
// Lookup order: the PR's own ref on origin (refs/pull/N/head on GitHub/Gitea,
// refs/merge-requests/N/head on GitLab: works for fork PRs), then the head
// branch on origin. If the tracker reported the head commit (sha), the
// checkout must be exactly that commit. Nothing is ever substituted: when the
// head cannot be found or does not match, PRHead fails. The commit is found
// first; only then is a leftover checkout at that path retired (as in
// Detached) and the new one made.
func (m *Manager) PRHead(ctx context.Context, name string, number int, headRef, sha string) (string, error) {
	path := filepath.Join(m.Dir, name)
	got, err := m.prCommit(ctx, number, headRef, sha)
	if err != nil {
		return "", err
	}
	if err := m.retireExisting(ctx, path); err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := os.MkdirAll(m.Dir, 0o755); err != nil {
		return "", err
	}
	if _, err := m.git(ctx, "worktree", "add", "--detach", path, got); err != nil {
		return "", err
	}
	return path, nil
}

// prCommit finds PR number's head commit (see PRHead), or fails.
func (m *Manager) prCommit(ctx context.Context, number int, headRef, sha string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if headRef == "" && sha == "" {
		return "", fmt.Errorf("PR #%d: no head branch or commit to check out", number)
	}
	// the very commit the tracker names, already here: nothing to fetch
	if fullSHA(sha) {
		if got, err := m.git(ctx, "rev-parse", "--verify", "--quiet", sha+"^{commit}"); err == nil && got == sha {
			return got, nil
		}
	}
	_ = m.fetch(ctx) // the candidates below are checked against the PR's head commit
	type cand struct{ ref, label string }
	var cands []cand
	var tried []string
	if m.hasRemote(ctx) && number > 0 {
		local := fmt.Sprintf("refs/sup/pr/%d", number)
		for _, src := range []string{fmt.Sprintf("refs/pull/%d/head", number), fmt.Sprintf("refs/merge-requests/%d/head", number)} {
			if _, err := m.git(ctx, "fetch", "--quiet", "origin", "+"+src+":"+local); err == nil {
				cands = append(cands, cand{local, "origin " + src})
				break
			}
			tried = append(tried, "origin "+src+" (not fetchable)")
		}
	}
	// A head branch on origin (or a commit already present) is only trusted
	// when the tracker's head commit verifies it: a same-named branch may be
	// stale or someone else's. Without the commit, only the PR's own ref counts.
	if headRef != "" && sha != "" {
		cands = append(cands, cand{"refs/remotes/origin/" + headRef, "origin/" + headRef})
	} else if headRef != "" {
		tried = append(tried, "origin/"+headRef+" (not trusted without the head commit)")
	}
	if sha != "" {
		cands = append(cands, cand{sha, short(sha)}) // already present locally
	}
	for _, c := range cands {
		got, err := m.git(ctx, "rev-parse", "--verify", "--quiet", c.ref+"^{commit}")
		if err != nil {
			tried = append(tried, c.label+" (missing)")
			continue
		}
		if sha != "" && !strings.HasPrefix(got, sha) {
			tried = append(tried, c.label+" (at "+short(got)+", stale)")
			continue
		}
		return got, nil
	}
	want := headRef
	if sha != "" {
		want += " @ " + short(sha)
	}
	return "", fmt.Errorf("PR #%d head (%s) is not available locally; tried %s. Not checking out anything else",
		number, strings.TrimSpace(want), strings.Join(tried, ", "))
}

// fullSHA: s is a whole commit id (SHA-1 or SHA-256), not a prefix.
func fullSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func (m *Manager) revIn(ctx context.Context, dir string) (string, error) {
	return gitIn(ctx, dir, "rev-parse", "HEAD")
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func evalDir(d string) string {
	if r, err := filepath.EvalSymlinks(d); err == nil {
		return r
	}
	return d
}

// Remove deletes a worktree we created; deleteBranch also drops the local branch.
func (m *Manager) Remove(ctx context.Context, path, branch string, deleteBranch bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.owned(path) {
		return nil // never touch a checkout outside our worktree directory
	}
	var errs []string
	if _, err := os.Stat(path); err == nil {
		// --force discards changes: only for a registered worktree of this repo
		if !m.registered(ctx, path) {
			return fmt.Errorf("%s is not a git worktree of %s; not removing it", path, m.Root)
		}
		if _, err := m.git(ctx, "worktree", "remove", "--force", path); err != nil {
			errs = append(errs, err.Error())
		}
	}
	_, _ = m.git(ctx, "worktree", "prune")
	if deleteBranch && branch != "" && m.refExists(ctx, "refs/heads/"+branch) {
		if _, err := m.git(ctx, "branch", "-D", branch); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// List returns our worktrees (direct children of Dir that git knows) as
// path -> branch ("" for a detached checkout).
func (m *Manager) List(ctx context.Context) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out, err := m.git(ctx, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	res := map[string]string{}
	path := ""
	for _, l := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(l, "worktree "):
			path = ""
			if p := strings.TrimPrefix(l, "worktree "); m.owned(p) {
				// the same form Branch/Detached return (git resolves symlinks)
				path = filepath.Join(m.Dir, filepath.Base(p))
				res[path] = ""
			}
		case strings.HasPrefix(l, "branch refs/heads/") && path != "":
			res[path] = strings.TrimPrefix(l, "branch refs/heads/")
		}
	}
	return res, nil
}

// Removal is what RemoveSafely did besides removing.
type Removal struct {
	Left   string // the checkout could not be moved and stays in place: why
	Attic  string // where the checkout went (a registered worktree there); "" when deleted at once
	Kept   string // what in it makes PurgeAttic keep it until someone looks: why
	Branch string // the branch was kept although asked to delete it: why
}

// RemoveSafely takes a worktree of ours out of the way without deleting
// anything: `git worktree move` puts the whole checkout into the attic,
// where git still knows it (index, rebase or merge state, its commits, all
// as they were), and HEAD is detached there so the branch is free. One
// purgeGate passes (nothing in it but ignored files: build output, caches,
// none of it work) is deleted right there; the rest stays in the attic
// until PurgeAttic finds it passes, or someone removes it.
//   - git refuses to move a locked checkout, or one with initialized
//     submodules: it stays in place (Left);
//   - Kept says what the moved checkout holds (purgeGate), for the
//     coordinator to look at;
//   - with delBranch, the branch goes only when its tip is saved elsewhere
//     (the merged PR head mergedSHA or behind it, another local ref, or a
//     branch origin has right now; see commitSaved) and no checkout has it.
//     mergedSHA is recorded with the moved checkout for PurgeAttic.
func (m *Manager) RemoveSafely(ctx context.Context, path, branch string, delBranch bool, mergedSHA string) (Removal, error) {
	var r Removal
	if !m.owned(path) {
		return r, nil
	}
	// a removal by an older version, interrupted after its move into the
	// attic, left the checkout there unchecked: back in place first
	if _, err := os.Stat(path); os.IsNotExist(err) {
		if stage := m.staged(path); stage != "" {
			if err := os.Rename(stage, path); err != nil {
				return r, fmt.Errorf("an interrupted removal left %s at %s, and it could not be moved back: %v", path, stage, err)
			}
			if !m.registered(ctx, path) {
				r.Left = "an interrupted removal left it, and git no longer knows it as a worktree; its files were moved back in place"
				return r, nil
			}
		}
	}
	branchRef := "refs/heads/" + branch
	hasBranch := branch != "" && m.refExists(ctx, branchRef)
	freeBranch := true
	if _, err := os.Stat(path); err == nil {
		if !m.registered(ctx, path) {
			return r, fmt.Errorf("%s is not a git worktree of %s; not removing it", path, m.Root)
		}
		if afterRemoveChecks != nil {
			afterRemoveChecks(path)
		}
		dst, err := m.retire(ctx, path, mergedSHA)
		if err != nil {
			var refused *moveRefused
			if errors.As(err, &refused) {
				r.Left = refused.why
				return r, nil
			}
			return r, err
		}
		r.Attic = dst
		// the branch is free only once no checkout has it: detached there
		if _, err := gitIn(ctx, dst, "checkout", "--quiet", "--detach"); err != nil {
			freeBranch = false
			if hasBranch && delBranch {
				r.Branch = fmt.Sprintf("its checkout (moved to %s) could not be detached from it (%v)", dst, err)
			}
		}
		why, err := m.purgeGate(ctx, dst, mergedSHA)
		if err == nil {
			r.Kept = why
		}
		if err == nil && why == "" {
			m.mu.Lock()
			_, rerr := m.git(ctx, "worktree", "remove", dst)
			m.mu.Unlock()
			if rerr == nil {
				r.Attic = ""
			}
		}
	}
	if hasBranch && delBranch && freeBranch {
		if p := m.checkedOut(ctx, branch); p != "" {
			r.Branch = "it is checked out at " + p
		} else {
			tip, err := m.git(ctx, "rev-parse", branchRef)
			if err != nil {
				return r, err
			}
			saved, err := m.commitSaved(ctx, tip, mergedSHA, branchRef)
			if err != nil {
				return r, fmt.Errorf("branch %s: %v (retried; the checkout is in the attic already)", branch, err)
			}
			if !saved {
				r.Branch = fmt.Sprintf("its commit %s is not merged, on another branch, or on the remote", short(tip))
			} else if _, err := m.git(ctx, "update-ref", "-d", branchRef, tip); err != nil {
				// only while it is still at the tip that was checked
				r.Branch = fmt.Sprintf("it moved since it was checked (%v)", err)
			}
		}
	}
	m.mu.Lock()
	_, _ = m.git(ctx, "worktree", "prune")
	m.mu.Unlock()
	return r, nil
}

// afterRemoveChecks runs right before RemoveSafely moves a checkout (tests:
// a change made at the last moment).
var afterRemoveChecks func(path string)

// moveRefused: git would not move the checkout (locked, submodules).
type moveRefused struct{ why string }

func (e *moveRefused) Error() string { return e.why }

// retireMeta is the file, in a retired checkout's git dir, that records what
// PurgeAttic needs: the merged PR head that saves its commit, if any.
const retireMeta = "sup-retired"

// retire moves the checkout at path into the attic (git worktree move) and
// records mergedSHA with it; it returns where it went.
func (m *Manager) retire(ctx context.Context, path, mergedSHA string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	attic := m.atticDir()
	if err := os.MkdirAll(attic, 0o755); err != nil {
		return "", err
	}
	base := filepath.Base(path) + "-" + time.Now().Format(stampLayout)
	dst := filepath.Join(attic, base)
	for i := 2; ; i++ {
		if _, err := os.Lstat(dst); os.IsNotExist(err) {
			break
		}
		dst = filepath.Join(attic, fmt.Sprintf("%s.%d", base, i))
	}
	if _, err := m.git(ctx, "worktree", "move", path, dst); err != nil {
		msg := err.Error()
		switch {
		case strings.Contains(msg, "locked"):
			why := "it is locked (`git worktree lock`"
			if gd, err := gitIn(ctx, path, "rev-parse", "--absolute-git-dir"); err == nil {
				if b, err := os.ReadFile(filepath.Join(gd, "locked")); err == nil && strings.TrimSpace(string(b)) != "" {
					why += ": " + strings.TrimSpace(string(b))
				}
			}
			return "", &moveRefused{why + "); unlock it to let it go"}
		case strings.Contains(msg, "submodule"):
			return "", &moveRefused{"it has initialized submodules, which git cannot move; remove it by hand when it is not needed"}
		}
		return "", fmt.Errorf("move %s to the attic: %v", path, err)
	}
	if gd, err := gitIn(ctx, dst, "rev-parse", "--absolute-git-dir"); err == nil {
		_ = os.WriteFile(filepath.Join(gd, retireMeta), []byte("merged "+mergedSHA+"\n"), 0o644)
	}
	return dst, nil
}

func (m *Manager) atticDir() string { return filepath.Join(filepath.Dir(m.Dir), "attic") }

// purgeGate says why the retired checkout at dir must be kept ("" when it
// may go). It refuses on anything out of the ordinary instead of judging
// it: a lock; any changed, deleted or untracked file (asked with explicit
// flags, whatever the config says); any file the index marks
// assume-unchanged or skip-worktree; an initialized submodule; a git
// operation under way; a per-worktree ref; a checked-out commit not saved
// elsewhere (commitSaved, with the recorded merged PR head). Ignored files
// do not keep it.
func (m *Manager) purgeGate(ctx context.Context, dir, mergedSHA string) (string, error) {
	var (
		gd      string
		opLine  []string
		rpErr   error
		ls      string
		lsErr   error
		st      string
		stErr   error
		refs    string
		refsErr error
		head    string
		headErr error
		wg      sync.WaitGroup
	)
	wg.Add(5)
	go func() {
		defer wg.Done()
		args := make([]string, 0, 2+len(opPaths)*2)
		args = append(args, "rev-parse", "--absolute-git-dir")
		for _, f := range opPaths {
			args = append(args, "--git-path", f.path)
		}
		out, err := gitIn(ctx, dir, args...)
		if err != nil {
			rpErr = err
			return
		}
		lines := strings.Split(out, "\n")
		if len(lines) == 1+len(opPaths) {
			gd = lines[0]
			opLine = lines[1:]
			return
		}
		gd, rpErr = gitIn(ctx, dir, "rev-parse", "--absolute-git-dir")
	}()
	go func() {
		defer wg.Done()
		ls, lsErr = gitRaw(ctx, dir, "ls-files", "-v", "-s", "-z")
	}()
	go func() {
		defer wg.Done()
		st, stErr = gitIn(ctx, dir, "--no-optional-locks", "-c", "core.fsmonitor=false", "status", "--porcelain", "--untracked-files=all", "--ignored=no", "--ignore-submodules=none")
	}()
	go func() {
		defer wg.Done()
		refs, refsErr = gitIn(ctx, dir, "for-each-ref", "--format=%(refname)", "refs/worktree", "refs/bisect")
	}()
	go func() {
		defer wg.Done()
		head, headErr = gitIn(ctx, dir, "rev-parse", "HEAD")
	}()
	wg.Wait()

	if rpErr != nil {
		return "", rpErr
	}
	if _, err := os.Stat(filepath.Join(gd, "locked")); err == nil {
		return "it is locked (`git worktree lock`)", nil
	}
	if lsErr != nil {
		return "", lsErr
	}
	for _, e := range strings.Split(ls, "\x00") {
		if len(e) < 3 || e[1] != ' ' {
			continue
		}
		if t := e[0]; t == 'S' || (t >= 'a' && t <= 'z') {
			return "the index marks files assume-unchanged or skip-worktree (" + filepath.Base(e[strings.LastIndex(e, "\t")+1:]) + "…)", nil
		}
		if meta, sub, ok := strings.Cut(e[2:], "\t"); ok && strings.HasPrefix(meta, "160000 ") {
			if _, err := os.Lstat(filepath.Join(dir, sub, ".git")); err == nil {
				return "it has an initialized submodule (" + sub + ")", nil
			}
		}
	}
	if stErr != nil {
		return "", stErr
	}
	if st != "" {
		fs := strings.Split(st, "\n")
		if len(fs) > 3 {
			fs = append(fs[:3], "…")
		}
		return "it has uncommitted changes or untracked files (" + strings.Join(fs, "; ") + ")", nil
	}
	var op string
	var opErr error
	if len(opLine) == len(opPaths) {
		op, opErr = checkOpPaths(dir, opLine)
	} else {
		op, opErr = opUnderWay(ctx, dir)
	}
	if opErr != nil {
		return "", opErr
	}
	if op != "" {
		return op + " is under way in it", nil
	}
	if refsErr != nil {
		return "", refsErr
	}
	if refs != "" {
		return "it has refs of its own (" + strings.Split(refs, "\n")[0] + ")", nil
	}
	if headErr != nil {
		return "", headErr
	}
	saved, err := m.commitSaved(ctx, head, mergedSHA, "")
	if err != nil {
		return "", err
	}
	if !saved {
		return fmt.Sprintf("its checked-out commit %s is on no branch, tag or remote ref", short(head)), nil
	}
	return "", nil
}

// A checkout being removed sits in the attic as .removing-<name>-<stamp>
// until it has been checked again.
const (
	stagePrefix = ".removing-"
	stampLayout = "20060102-150405"
)

// staged finds where an interrupted removal left the checkout of path (the
// latest one), or "".
func (m *Manager) staged(path string) string {
	attic := filepath.Join(filepath.Dir(m.Dir), "attic")
	ents, err := os.ReadDir(attic)
	if err != nil {
		return ""
	}
	pre := stagePrefix + filepath.Base(path) + "-"
	best := ""
	for _, ent := range ents {
		n := ent.Name()
		if !ent.IsDir() || !strings.HasPrefix(n, pre) || len(n) != len(pre)+len(stampLayout) {
			continue // tm-dev-1 must not take tm-dev-10's
		}
		if _, err := time.Parse(stampLayout, n[len(pre):]); err == nil && n > best {
			best = n
		}
	}
	if best == "" {
		return ""
	}
	return filepath.Join(attic, best)
}

// commitSaved: sha survives without the ref except. It is the merged PR head
// (or behind it), or another local branch or tag holds it, or origin does: a
// branch of origin right now (fetchHeads' pruned copy; neither the tracking
// refs, which remote.origin.fetch may leave stale, nor other remotes count),
// or a ref origin lists right now (pull request refs included). An error means it could not be told: origin is
// unreachable and nothing local holds the commit.
func (m *Manager) commitSaved(ctx context.Context, sha, mergedSHA, except string) (bool, error) {
	if mergedSHA != "" && (sha == mergedSHA || m.isAncestor(ctx, sha, mergedSHA)) {
		return true, nil
	}
	held := func(refs ...string) bool {
		out, err := m.git(ctx, append([]string{"for-each-ref", "--contains", sha, "--format=%(refname)"}, refs...)...)
		if err != nil {
			return false
		}
		for _, ref := range strings.Split(out, "\n") {
			if ref = strings.TrimSpace(ref); ref != "" && ref != except && !strings.HasSuffix(ref, "/HEAD") {
				return true
			}
		}
		return false
	}
	if held("refs/heads", "refs/tags") {
		return true, nil
	}
	if !m.hasRemote(ctx) {
		return false, nil
	}
	// origin's branches as they are now (refs/sup/origin/*, pruned): neither
	// another remote's refs nor tracking refs outside remote.origin.fetch,
	// which a prune never refreshes, count
	ferr := m.fetchHeads(ctx)
	if ferr == nil && held(strings.TrimSuffix(mirrorPrefix, "/")) {
		return true, nil
	}
	out, lerr := m.git(ctx, "ls-remote", "origin")
	if lerr == nil {
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, sha) {
				return true, nil
			}
		}
		if ferr == nil {
			return false, nil
		}
	}
	if ferr != nil && lerr != nil {
		return false, fmt.Errorf("cannot reach origin to check where %s is (%v)", short(sha), ferr)
	}
	return false, nil
}

// PurgeAttic deletes what in the attic may go now. A retired checkout (a
// worktree git knows there) goes only through purgeGate and a plain `git
// worktree remove`, which refuses changes too; one the gate keeps is
// returned in kept (path -> why) and stays until someone removes it. An
// older version's attic copy (ignored files only, no .git, not a worktree
// git lists) goes at once; an interrupted removal (.removing-*) is left to
// RemoveSafely. When git cannot list its worktrees, nothing can be told
// apart: nothing is deleted.
func (m *Manager) PurgeAttic(ctx context.Context) (gone []string, kept map[string]string, err error) {
	attic := m.atticDir()
	ents, err := os.ReadDir(attic)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	listed, err := m.worktreePaths(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot list worktrees, nothing deleted: %v", err)
	}
	kept = map[string]string{}
	for _, ent := range ents {
		name := ent.Name()
		if strings.HasPrefix(name, stagePrefix) || !ent.IsDir() {
			continue
		}
		p := filepath.Join(attic, name)
		_, gerr := os.Lstat(filepath.Join(p, ".git"))
		switch {
		case listed[evalDir(p)] && gerr == nil:
			switch why, err := m.purgeRetired(ctx, p); {
			case err != nil: // cannot be told now: next time
			case why != "":
				kept[p] = why
			default:
				gone = append(gone, p)
			}
		case listed[evalDir(p)]:
			kept[p] = "git lists it as a worktree, but its .git cannot be read"
		case !os.IsNotExist(gerr):
			kept[p] = "it has a .git, but git does not list it as a worktree"
		default: // an older version's copy: ignored files only
			if err := os.RemoveAll(p); err != nil {
				return gone, kept, err
			}
			gone = append(gone, p)
		}
	}
	return gone, kept, nil
}

// purgeRetired removes the retired checkout at p when purgeGate lets it go;
// why says what keeps it, err that it cannot be told now.
func (m *Manager) purgeRetired(ctx context.Context, p string) (why string, err error) {
	merged := ""
	if gd, err := gitIn(ctx, p, "rev-parse", "--absolute-git-dir"); err == nil {
		if b, err := os.ReadFile(filepath.Join(gd, retireMeta)); err == nil {
			merged = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(b)), "merged"))
		}
	}
	if why, err := m.purgeGate(ctx, p, merged); err != nil || why != "" {
		return why, err
	}
	m.mu.Lock()
	_, rerr := m.git(ctx, "worktree", "remove", p)
	m.mu.Unlock()
	if rerr != nil {
		return "git would not remove it: " + rerr.Error(), nil
	}
	return "", nil
}

func (m *Manager) isAncestor(ctx context.Context, a, b string) bool {
	_, err := m.git(ctx, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

// DeleteRemoteBranch deletes branch on origin, but only while it still points
// at sha (something pushed after the merge keeps it). Already gone is fine.
func (m *Manager) DeleteRemoteBranch(ctx context.Context, branch, sha string) error {
	if branch == "" || sha == "" {
		return fmt.Errorf("delete remote branch: branch and commit needed")
	}
	out, err := m.git(ctx, "ls-remote", "origin", "refs/heads/"+branch)
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) == "" {
		return nil // already gone (deleted by the merge)
	}
	_, err = m.git(ctx, "push", "--quiet", "--force-with-lease=refs/heads/"+branch+":"+sha, "origin", "--delete", "refs/heads/"+branch)
	return err
}

// Head is the commit the checkout at path is on.
func (m *Manager) Head(ctx context.Context, path string) (string, error) {
	return gitIn(ctx, path, "rev-parse", "HEAD")
}

// hunkRe is a unified diff hunk header; group 1 and 2 are the new side's
// start and length (length 1 when omitted).
var hunkRe = regexp.MustCompile(`(?m)^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

// ChangedLines lists the line ranges of path, as of to, that differ from
// from: what a re-review covers. It fails when from is not an ancestor of to
// (rewritten history) or either commit is missing, so callers can skip.
// A pure deletion counts the lines on both sides of it. Only path is diffed
// (no rename pairing), so a renamed file reads as new: every line changed.
func (m *Manager) ChangedLines(ctx context.Context, from, to, path string) ([][2]int, error) {
	if !m.isAncestor(ctx, from, to) {
		return nil, fmt.Errorf("%s is not an ancestor of %s (or a commit is missing)", from, to)
	}
	out, err := gitRaw(ctx, m.Root, "--literal-pathspecs", "-c", "core.quotePath=false", "diff", "--no-color", "--no-ext-diff", "--no-renames", "-U0", from, to, "--", path)
	if err != nil {
		return nil, err
	}
	var rs [][2]int
	for _, h := range hunkRe.FindAllStringSubmatch(out, -1) {
		start, _ := strconv.Atoi(h[1])
		n := 1
		if h[2] != "" {
			n, _ = strconv.Atoi(h[2])
		}
		if n == 0 { // deletion after line start
			rs = append(rs, [2]int{start, start + 1})
			continue
		}
		rs = append(rs, [2]int{start, start + n - 1})
	}
	return rs, nil
}
