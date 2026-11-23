package upgrade

import (
	"os"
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
