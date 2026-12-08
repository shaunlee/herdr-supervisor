package gitwt

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runBench(b *testing.B, dir string, args ...string) string {
	b.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		b.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func BenchmarkUntrackedInTheWay100Files(b *testing.B) {
	base := b.TempDir()
	root := filepath.Join(base, "repo")
	runBench(b, base, "init", "-q", "-b", "main", root)
	for i := 0; i < 100; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("f%03d.txt", i)), []byte("v1\n"), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	runBench(b, root, "add", ".")
	runBench(b, root, "commit", "-qm", "c1")
	c1 := runBench(b, root, "rev-parse", "HEAD")
	for i := 0; i < 100; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("f%03d.txt", i)), []byte("v2\n"), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	runBench(b, root, "add", ".")
	runBench(b, root, "commit", "-qm", "c2")
	c2 := runBench(b, root, "rev-parse", "HEAD")

	m := &Manager{Root: root, Dir: filepath.Join(root, ".supervisor", "worktrees")}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := m.untrackedInTheWay(ctx, c1, c2); got != "" {
			b.Fatalf("unexpected untracked: %s", got)
		}
	}
}

func BenchmarkPurgeGate(b *testing.B) {
	base := b.TempDir()
	root := filepath.Join(base, "repo")
	runBench(b, base, "init", "-q", "-b", "main", root)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("a\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	runBench(b, root, "add", ".")
	runBench(b, root, "commit", "-qm", "init")
	m := &Manager{Root: root, Dir: filepath.Join(root, ".supervisor", "worktrees")}
	wt, err := m.Branch(ctx, "w1", "sup/issue-1", "")
	if err != nil {
		b.Fatal(err)
	}
	head := runBench(b, wt, "rev-parse", "HEAD")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		why, err := m.purgeGate(ctx, wt, head)
		if err != nil || why != "" {
			b.Fatalf("purgeGate: why=%q err=%v", why, err)
		}
	}
}
