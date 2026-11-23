package gitwt

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Conflicts tells a clean merge, a conflicting one (every conflicted path,
// blanks and all), and one it cannot judge, without touching a checkout.
func TestConflicts(t *testing.T) {
	m := newRepo(t)
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(m.Root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("f.txt", "1\n2\n3\n")
	write("sp ace.txt", "x\n")
	run(t, m.Root, "add", ".")
	run(t, m.Root, "commit", "-qm", "files")
	run(t, m.Root, "push", "-q", "origin", "HEAD:main")
	fork := run(t, m.Root, "rev-parse", "HEAD")

	run(t, m.Root, "checkout", "-q", "-b", "topic")
	write("f.txt", "1\nTOPIC\n3\n")
	write("sp ace.txt", "topic\n")
	write("own.txt", "only here\n")
	run(t, m.Root, "add", ".")
	run(t, m.Root, "commit", "-qm", "topic")
	topic := run(t, m.Root, "rev-parse", "HEAD")
	status := run(t, m.Root, "status", "--porcelain")

	base, files, err := m.Conflicts(ctx, "origin/main", topic)
	if err != nil || len(files) != 0 || base != fork {
		t.Fatalf("before the base moved: base %s files %v err %v", base, files, err)
	}

	// the base moves on: one more file, then the same lines topic changed
	other := filepath.Join(t.TempDir(), "o")
	run(t, filepath.Dir(other), "clone", "-q", "-b", "main", run(t, m.Root, "remote", "get-url", "origin"), other)
	os.WriteFile(filepath.Join(other, "other.txt"), []byte("o\n"), 0o644)
	run(t, other, "add", ".")
	run(t, other, "commit", "-qm", "unrelated")
	run(t, other, "push", "-q", "origin", "HEAD:main")
	if _, err := m.FetchBase(ctx); err != nil {
		t.Fatal(err)
	}
	if _, files, err := m.Conflicts(ctx, "origin/main", topic); err != nil || len(files) != 0 {
		t.Fatalf("an unrelated change on the base conflicts: %v %v", files, err)
	}
	os.WriteFile(filepath.Join(other, "f.txt"), []byte("1\nMAIN\n3\n"), 0o644)
	os.WriteFile(filepath.Join(other, "sp ace.txt"), []byte("main\n"), 0o644)
	run(t, other, "commit", "-qam", "clash")
	run(t, other, "push", "-q", "origin", "HEAD:main")
	moved, err := m.FetchBase(ctx)
	if err != nil || moved != run(t, other, "rev-parse", "HEAD") {
		t.Fatalf("FetchBase = %s, %v", moved, err)
	}
	base, files, err = m.Conflicts(ctx, "origin/main", topic)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"f.txt", "sp ace.txt"}; !reflect.DeepEqual(files, want) || base != moved {
		t.Fatalf("conflicts = %v at %s, want %v at %s", files, base, want, moved)
	}
	if got := run(t, m.Root, "status", "--porcelain"); got != status || run(t, m.Root, "rev-parse", "HEAD") != topic {
		t.Fatalf("the check touched the checkout: %q", got)
	}

	if _, _, err := m.Conflicts(ctx, "origin/main", "0123456789012345678901234567890123456789"); err == nil {
		t.Fatal("a missing head reads as a clean merge")
	}
	if _, _, err := m.Conflicts(ctx, "origin/nope", topic); err == nil {
		t.Fatal("a missing base reads as a clean merge")
	}
}

// rerere is turned on once, and a value already set anywhere is kept.
func TestEnableRerere(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "none"))
	m := newRepo(t)
	if on, err := m.EnableRerere(ctx); err != nil || !on {
		t.Fatalf("first call: %v %v", on, err)
	}
	if got := run(t, m.Root, "config", "--get", "rerere.enabled"); got != "true" {
		t.Fatalf("rerere.enabled = %q", got)
	}
	if on, _ := m.EnableRerere(ctx); on {
		t.Fatal("turned on twice")
	}
	run(t, m.Root, "config", "--local", "rerere.enabled", "false")
	if on, _ := m.EnableRerere(ctx); on || run(t, m.Root, "config", "--get", "rerere.enabled") != "false" {
		t.Fatal("an explicit false was overridden")
	}
}

// After the base is merged into a topic branch, the diff since an earlier
// topic commit carries the base's changes too, while the diff from the
// merge base with the base branch has only the topic's own: the two the
// re-review scope gate intersects.
func TestChangedLinesAfterBaseMerge(t *testing.T) {
	m := newRepo(t)
	var body strings.Builder
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&body, "l%d\n", i)
	}
	f := filepath.Join(m.Root, "f.txt")
	os.WriteFile(f, []byte(body.String()), 0o644)
	run(t, m.Root, "add", ".")
	run(t, m.Root, "commit", "-qm", "f")
	run(t, m.Root, "push", "-q", "origin", "HEAD:main")
	run(t, m.Root, "checkout", "-q", "-b", "topic")
	os.WriteFile(f, []byte(strings.Replace(body.String(), "l5\n", "TOPIC\n", 1)), 0o644)
	run(t, m.Root, "commit", "-qam", "topic")
	reviewed := run(t, m.Root, "rev-parse", "HEAD")

	other := filepath.Join(t.TempDir(), "o")
	run(t, filepath.Dir(other), "clone", "-q", "-b", "main", run(t, m.Root, "remote", "get-url", "origin"), other)
	os.WriteFile(filepath.Join(other, "f.txt"), []byte(strings.Replace(body.String(), "l15\n", "MAIN\n", 1)), 0o644)
	run(t, other, "commit", "-qam", "main")
	run(t, other, "push", "-q", "origin", "HEAD:main")
	if _, err := m.FetchBase(ctx); err != nil {
		t.Fatal(err)
	}
	run(t, m.Root, "merge", "-q", "--no-edit", "origin/main")
	head := run(t, m.Root, "rev-parse", "HEAD")

	since, err := m.ChangedLines(ctx, reviewed, head, "f.txt")
	if err != nil || !reflect.DeepEqual(since, [][2]int{{15, 15}}) {
		t.Fatalf("since the reviewed commit: %v %v", since, err)
	}
	mb, err := m.MergeBase(ctx, "origin/main", head)
	if err != nil || mb != run(t, other, "rev-parse", "HEAD") {
		t.Fatalf("merge base = %s, %v", mb, err)
	}
	own, err := m.ChangedLines(ctx, mb, head, "f.txt")
	if err != nil || !reflect.DeepEqual(own, [][2]int{{5, 5}}) {
		t.Fatalf("the topic's own: %v %v", own, err)
	}
}
