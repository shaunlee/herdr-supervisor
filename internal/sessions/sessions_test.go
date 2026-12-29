package sessions

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

const worktrees = "/w/my.app/.supervisor/worktrees/"

func uuid(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

type fixture struct {
	t                *testing.T
	claude, pi, grok string
}

func isolate(t *testing.T) fixture {
	t.Helper()
	d := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(d, "claude"))
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(d, "pi"))
	t.Setenv("GROK_HOME", filepath.Join(d, "grok"))
	return fixture{t, filepath.Join(d, "claude", "projects"), filepath.Join(d, "pi", "sessions"), filepath.Join(d, "grok", "sessions")}
}

func (f fixture) write(parts ...string) string {
	f.t.Helper()
	path := filepath.Join(parts...)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f fixture) want(there bool, paths ...string) {
	f.t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); (err == nil) != there {
			f.t.Errorf("%s: want there=%v, got %v", p, there, err)
		}
	}
}

func TestRemoveInEachStore(t *testing.T) {
	f := isolate(t)
	c := filepath.Join(f.claude, "-w-my-app--supervisor-worktrees-app-dev-1")
	p := filepath.Join(f.pi, "--w-my.app-.supervisor-worktrees-app-dev-2--")
	g := filepath.Join(f.grok, url.QueryEscape(worktrees+"app-dev-3"))
	f.write(c, uuid(1)+".jsonl")
	f.write(c, uuid(1), "subagents", "a.jsonl")
	if err := os.Mkdir(filepath.Join(c, "memory"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.write(p, "2026-01-01T00-00-00-000Z_"+uuid(2)+".jsonl")
	f.write(g, uuid(3), "summary.json")

	want := map[string]Place{uuid(1): {"claude", f.claude, "app-dev-1"}, uuid(2): {"pi", f.pi, "app-dev-2"}, uuid(3): {"grok", f.grok, "app-dev-3"}}
	got, err := Locate(map[string]bool{uuid(1): true, uuid(2): true, uuid(3): true, uuid(4): true})
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Locate: %v, %v", got, err)
	}
	for id, place := range want {
		if same, ok := PlaceFor(place.Kind, place.Worktree); !ok || same != place {
			t.Errorf("PlaceFor: %v, want %v", same, place)
		}
		if removed, err := place.Remove(id); err != nil || len(removed) == 0 {
			t.Errorf("Remove: %v, %v", removed, err)
		}
	}
	f.want(false, c, p, g)
}

func TestRemoveTouchesNothingElse(t *testing.T) {
	f := isolate(t)
	dir := filepath.Join(f.claude, "-w-my-app--supervisor-worktrees-app-dev-1")
	ours := f.write(dir, uuid(1)+".jsonl")
	outside := f.write(t.TempDir(), "precious")
	linked := f.write(filepath.Dir(outside), uuid(1)+".jsonl")
	kept := []string{
		outside, linked,
		f.write(dir, uuid(2)+".jsonl"), // another path that encodes alike, or a session sup did not start
		f.write(dir, uuid(2), "x"),
		f.write(dir, "memory", "note.md"),
		f.write(dir, "backup_"+uuid(1)+".jsonl"),
		f.write(dir, "notes_"+uuid(1), "x"),
		f.write(dir, uuid(1)+".jsonl.bak"),
		f.write(f.claude, "-w-my-app", uuid(1)+".jsonl"),
		f.write(f.pi, "--w-my.app-.supervisor-worktrees-app-dev-1--", "2026-01-01T00-00-00-000Z_"+uuid(1)+".jsonl"),
	}
	for _, link := range []string{filepath.Join(dir, uuid(1)), filepath.Join(f.claude, "-elsewhere-app-dev-1")} {
		if err := os.Symlink(filepath.Dir(outside), link); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := (Place{"claude", f.claude, "app-dev-1"}).Remove(uuid(1)); err != nil {
		t.Fatal(err)
	}
	f.want(false, ours)
	f.want(true, kept...)
}

func TestRemoveRefusesEmptyID(t *testing.T) {
	f := isolate(t)
	note := f.write(f.claude, "-w-my-app--supervisor-worktrees-app-dev-1", "memory", "note.md")
	if _, err := (Place{"claude", f.claude, "app-dev-1"}).Remove(""); err == nil {
		t.Error("accepted")
	}
	f.want(true, note)
}

func TestRemoveReportsMissingStore(t *testing.T) {
	f := isolate(t)
	if _, err := (Place{"claude", f.claude, "app-dev-1"}).Remove(uuid(1)); !os.IsNotExist(err) {
		t.Fatalf("got %v", err)
	}
}

func TestLocateIgnoresOtherDirectories(t *testing.T) {
	f := isolate(t)
	f.write(f.claude, "-w-my-app", uuid(1)+".jsonl")
	if got, err := Locate(map[string]bool{uuid(1): true}); err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
}
