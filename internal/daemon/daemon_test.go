package daemon

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/engine"
	"github.com/shaunlee/herdr-supervisor/internal/gitwt"
	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/ipc"
	"github.com/shaunlee/herdr-supervisor/internal/roles"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// F36: existing state, log and run files are tightened to owner-only.
func TestF36PrivateFiles(t *testing.T) {
	root := t.TempDir()
	dir, run := filepath.Join(root, ".supervisor"), filepath.Join(root, ".supervisor", "run")
	os.MkdirAll(run, 0o755)
	log, role := filepath.Join(dir, "daemon.log"), filepath.Join(run, "x.role.md")
	os.WriteFile(log, []byte("x"), 0o644)
	os.WriteFile(role, []byte("x"), 0o644)
	if err := privateDirs(dir, run); err != nil {
		t.Fatal(err)
	}
	tightenFiles(log, role, filepath.Join(dir, "missing"))
	for p, want := range map[string]os.FileMode{dir: 0o700, run: 0o700, log: 0o600, role: 0o600} {
		if st, _ := os.Stat(p); st.Mode().Perm() != want {
			t.Errorf("%s: %v, want %v", p, st.Mode().Perm(), want)
		}
	}
}

// F03: worker reports must carry the worker's token; workers cannot run
// coordinator commands. Agents without a token (started by an older sup)
// are accepted as before.
func TestF03CallerIdentity(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default(root)
	rs, err := roles.Load("")
	if err != nil {
		t.Fatal(err)
	}
	tr, err := tracker.New("none", root, "", tracker.JiraConfig{})
	if err != nil {
		t.Fatal(err)
	}
	e := engine.New(cfg, state.New("t", ""), rs, tr, herdr.New(filepath.Join(root, "no.sock")), &gitwt.Manager{Root: root})
	e.Log = log.New(io.Discard, "", 0)
	e.St.Agents["t-dev-1"] = &state.Agent{Name: "t-dev-1", Role: "coder", Token: "secret", Ready: true}
	e.St.Agents["t-dev-0"] = &state.Agent{Name: "t-dev-0", Role: "coder", Ready: true} // pre-upgrade
	h := Handler(e, func() {}, make(chan string, 1))
	call := func(r ipc.Request) ipc.Response { return h(context.Background(), r) }

	if r := call(ipc.Request{Cmd: "report", Agent: "t-dev-1", Event: "progress", Caller: "t-dev-1", Token: "wrong"}); r.Error == "" {
		t.Fatal("report with a wrong token accepted")
	}
	if r := call(ipc.Request{Cmd: "report", Agent: "t-dev-1", Event: "progress", Caller: "t-dev-0"}); r.Error == "" {
		t.Fatal("report as another agent accepted")
	}
	if r := call(ipc.Request{Cmd: "report", Agent: "t-dev-1", Event: "progress", Caller: "t-dev-1", Token: "secret"}); r.Error != "" {
		t.Fatalf("own report refused: %s", r.Error)
	}
	if r := call(ipc.Request{Cmd: "report", Agent: "t-dev-0", Event: "progress", Caller: "t-dev-0"}); r.Error != "" {
		t.Fatalf("pre-upgrade agent refused: %s", r.Error)
	}
	for _, cmd := range []string{"spawn", "tell", "answer", "release", "close", "hold", "takeover", "shutdown", "pick"} {
		if r := call(ipc.Request{Cmd: cmd, Caller: "t-dev-1", Token: "secret", Role: "coder", Text: "x"}); r.Error == "" || !strings.Contains(r.Error, "coordinator command") {
			t.Errorf("worker ran %s: %+v", cmd, r)
		}
	}
	// the coordinator (no worker identity) still can
	r := call(ipc.Request{Cmd: "spawn", Role: "researcher", Text: "look into x"})
	if r.Error != "" {
		t.Fatalf("coordinator spawn refused: %s", r.Error)
	}
	task, _, _ := strings.Cut(r.Text, " ")
	if r := call(ipc.Request{Cmd: "close", Key: task, Text: "not needed"}); r.Error != "" || !strings.Contains(r.Text, task+" closed") {
		t.Fatalf("coordinator close of %s: %+v", task, r)
	}
}

// Restarting or switching the coordinator is never a worker's command.
func TestCoordinatorCommandsNotForWorkers(t *testing.T) {
	for _, c := range []string{"coordinator", "coordinator-restart"} {
		if workerCmds[c] {
			t.Fatalf("workers may run %q", c)
		}
	}
}
