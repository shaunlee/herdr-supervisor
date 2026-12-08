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
	Root, Dir, Base string
	mu              sync.Mutex
}

const (
	gitTimeout   = time.Minute
	fetchTimeout = 3 * time.Minute
	mirrorPrefix = "refs/sup/origin/"
	retireMeta   = "sup-retired"
	stagePrefix  = ".removing-"
	stampLayout  = "20060102-150405"
)

func (m *Manager) git(ctx context.Context, args ...string) (string, error) {
	return gitIn(ctx, m.Root, args...)
}
func gitIn(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := gitRaw(ctx, dir, args...)
	return strings.TrimSpace(out), err
}
func gitRaw(ctx context.Context, dir string, args ...string) (string, error) {
	out, _, err := gitCode(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	return out, nil
}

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
	cmd.Dir, cmd.Env, cmd.WaitDelay = dir, append(os.Environ(), "GIT_TERMINAL_PROMPT=0"), 5*time.Second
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
func (m *Manager) refExists(ctx context.Context, ref string) bool {
	_, err := m.git(ctx, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	return err == nil
}
func (m *Manager) isAncestor(ctx context.Context, a, b string) bool {
	_, err := m.git(ctx, "merge-base", "--is-ancestor", a, b)
	return err == nil
}
func (m *Manager) Path(name string) string { return filepath.Join(m.Dir, name) }
func (m *Manager) atticDir() string        { return filepath.Join(filepath.Dir(m.Dir), "attic") }
func (m *Manager) Head(ctx context.Context, path string) (string, error) {
	return gitIn(ctx, path, "rev-parse", "HEAD")
}
func (m *Manager) MergeBase(ctx context.Context, a, b string) (string, error) {
	return m.git(ctx, "merge-base", a, b)
}
func (m *Manager) PRCommit(ctx context.Context, number int, headRef, sha string) (string, error) {
	return m.prCommit(ctx, number, headRef, sha)
}

func (m *Manager) owned(path string) bool {
	if path == "" || m.Dir == "" {
		return false
	}
	clean := filepath.Clean(path)
	if n := filepath.Base(clean); n == "." || n == ".." || n == string(filepath.Separator) {
		return false
	}
	return evalDir(filepath.Dir(clean)) == evalDir(filepath.Clean(m.Dir))
}

type wtEntry struct{ path, branch string }

func (m *Manager) worktrees(ctx context.Context) ([]wtEntry, error) {
	out, err := m.git(ctx, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var res []wtEntry
	for _, l := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(l, "worktree "); ok {
			res = append(res, wtEntry{path: p})
		} else if b, ok := strings.CutPrefix(l, "branch refs/heads/"); ok && len(res) > 0 {
			res[len(res)-1].branch = b
		}
	}
	return res, nil
}

func (m *Manager) worktreePaths(ctx context.Context) (map[string]bool, error) {
	ws, err := m.worktrees(ctx)
	if err != nil {
		return nil, err
	}
	ps := make(map[string]bool, len(ws))
	for _, w := range ws {
		ps[evalDir(w.path)] = true
	}
	return ps, nil
}

func (m *Manager) registered(ctx context.Context, path string) bool {
	ps, err := m.worktreePaths(ctx)
	return err == nil && ps[evalDir(path)]
}

func (m *Manager) checkedOut(ctx context.Context, branch string) string {
	ws, _ := m.worktrees(ctx)
	for _, w := range ws {
		if w.branch == branch {
			return w.path
		}
	}
	return ""
}

func (m *Manager) List(ctx context.Context) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ws, err := m.worktrees(ctx)
	if err != nil {
		return nil, err
	}
	res := map[string]string{}
	for _, w := range ws {
		if m.owned(w.path) {
			res[filepath.Join(m.Dir, filepath.Base(w.path))] = w.branch
		}
	}
	return res, nil
}

func (m *Manager) HasCommit(ctx context.Context, path, sha string) (bool, error) {
	if _, err := gitIn(ctx, path, "merge-base", "--is-ancestor", sha, "HEAD"); err != nil {
		if strings.Contains(err.Error(), "exit status 1") {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (m *Manager) BaseBranch() string { return m.baseBranch(context.Background()) }
func (m *Manager) BaseRef() string    { return m.BaseRefOf("") }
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

func (m *Manager) knownBase(ctx context.Context) (string, bool) {
	if m.Base != "" {
		return m.Base, true
	}
	if s, err := m.git(ctx, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil && strings.HasPrefix(s, "origin/") {
		return strings.TrimPrefix(s, "origin/"), true
	}
	return "", false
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
	if !m.hasRemote(ctx) {
		return nil
	}
	_, err := m.git(ctx, append([]string{"fetch", "--quiet", "--prune", "origin"}, refs...)...)
	return err
}

func (m *Manager) FetchBranch(ctx context.Context, branch string) error {
	if !m.hasRemote(ctx) {
		return nil
	}
	_, err := m.git(ctx, "fetch", "--quiet", "--no-tags", "origin", "+refs/heads/"+branch+":refs/remotes/origin/"+branch)
	return err
}

func (m *Manager) fetchHeads(ctx context.Context) error {
	_, err := m.git(ctx, "fetch", "--quiet", "--prune", "--no-tags", "origin", "+refs/heads/*:"+mirrorPrefix+"*")
	return err
}

type SyncSkip struct {
	Reason     string
	NeedsHuman bool
}

func (s *SyncSkip) Error() string       { return s.Reason }
func (s *SyncSkip) NeedsHumanFix() bool { return s.NeedsHuman }

func (m *Manager) SyncBase(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.hasRemote(ctx) {
		return "", nil
	}
	base, ok := m.knownBase(ctx)
	if !ok {
		return "", &SyncSkip{Reason: "the base branch is unknown (no base_branch in the config and no origin/HEAD); set base_branch or run `git remote set-head origin --auto`"}
	}
	if _, err := m.git(ctx, "fetch", "--quiet", "origin", base); err != nil {
		return "", fmt.Errorf("fetch origin %s: %w", base, err)
	}
	local, err := m.git(ctx, "rev-parse", "--verify", "--quiet", "refs/heads/"+base)
	if err != nil || local == "" {
		return "", nil
	}
	remote, err := m.git(ctx, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+base)
	if err != nil || remote == "" || remote == local {
		return "", nil
	}
	if !m.isAncestor(ctx, local, remote) {
		if m.isAncestor(ctx, remote, local) {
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

func (m *Manager) tracked(ctx context.Context, path string) bool {
	out, err := m.git(ctx, "--literal-pathspecs", "ls-files", "--", path)
	return err == nil && out != ""
}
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
	const chunkSize = 500
	for i := 0; i < len(files); i += chunkSize {
		chunk := files[i:min(i+chunkSize, len(files))]
		args := append(make([]string, 0, len(chunk)+4), "--literal-pathspecs", "ls-files", "-z", "--")
		ls, err := gitRaw(ctx, m.Root, append(args, chunk...)...)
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
func (m *Manager) Branch(ctx context.Context, name, branch, base string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	path := m.Path(name)
	if _, err := os.Stat(path); err == nil {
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
	_ = m.fetch(ctx)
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

func (m *Manager) detachAt(ctx context.Context, path, commit string) (string, error) {
	if err := m.retireExisting(ctx, path); err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := os.MkdirAll(m.Dir, 0o755); err != nil {
		return "", err
	}
	if _, err := m.git(ctx, "worktree", "add", "--detach", path, commit); err != nil {
		return "", err
	}
	return path, nil
}

func (m *Manager) Detached(ctx context.Context, name, headRef string) (string, error) {
	if headRef == "" {
		return "", fmt.Errorf("detached worktree %s: no ref given", name)
	}
	want, err := m.originHead(ctx, name, headRef)
	if err != nil {
		return "", err
	}
	return m.detachAt(ctx, m.Path(name), want)
}

func (m *Manager) PRHead(ctx context.Context, name string, number int, headRef, sha string) (string, error) {
	got, err := m.prCommit(ctx, number, headRef, sha)
	if err != nil {
		return "", err
	}
	return m.detachAt(ctx, m.Path(name), got)
}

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

func opUnderWay(ctx context.Context, dir string) (string, error) {
	args := make([]string, 0, 1+2*len(opPaths))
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
	lines = make([]string, len(opPaths))
	for i, f := range opPaths {
		if lines[i], err = gitIn(ctx, dir, "rev-parse", "--git-path", f.path); err != nil {
			return "", err
		}
	}
	return checkOpPaths(dir, lines)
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
func (m *Manager) originHead(ctx context.Context, name, headRef string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ref := headRef
	if m.hasRemote(ctx) {
		if err := m.fetchHeads(ctx); err != nil {
			return "", fmt.Errorf("detached worktree %s: fetching origin failed, so %s could be out of date: %v", name, headRef, err)
		}
		ref = mirrorPrefix + headRef
		if !m.refExists(ctx, ref) {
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

func (m *Manager) prCommit(ctx context.Context, number int, headRef, sha string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if headRef == "" && sha == "" {
		return "", fmt.Errorf("PR #%d: no head branch or commit to check out", number)
	}
	if fullSHA(sha) {
		if got, err := m.git(ctx, "rev-parse", "--verify", "--quiet", sha+"^{commit}"); err == nil && got == sha {
			return got, nil
		}
	}
	_ = m.fetch(ctx)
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
	if headRef != "" && sha != "" {
		cands = append(cands, cand{"refs/remotes/origin/" + headRef, "origin/" + headRef})
	} else if headRef != "" {
		tried = append(tried, "origin/"+headRef+" (not trusted without the head commit)")
	}
	if sha != "" {
		cands = append(cands, cand{sha, short(sha)})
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
	return "", fmt.Errorf("PR #%d head (%s) is not available locally; tried %s. Not checking out anything else", number, strings.TrimSpace(want), strings.Join(tried, ", "))
}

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

func short(s string) string { return s[:min(len(s), 12)] }
func evalDir(d string) string {
	if r, err := filepath.EvalSymlinks(d); err == nil {
		return r
	}
	return d
}
func samePath(a, b string) bool {
	ra, e1 := filepath.EvalSymlinks(a)
	rb, e2 := filepath.EvalSymlinks(b)
	if e1 != nil || e2 != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return ra == rb
}

func (m *Manager) Remove(ctx context.Context, path, branch string, deleteBranch bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.owned(path) {
		return nil
	}
	var errs []string
	if _, err := os.Stat(path); err == nil {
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

type Removal struct{ Left, Attic, Kept, Branch string }

var afterRemoveChecks func(path string)

type moveRefused struct{ why string }

func (e *moveRefused) Error() string { return e.why }

// RemoveSafely moves a checkout to the attic and detaches HEAD; deletes only
// when purgeGate passes fresh right now.
func (m *Manager) RemoveSafely(ctx context.Context, path, branch string, delBranch bool, mergedSHA string) (Removal, error) {
	var r Removal
	if !m.owned(path) {
		return r, nil
	}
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
	hasBranch, freeBranch := branch != "" && m.refExists(ctx, branchRef), true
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
		if _, err := gitIn(ctx, dst, "checkout", "--quiet", "--detach"); err != nil {
			freeBranch = false
			if hasBranch && delBranch {
				r.Branch = fmt.Sprintf("its checkout (moved to %s) could not be detached from it (%v)", dst, err)
			}
		}
		if why, err := m.purgeGate(ctx, dst, mergedSHA); err == nil {
			r.Kept = why
			if why == "" {
				m.mu.Lock()
				_, rerr := m.git(ctx, "worktree", "remove", dst)
				m.mu.Unlock()
				if rerr == nil {
					r.Attic = ""
				}
			}
		}
	}
	if hasBranch && delBranch && freeBranch {
		if p := m.checkedOut(ctx, branch); p != "" {
			r.Branch = "it is checked out at " + p
		} else if tip, err := m.git(ctx, "rev-parse", branchRef); err != nil {
			return r, err
		} else if saved, err := m.commitSaved(ctx, tip, mergedSHA, branchRef); err != nil {
			return r, fmt.Errorf("branch %s: %v (retried; the checkout is in the attic already)", branch, err)
		} else if !saved {
			r.Branch = fmt.Sprintf("its commit %s is not merged, on another branch, or on the remote", short(tip))
		} else if _, err := m.git(ctx, "update-ref", "-d", branchRef, tip); err != nil {
			r.Branch = fmt.Sprintf("it moved since it was checked (%v)", err)
		}
	}
	m.mu.Lock()
	_, _ = m.git(ctx, "worktree", "prune")
	m.mu.Unlock()
	return r, nil
}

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

// purgeGate refuses deletion on any unusual state (freshly re-evaluated every time).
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
	if saved, err := m.commitSaved(ctx, head, mergedSHA, ""); err != nil {
		return "", err
	} else if !saved {
		return fmt.Sprintf("its checked-out commit %s is on no branch, tag or remote ref", short(head)), nil
	}
	return "", nil
}

func (m *Manager) staged(path string) string {
	attic := m.atticDir()
	ents, err := os.ReadDir(attic)
	if err != nil {
		return ""
	}
	pre, best := stagePrefix+filepath.Base(path)+"-", ""
	for _, ent := range ents {
		n := ent.Name()
		if ent.IsDir() && strings.HasPrefix(n, pre) && len(n) == len(pre)+len(stampLayout) {
			if _, err := time.Parse(stampLayout, n[len(pre):]); err == nil && n > best {
				best = n
			}
		}
	}
	if best == "" {
		return ""
	}
	return filepath.Join(attic, best)
}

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
		if strings.HasPrefix(ent.Name(), stagePrefix) || !ent.IsDir() {
			continue
		}
		p := filepath.Join(attic, ent.Name())
		_, gerr := os.Lstat(filepath.Join(p, ".git"))
		switch {
		case listed[evalDir(p)] && gerr == nil:
			merged := ""
			if gd, err := gitIn(ctx, p, "rev-parse", "--absolute-git-dir"); err == nil {
				if b, err := os.ReadFile(filepath.Join(gd, retireMeta)); err == nil {
					merged = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(b)), "merged"))
				}
			}
			why, err := m.purgeGate(ctx, p, merged)
			if err != nil {
				continue
			}
			if why == "" {
				m.mu.Lock()
				_, rerr := m.git(ctx, "worktree", "remove", p)
				m.mu.Unlock()
				if rerr != nil {
					why = "git would not remove it: " + rerr.Error()
				}
			}
			if why != "" {
				kept[p] = why
			} else {
				gone = append(gone, p)
			}
		case listed[evalDir(p)]:
			kept[p] = "git lists it as a worktree, but its .git cannot be read"
		case !os.IsNotExist(gerr):
			kept[p] = "it has a .git, but git does not list it as a worktree"
		default:
			if err := os.RemoveAll(p); err != nil {
				return gone, kept, err
			}
			gone = append(gone, p)
		}
	}
	return gone, kept, nil
}

func (m *Manager) DeleteRemoteBranch(ctx context.Context, branch, sha string) error {
	if branch == "" || sha == "" {
		return fmt.Errorf("delete remote branch: branch and commit needed")
	}
	out, err := m.git(ctx, "ls-remote", "origin", "refs/heads/"+branch)
	if err != nil || strings.TrimSpace(out) == "" {
		return err
	}
	_, err = m.git(ctx, "push", "--quiet", "--force-with-lease=refs/heads/"+branch+":"+sha, "origin", "--delete", "refs/heads/"+branch)
	return err
}

var hunkRe = regexp.MustCompile(`(?m)^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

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
		if n == 0 {
			rs = append(rs, [2]int{start, start + 1})
		} else {
			rs = append(rs, [2]int{start, start + n - 1})
		}
	}
	return rs, nil
}

func (m *Manager) Conflicts(ctx context.Context, base, head string) (baseSHA string, files []string, err error) {
	baseSHA, err = m.git(ctx, "rev-parse", "--verify", "--quiet", base+"^{commit}")
	if err != nil {
		return "", nil, fmt.Errorf("%s: no such commit", base)
	}
	out, code, err := gitCode(ctx, m.Root, "merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", baseSHA, head)
	if code == 0 && err == nil {
		return baseSHA, nil, nil
	}
	if code != 1 {
		return "", nil, err
	}
	seen := map[string]bool{}
	for _, f := range strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")[1:] {
		if f != "" && !seen[f] {
			seen[f], files = true, append(files, f)
		}
	}
	if len(files) == 0 {
		return "", nil, fmt.Errorf("git merge-tree reported a conflict but named no file: %v", err)
	}
	return baseSHA, files, nil
}

func (m *Manager) FetchBase(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	base := m.baseBranch(ctx)
	if !m.hasRemote(ctx) {
		return m.git(ctx, "rev-parse", "--verify", "--quiet", "refs/heads/"+base+"^{commit}")
	}
	if _, err := m.git(ctx, "fetch", "--quiet", "origin", base); err != nil {
		return "", fmt.Errorf("fetch origin %s: %w", base, err)
	}
	return m.git(ctx, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+base+"^{commit}")
}

func (m *Manager) EnableRerere(ctx context.Context) (bool, error) {
	if _, err := m.git(ctx, "config", "--get", "rerere.enabled"); err == nil {
		return false, nil
	}
	_, err := m.git(ctx, "config", "--local", "rerere.enabled", "true")
	return err == nil, err
}
