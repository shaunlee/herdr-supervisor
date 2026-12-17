package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// Agents get a private scratch dir ($SUP_SCRATCH) outside their worktree for
// report files and other temporaries; it goes when the agent is released, so
// a reviewer killed right after `report merged` leaves nothing in /tmp.
func TestScratchDirLifecycle(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	a := x.e.St.Agents["tm-dev-1"]
	if a == nil {
		t.Fatal("no coder")
	}
	dir := x.e.Cfg.ScratchDir("tm-dev-1")
	x.h.mu.Lock()
	got := x.h.paneEnv[a.PaneID]["SUP_SCRATCH"]
	x.h.mu.Unlock()
	if got != dir {
		t.Fatalf("SUP_SCRATCH %q, want %q", got, dir)
	}
	if strings.HasPrefix(dir, a.Worktree) {
		t.Fatalf("scratch %s inside the worktree %s", dir, a.Worktree)
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		t.Fatalf("scratch dir not created: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "merged.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := x.e.Release(context.Background(), "tm-dev-1"); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("scratch dir kept after release: %v", err)
	}
}

// A reused agent name starts with an empty scratch dir.
func TestScratchDirFreshOnReuse(t *testing.T) {
	x := newHarness(t, nil)
	stale := filepath.Join(x.e.Cfg.ScratchDir("tm-dev-1"), "old.md")
	if err := os.MkdirAll(filepath.Dir(stale), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	if x.e.St.Agents["tm-dev-1"] == nil {
		t.Fatal("no coder")
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale scratch file survived: %v", err)
	}
}

// The sweep removes scratch dirs no live agent owns (failed spawns,
// crashes), once unchanged for the grace period.
func TestScratchSweep(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	ghost := x.e.Cfg.ScratchDir("tm-dev-9")
	if err := os.MkdirAll(ghost, 0o700); err != nil {
		t.Fatal(err)
	}
	x.e.mu.Lock()
	x.e.sweepScratch()
	x.e.mu.Unlock()
	if _, err := os.Stat(ghost); err != nil {
		t.Fatalf("recently used scratch dir swept: %v", err)
	}
	old := time.Now().Add(-orphanGrace - time.Hour)
	if err := os.Chtimes(ghost, old, old); err != nil {
		t.Fatal(err)
	}
	x.e.mu.Lock()
	x.e.sweepScratch()
	x.e.mu.Unlock()
	if _, err := os.Stat(ghost); !os.IsNotExist(err) {
		t.Fatalf("orphan scratch dir kept: %v", err)
	}
	if _, err := os.Stat(x.e.Cfg.ScratchDir("tm-dev-1")); err != nil {
		t.Fatalf("live agent's scratch dir removed: %v", err)
	}
}
