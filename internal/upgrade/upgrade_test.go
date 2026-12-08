package upgrade

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestWatcherWaitsForStableChange(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sup")
	os.WriteFile(p, []byte("v1"), 0o755)
	w := NewWatcher(p)
	now := time.Unix(1000, 0)
	if w.Due(now) {
		t.Fatal("unchanged binary reported as due")
	}
	os.WriteFile(p, []byte("v2-partial"), 0o755)
	os.Chtimes(p, now, now.Add(time.Second))
	if w.Due(now) {
		t.Fatal("due immediately after a change")
	}
	os.WriteFile(p, []byte("v2-complete!"), 0o755) // still being written
	os.Chtimes(p, now, now.Add(2*time.Second))
	if w.Due(now.Add(2 * time.Second)) {
		t.Fatal("due while still changing")
	}
	if !w.Due(now.Add(6 * time.Second)) {
		t.Fatal("not due after settling")
	}
	w.Accept()
	if w.Due(now.Add(10 * time.Second)) {
		t.Fatal("accepted binary reported again")
	}
}

func TestLabel(t *testing.T) {
	if got := Label("261122.9", "abc123"); got != "261122.9" {
		t.Fatalf("stamped: %q", got)
	}
	if got := Label("dev", "abc123"); got != "dev-abc123" {
		t.Fatalf("unstamped: %q", got)
	}
}

// F26: capabilities decide the handoff; an old build announces none.
func TestF26Probe(t *testing.T) {
	dir := t.TempDir()
	newer := filepath.Join(dir, "new")
	os.WriteFile(newer, []byte("#!/bin/sh\necho 'sup 261122.2 /x'\n[ \"$SUP_PRINT_CAPS\" = 1 ] && echo 'caps lock-fd check-config'\nexit 0\n"), 0o755)
	older := filepath.Join(dir, "old")
	os.WriteFile(older, []byte("#!/bin/sh\necho 'sup 88dd49477775 /x'\n"), 0o755)
	if _, caps, err := Probe(newer); err != nil || !caps[CapLockFD] || !caps[CapCheckConfig] {
		t.Fatalf("new: %v %v", caps, err)
	}
	if _, caps, err := Probe(older); err != nil || len(caps) != 0 {
		t.Fatalf("old: %v %v", caps, err)
	}
	bad := filepath.Join(dir, "bad")
	os.WriteFile(bad, []byte("#!/bin/sh\nexit 3\n"), 0o755)
	if _, _, err := Probe(bad); err == nil {
		t.Fatal("broken binary accepted")
	}
}

// A plain `go build` has no stamp: its version is still YYMMDD.N, from the
// git repository the binary sits in (through a symlink too): the day it was
// written and the revision count then; commits made after it do not count.
func TestStampOfUnstamped(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	built := time.Now().Add(-time.Hour)
	for i, when := range []time.Time{built.Add(-2 * time.Minute), built.Add(-time.Minute), built.Add(time.Minute)} {
		t.Setenv("GIT_COMMITTER_DATE", when.Format(time.RFC3339))
		git("commit", "-q", "--allow-empty", "-m", string(rune('a'+i)))
	}
	os.MkdirAll(filepath.Join(repo, "bin"), 0o755)
	bin := filepath.Join(repo, "bin", "sup")
	os.WriteFile(bin, []byte("x"), 0o755)
	os.Chtimes(bin, built, built)
	link := filepath.Join(t.TempDir(), "sup")
	os.Symlink(bin, link)

	defer func(s string) { Stamp = s }(Stamp)
	Stamp = "dev"
	want := built.Format("060102") + ".2"
	if got := StampOf(link); got != want {
		t.Fatalf("unstamped in a repo: %q, want %q", got, want)
	}
	Stamp = "261124.11"
	if got := StampOf(link); got != "261124.11" {
		t.Fatalf("stamped: %q", got)
	}
	Stamp = "dev"
	outside := filepath.Join(t.TempDir(), "sup")
	os.WriteFile(outside, []byte("x"), 0o755)
	if got := Label(StampOf(outside), "abc123"); got != "dev-abc123" {
		t.Fatalf("outside a repo: %q", got)
	}
}

// A name found only through "." in PATH is not taken for this binary: the
// running executable is.
func TestSelfPathIgnoresADotInPath(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sup-selfpath"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("PATH", ".")
	old := os.Args[0]
	os.Args[0] = "sup-selfpath"
	defer func() { os.Args[0] = old }()
	want, _ := os.Executable()
	if got := SelfPath(); got != want {
		t.Fatalf("SelfPath %q, want the running executable %q", got, want)
	}
}
