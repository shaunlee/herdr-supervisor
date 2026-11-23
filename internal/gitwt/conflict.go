package gitwt

import (
	"context"
	"fmt"
	"strings"
)

// Conflicts merges head into base in memory (git merge-tree, no checkout
// touched) and lists the files that conflict; none means it merges cleanly.
// baseSHA is the commit base named. An error means it cannot be told: a
// commit is missing, the histories are unrelated, or git predates 2.38.
func (m *Manager) Conflicts(ctx context.Context, base, head string) (baseSHA string, files []string, err error) {
	baseSHA, err = m.git(ctx, "rev-parse", "--verify", "--quiet", base+"^{commit}")
	if err != nil {
		return "", nil, fmt.Errorf("%s: no such commit", base)
	}
	out, code, err := gitCode(ctx, m.Root, "merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", baseSHA, head)
	switch {
	case code == 0 && err == nil:
		return baseSHA, nil, nil
	case code != 1:
		return "", nil, err
	}
	// -z: the merged tree, then each conflicted path, NUL-terminated
	parts := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	seen := map[string]bool{}
	for _, f := range parts[1:] {
		if f != "" && !seen[f] {
			seen[f] = true
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return "", nil, fmt.Errorf("git merge-tree reported a conflict but named no file: %v", err)
	}
	return baseSHA, files, nil
}

// FetchBase brings origin's base branch up to date and returns its commit
// (the local base branch's when there is no remote).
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

// PRCommit makes PR number's head commit present here and returns it,
// verified as PRHead does, without checking anything out.
func (m *Manager) PRCommit(ctx context.Context, number int, headRef, sha string) (string, error) {
	return m.prCommit(ctx, number, headRef, sha)
}

// MergeBase is the best common ancestor of a and b.
func (m *Manager) MergeBase(ctx context.Context, a, b string) (string, error) {
	return m.git(ctx, "merge-base", a, b)
}

// EnableRerere turns on git's reuse of recorded conflict resolutions for
// the repository and all its worktrees, unless rerere.enabled is set in any
// scope already (an explicit false is kept). on: it was turned on now.
func (m *Manager) EnableRerere(ctx context.Context) (on bool, err error) {
	if _, err := m.git(ctx, "config", "--get", "rerere.enabled"); err == nil {
		return false, nil
	}
	if _, err := m.git(ctx, "config", "--local", "rerere.enabled", "true"); err != nil {
		return false, err
	}
	return true, nil
}
