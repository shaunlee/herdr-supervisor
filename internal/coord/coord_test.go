package coord

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/herdr"
)

// The fresh-start command line is what `sup start` built before the launch
// code moved here; resume and session arguments land where the CLIs need them.
func TestArgs(t *testing.T) {
	cfg := config.Default(t.TempDir())
	claude := cfg.Agents["claude"]
	allow := Allowed("claude", "sup", "gt issue", "gt pr")
	want := []string{"--append-system-prompt-file", "/r/coord.md", "--model", "claude-sonnet-5-5", "--effort", "high"}
	want = append(append(want, quiet...), "--allowedTools", "Bash(sup:*)", "Bash(sup:*)", "Bash(git log:*)", "Bash(git status:*)", "Bash(gt issue:*)", "Bash(gt pr:*)",
		"Bash(gt label list:*)", "Bash(gt label create:*)")
	if got := Args(claude, "claude-sonnet-5-5", "high", "/r/coord.md", nil, nil, allow); !reflect.DeepEqual(got, want) {
		t.Fatalf("fresh args changed:\n got %q\nwant %q", got, want)
	}
	got := Args(claude, "", "", "/r/coord.md", fill(claude.ResumeArgs, "S1"), []string{"--session-id", "S2"}, allow)
	if got[0] != "--resume" || got[1] != "S1" {
		t.Fatalf("resume not first: %q", got)
	}
	tools := 0
	for i, a := range got {
		if a == "--allowedTools" {
			tools = i
		}
		if a == "--disallowedTools" && tools == 0 {
			tools = i
		}
		if a == "--session-id" && tools != 0 {
			t.Fatalf("--session-id after --disallowedTools/--allowedTools (swallowed): %q", got)
		}
	}
	// the coordinator cannot wake itself: these must stay denied
	for _, d := range []string{"Agent", "Monitor", "ScheduleWakeup", "CronCreate", "Workflow", "RemoteTrigger", "SendMessage"} {
		if !contains(quiet, d) {
			t.Errorf("%s is not denied to the coordinator", d)
		}
	}
	codex := cfg.Agents["codex"]
	if got := Args(codex, "", "", "", fill(codex.ResumeArgs, "S1"), nil, Allowed("codex", "sup", "", "")); !reflect.DeepEqual(got, []string{"resume", "S1"}) {
		t.Fatalf("codex resume: %q", got)
	}
}

// fakeH is a herdr that starts agents and can refuse prompts.
type fakeH struct {
	status    string // agent status after start
	promptErr error
	started   bool
	busy      int // AgentStart calls refused before the shell is ready
	starts    [][]string
	onStart   func()
	screen    string
	terminal  string // the pane's terminal now, term-1 if empty
	paneErr   error

	screenReads int
}

func (f *fakeH) AgentGet(ctx context.Context, t string) (herdr.Agent, error) {
	if !f.started {
		return herdr.Agent{}, &herdr.Error{Code: "agent_not_found"}
	}
	return herdr.Agent{Name: "tm-coord", Agent: "codex", Status: f.status, PaneID: "w1:p1", TerminalID: "term-1"}, nil
}
func (f *fakeH) AgentStart(ctx context.Context, name, kind, pane string, args []string, _ time.Duration) error {
	f.starts = append(f.starts, slices.Clone(args))
	if f.onStart != nil {
		f.onStart()
	}
	if len(f.starts) <= f.busy {
		return &herdr.Error{Code: "agent_pane_busy", Message: "agent target pane " + pane + " is not an available shell"}
	}
	f.started = true
	return nil
}
func (f *fakeH) AgentSendKeys(context.Context, string, []string) error { return nil }
func (f *fakeH) AgentPrompt(context.Context, string, string) error     { return f.promptErr }
func (f *fakeH) AgentRename(context.Context, string, string) error     { return nil }
func (f *fakeH) PaneVisible(context.Context, string) (string, error) {
	f.screenReads++
	return f.screen, nil
}
func (f *fakeH) PaneGet(context.Context, string) (herdr.Pane, error) {
	return herdr.Pane{PaneID: "w1:p1", TerminalID: cmp.Or(f.terminal, "term-1")}, f.paneErr
}
func (f *fakeH) PaneRename(context.Context, string, string) error { return nil }
func (f *fakeH) PaneRun(context.Context, string, string) error    { return nil }
func (f *fakeH) TabCreate(context.Context, string, string, string, map[string]string) (herdr.Tab, herdr.Pane, error) {
	return herdr.Tab{TabID: "w1:t1"}, herdr.Pane{PaneID: "w1:p1", TerminalID: "term-1"}, nil
}

// G11: a kind that gets its role through the first prompt (codex): a failed
// guide prompt, or a coordinator that never gets ready, is not a success.
func TestG11LaunchFailsWithoutGuide(t *testing.T) {
	old := settle
	settle = 0
	defer func() { settle = old }()
	plan := func() Plan {
		cfg := config.Default(t.TempDir())
		cfg.Timing.StartupWait.Duration = 200 * time.Millisecond
		return Plan{Root: cfg.Root, Workspace: "w1", Name: "tm-coord", Kind: "codex", Cfg: cfg, Guide: "role text"}
	}
	if _, err := Launch(context.Background(), &fakeH{status: "idle", promptErr: errors.New("herdr: boom")}, plan()); err == nil {
		t.Fatal("guide not delivered, launch reported success")
	}
	if _, err := Launch(context.Background(), &fakeH{status: "working"}, plan()); err == nil {
		t.Fatal("never ready, launch reported success")
	}
	if _, err := Launch(context.Background(), &fakeH{status: "idle"}, plan()); err != nil {
		t.Fatalf("good launch: %v", err)
	}
}

func TestShellWaitBudget(t *testing.T) {
	if wait := busyRetries * BusyRetry; wait != 15*time.Second {
		t.Fatalf("a stuck shell is given %s, want 15s", wait)
	}
}

func TestLaunchWaitsForShellPrompt(t *testing.T) {
	oldSettle, oldRetry := settle, BusyRetry
	settle, BusyRetry = 0, time.Millisecond
	defer func() { settle, BusyRetry = oldSettle, oldRetry }()
	claude := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	if err := os.MkdirAll(filepath.Join(claude, "projects", "-repo"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claude, "projects", "-repo", "S1.jsonl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, resume := range map[string]string{"fresh": "", "resumed": "S1"} {
		plan := func() Plan {
			cfg := config.Default(t.TempDir())
			cfg.Timing.StartupWait.Duration = 200 * time.Millisecond
			p := Plan{Root: cfg.Root, Workspace: "w1", Name: "tm-coord", Kind: "claude", Cfg: cfg, Guide: "role text", Resume: resume, ShowScreen: true}
			if resume != "" {
				p.Pane, p.Terminal = "w1:p1", "term-1"
			}
			return p
		}
		t.Run(name+"/slow shell", func(t *testing.T) {
			h := &fakeH{status: "idle", busy: 3}
			res, err := Launch(context.Background(), h, plan())
			if err != nil || len(h.starts) != 4 || res.Resumed != (resume != "") {
				t.Fatalf("starts %d, resumed %v, err %v", len(h.starts), res.Resumed, err)
			}
			flag := "--session-id"
			if resume != "" {
				flag = "--resume"
			}
			for i, args := range h.starts {
				if at := slices.Index(args, flag); at < 0 || args[at+1] != res.Rec.Session || !reflect.DeepEqual(args, h.starts[0]) {
					t.Fatalf("try %d does not carry %s %s: %q", i, flag, res.Rec.Session, args)
				}
			}
			if resume != "" && res.Rec.Session != resume {
				t.Fatalf("recorded session %s, resumed %s", res.Rec.Session, resume)
			}
		})
		t.Run(name+"/stuck shell", func(t *testing.T) {
			h := &fakeH{status: "idle", busy: 1000, screen: "Update now? [Y/n]"}
			_, err := Launch(context.Background(), h, plan())
			if err == nil || !strings.Contains(err.Error(), "Update now? [Y/n]") || !herdr.IsCode(err, "agent_pane_busy") {
				t.Fatalf("the error must show what blocks the shell: %v", err)
			}
			if len(h.starts) != busyRetries+1 {
				t.Fatalf("%d starts: a stuck shell must not be tried again with a fresh session", len(h.starts))
			}
		})
		for change, after := range map[string]func(*fakeH){
			"reused": func(h *fakeH) { h.terminal = "term-2" },
			"closed": func(h *fakeH) { h.paneErr = &herdr.Error{Code: "pane_not_found"} },
		} {
			for when, tries := range map[string]int{"while waiting": 1, "after the last try": busyRetries + 1} {
				t.Run(name+"/pane "+change+" "+when, func(t *testing.T) {
					h := &fakeH{status: "idle", busy: 1000, screen: "someone else's screen"}
					h.onStart = func() {
						if len(h.starts) == tries {
							after(h)
						}
					}
					res, err := Launch(context.Background(), h, plan())
					if res.Note != "" {
						t.Fatalf("went on to a fresh session: %s", res.Note)
					}
					if !errors.Is(err, errPaneChanged) || len(h.starts) != tries || h.screenReads != 0 {
						t.Fatalf("starts %d (want %d), screen reads %d, err %v", len(h.starts), tries, h.screenReads, err)
					}
				})
			}
		}
	}
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
