// Package daemon wires config, tracker, herdr and the engine together and
// serves the control socket.
package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/shaun/supervisor/internal/capacity"
	"github.com/shaun/supervisor/internal/config"
	"github.com/shaun/supervisor/internal/engine"
	"github.com/shaun/supervisor/internal/gitwt"
	"github.com/shaun/supervisor/internal/herdr"
	"github.com/shaun/supervisor/internal/ipc"
	"github.com/shaun/supervisor/internal/proc"
	"github.com/shaun/supervisor/internal/registry"
	"github.com/shaun/supervisor/internal/roles"
	"github.com/shaun/supervisor/internal/state"
	"github.com/shaun/supervisor/internal/tracker"
	"github.com/shaun/supervisor/internal/upgrade"
)

// Build constructs an engine for the repo at root.
func Build(root string, hc *herdr.Client) (*engine.Engine, error) {
	cfg, err := config.Load(root)
	if err != nil {
		return nil, err
	}
	rs, err := roles.Load(root)
	if err != nil {
		return nil, err
	}
	tr, err := tracker.New(cfg.Tracker.Kind, root, cfg.Tracker.Repo, tracker.JiraConfig{
		Project: cfg.Tracker.JiraProject, JQL: cfg.Tracker.JiraJQL, CodeHost: cfg.Tracker.CodeHost})
	if err != nil {
		return nil, err
	}
	if err := tracker.LookPathFor(tr); err != nil {
		return nil, err
	}
	st, err := state.Load(cfg.Team, filepath.Join(cfg.StateDir(), "state.json"))
	if err != nil {
		return nil, err
	}
	wt := &gitwt.Manager{Root: root, Dir: cfg.WorktreeDir(), Base: cfg.Policy.BaseBranch}
	e := engine.New(cfg, st, rs, tr, hc, wt)
	if e.Book, err = state.LoadBook(filepath.Join(cfg.StateDir(), "lessons.json")); err != nil {
		return nil, err
	}
	if exe, err := os.Executable(); err == nil {
		e.SupBin, _ = filepath.EvalSymlinks(exe)
	}
	e.Socket = config.SocketPath(root)
	l := cfg.Limits
	gate := capacity.NewGate(filepath.Join(filepath.Dir(registry.Dir()), "capacity.json"),
		capacity.Limits{MaxLoad: l.MaxLoad, MaxMem: l.MaxMem, AgentMemMB: l.AgentMemMB})
	gate.Repo, gate.Priority, gate.MaxTotal = root, cfg.Priority(), cfg.Machine.MaxAgentsTotal
	gate.Peers = func() registry.Peers {
		teams, _ := registry.List(time.Now())
		return registry.Summarize(teams, root, gate.Priority)
	}
	e.Admit = gate.Admit
	e.HasChildren = proc.HasChildren
	e.Host, _ = os.Hostname()
	e.Teams = func() []registry.Team {
		teams, _ := registry.List(time.Now())
		return teams
	}
	e.Priority = cfg.Priority()
	e.AfterTick = func() {
		if err := registry.Write(e.TeamInfo()); err != nil {
			e.Log.Printf("registry: %v", err)
		}
	}
	return e, nil
}

// Check loads everything a daemon start needs (config, roles, tracker, state)
// and renders every role, without starting anything: a hot upgrade runs it
// with the new binary before the old daemon steps down.
func Check(root string) error {
	e, err := Build(root, herdr.New(""))
	if err != nil {
		return err
	}
	return e.CheckRoles()
}

// Run starts the daemon in the foreground until ctx is cancelled.
func Run(ctx context.Context, root string) error {
	// Single instance per repo, decided before touching any state: a second
	// daemon must not recover (discard) the first one's starting agents or
	// delete its registry entry.
	lock, err := ipc.Lock(config.SocketPath(root))
	if err != nil {
		return err
	}
	defer lock.Close()
	hc := herdr.New("")
	if _, err := config.BookTeam(root); err != nil {
		return fmt.Errorf("book the team name: %w", err)
	}
	e, err := Build(root, hc)
	if err != nil {
		return err
	}
	if err := config.EnsureGitExclude(root); err != nil {
		return err
	}
	// State, log and role files hold conversations and work summaries: keep
	// them private even when the repo sits where other local users can read.
	// Existing files from older versions are tightened too.
	if err := privateDirs(e.Cfg.StateDir(), e.Cfg.RunDir()); err != nil {
		return err
	}
	logPath := filepath.Join(e.Cfg.StateDir(), "daemon.log")
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	tightenFiles(logPath, filepath.Join(e.Cfg.StateDir(), "state.json"))
	if fs, _ := filepath.Glob(filepath.Join(e.Cfg.RunDir(), "*")); len(fs) > 0 {
		tightenFiles(fs...)
	}
	defer lf.Close()
	e.Log = log.New(io.MultiWriter(os.Stderr, lf), "", log.LstdFlags)

	// the pane this daemon runs in, while it holds the terminal it holds now
	if pane := os.Getenv("HERDR_PANE_ID"); pane != "" {
		if pn, err := hc.PaneGet(ctx, pane); err == nil && pn.TerminalID != "" {
			e.Home.Pane, e.Home.Terminal = pane, pn.TerminalID
		}
	}
	e.Log.Printf("supervisor %s: repo=%s tracker=%s coordinator=%q socket=%s",
		e.Cfg.Team, root, e.Tracker.Name(), e.St.Coord.Name, e.Socket)
	if e.St.Coord.Name == "" {
		e.Log.Printf("WARNING: no coordinator yet; messages queue until `sup start` / `sup up` sets one")
	}
	if wt, ok := e.WT.(*gitwt.Manager); ok && e.Cfg.Policy.Rerere {
		if on, err := wt.EnableRerere(ctx); err != nil {
			e.Log.Printf("rerere not turned on: %v", err)
		} else if on {
			e.Log.Printf("git rerere turned on for this repository (rerere.enabled=true): a conflict resolved once is reused; set rerere = false in [policy], or rerere.enabled yourself, to keep it off")
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	self := upgrade.SelfPath()
	reexec := make(chan string, 1) // reason
	e.Log.Printf("sup %s (%s, build %s)", runningLabel(), self, runningVersion())
	if ipc.Inherited() {
		e.Log.Printf("lock: adopted from the previous image (fd %d), no gap for a second daemon", lock.Fd())
	}
	if e.Cfg.Policy.AutoUpgrade {
		go func() {
			w := upgrade.NewWatcher(self)
			t := time.NewTicker(2 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case now := <-t.C:
					if w.Due(now) {
						w.Accept() // judged once; a later build triggers again
						if v, err := upgrade.Verify(self); err != nil {
							e.Log.Printf("new sup binary rejected: %v", err)
						} else {
							select {
							case reexec <- "new binary " + v:
							default:
							}
						}
					}
				}
			}
		}()
	}
	// listen before Recover: from here on this process owns the repo
	ln, err := ipc.Listen(e.Socket)
	if err != nil {
		return err // e.g. an older sup without the lock still runs; leave its registry entry alone
	}
	errc := make(chan error, 1)
	go func() { errc <- ipc.ServeListener(ctx, ln, e.Socket, Handler(e, cancel, reexec)) }()
	e.Recover(ctx)
	go e.Run(ctx)
	for {
		select {
		case <-ctx.Done():
			registry.RemoveOwn(root, os.Getpid())
			e.Log.Printf("shutting down")
			return nil
		case err := <-errc:
			registry.RemoveOwn(root, os.Getpid())
			return err
		case why := <-reexec:
			_, caps, err := upgrade.Probe(self)
			if err == nil && caps[upgrade.CapCheckConfig] {
				err = upgrade.CheckStart(self, root) // config, roles, tracker: before we stop
			}
			if err != nil {
				e.Log.Printf("re-exec skipped, staying on the current version: %v", err)
				e.Notify("re-exec-failed", fmt.Sprintf("A new sup binary is installed, but this daemon keeps running the old one: %v", err))
				continue
			}
			e.Log.Printf("re-exec (%s): waiting for in-flight launches…", why)
			if err := e.Quiesce(); errors.Is(err, engine.ErrCoordRestart) {
				// nothing drained: work goes on; the re-exec follows the restart
				e.Log.Printf("re-exec waits: %v", err)
				go func(why string) {
					t := time.NewTicker(5 * time.Second)
					defer t.Stop()
					for e.CoordRestarting() {
						select {
						case <-ctx.Done():
							return
						case <-t.C:
						}
					}
					select {
					case reexec <- why:
					default:
					}
				}(why)
				continue
			} else if err != nil {
				// the state lives only in memory now: an exec would lose it
				e.Log.Printf("re-exec skipped: state not saved: %v", err)
				e.Notify("re-exec-failed", fmt.Sprintf("A new sup binary is installed, but the daemon cannot save its state (%v), so it keeps running the old one instead of losing that state. Fix the disk/permissions; it retries the save.", err))
				e.Resume()
				continue
			}
			// Hand the lock over when the new build can adopt it (no window for
			// a second daemon); an older build takes it again itself.
			var env []string
			handoff := "no (target takes the lock itself)"
			if caps[upgrade.CapLockFD] {
				if kv, err := ipc.KeepAcrossExec(lock); err == nil {
					env = append(env, kv)
					handoff = "yes"
				} else {
					handoff = "no: " + err.Error()
				}
			}
			_ = os.Remove(e.Socket) // the new process re-listens; workers keep running
			e.Log.Printf("re-exec now: %s (caps %v, lock handover %s)", self, capList(caps), handoff)
			if err := upgrade.Exec(self, env...); err != nil {
				e.Log.Printf("re-exec failed: %v (continuing on the current version)", err)
				syscall.CloseOnExec(int(lock.Fd()))
				e.Resume()
				go func() { _ = ipc.Serve(ctx, e.Socket, Handler(e, cancel, reexec)) }()
			}
		}
	}
}

// runningVersion is the version this process runs, hashed once at startup.
// Hashing the file on each request would report a replaced binary as
// already running, and `sup upgrade` would skip this daemon.
var runningVersion = sync.OnceValue(func() string { return upgrade.Version(upgrade.SelfPath()) })

// runningLabel is how this process's build is shown, worked out once at
// startup (the binary on disk may be rebuilt meanwhile).
var runningLabel = sync.OnceValue(func() string {
	return upgrade.Label(upgrade.StampOf(upgrade.SelfPath()), runningVersion())
})

// privateDirs creates dirs (owner-only) and tightens existing ones.
func privateDirs(dirs ...string) error {
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
		if err := os.Chmod(d, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// tightenFiles makes existing files owner-only (missing files are skipped).
func tightenFiles(paths ...string) {
	for _, p := range paths {
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode().Perm()&0o077 != 0 {
			_ = os.Chmod(p, st.Mode().Perm()&0o700)
		}
	}
}

func ok(text string) ipc.Response { return ipc.Response{OK: true, Text: text} }

func data(v any) ipc.Response {
	b, _ := json.Marshal(v)
	return ipc.Response{OK: true, Data: b}
}

func fail(err error) ipc.Response { return ipc.Response{Error: err.Error()} }

func wrap(text string, err error) ipc.Response {
	if err != nil {
		return fail(err)
	}
	return ok(text)
}

// readOnly commands change nothing that must be saved.
var readOnly = map[string]bool{"ping": true, "version": true, "reexec": true, "shutdown": true, "status": true,
	"inbox": true, "read": true, "roles": true, "kick": true}

// Handler maps CLI requests onto engine operations. A change whose state
// could not be saved is reported as a failure (with the change kept in
// memory), so nobody mistakes it for durable.
func Handler(e *engine.Engine, shutdown func(), reexec chan<- string) ipc.Handler {
	h := handler(e, shutdown, reexec)
	return func(ctx context.Context, r ipc.Request) ipc.Response {
		resp := h(ctx, r)
		if resp.Error != "" || readOnly[r.Cmd] {
			return resp
		}
		if err := e.SaveErr(); err != nil {
			return ipc.Response{Error: fmt.Sprintf("%s\nWARNING: this was applied, but saving the supervisor state failed (%v), so it is lost if the daemon restarts now. "+
				"Do not repeat the command: the supervisor retries the save.", strings.TrimSpace(resp.Text), err)}
		}
		return resp
	}
}

// workerCmds may come from workers; everything else that changes the team
// is the coordinator's (or a human's).
var workerCmds = map[string]bool{"report": true, "ask": true, "ping": true, "version": true, "status": true,
	"inbox": true, "read": true, "roles": true}

func handler(e *engine.Engine, shutdown func(), reexec chan<- string) ipc.Handler {
	return func(ctx context.Context, r ipc.Request) ipc.Response {
		if r.Caller != "" && !workerCmds[r.Cmd] && e.IsWorker(r.Caller) {
			return fail(fmt.Errorf("%q is a coordinator command; workers cannot run it. Ask the coordinator with `sup ask \"...\"`", r.Cmd))
		}
		if r.Cmd == "report" || r.Cmd == "ask" {
			if err := e.Authenticate(r.Agent, r.Token); err != nil {
				return fail(err)
			}
		}
		switch r.Cmd {
		case "ping":
			return ok("pong")
		case "version":
			// "<label> <hash>": the label for people, the hash for comparing.
			// Older daemons answer the bare hash.
			return ok(runningLabel() + " " + runningVersion())
		case "reexec":
			select {
			case reexec <- firstNonEmpty(r.Text, "requested"):
				return ok("re-exec scheduled: the daemon restarts on the current sup binary after in-flight launches finish (workers keep running)")
			default:
				return ok("re-exec already pending")
			}
		case "shutdown":
			go shutdown()
			return ok("daemon stopping (workers keep running)")
		case "status":
			return data(e.Status())
		case "inbox":
			return data(e.Inbox())
		case "report":
			return wrap(e.Report(ctx, r.Agent, r.Event, r.PR, r.Text))
		case "ask":
			return wrap(e.Ask(ctx, r.Agent, r.Text))
		case "answer":
			return wrap(e.Answer(ctx, r.ID, r.Text))
		case "tell":
			return wrap(e.Tell(ctx, r.Agent, r.Text))
		case "keys":
			return wrap(e.Keys(ctx, r.Agent, r.Keys))
		case "read":
			return wrap(e.Read(ctx, r.Agent, r.Lines))
		case "spawn":
			return wrap(e.Spawn(ctx, engine.SpawnReq{Role: r.Role, Issue: r.Issue, PR: r.PR, Task: r.Text, Keep: r.Keep, QA: r.Key}))
		case "assign":
			return wrap(e.Assign(r.Key, r.Role))
		case "hold":
			return wrap(e.Hold(ctx, r.Key, true, firstNonEmpty(r.Text, "held by coordinator")))
		case "unhold":
			return wrap(e.Hold(ctx, r.Key, false, ""))
		case "pick":
			return wrap(e.Pick(ctx, r.Key, r.Text, r.Again))
		case "lessons":
			return wrap(e.Lessons(r.Key, r.Keys, r.Text))
		case "release":
			return wrap(e.Release(ctx, r.Agent))
		case "tests":
			return wrap(e.Tests(ctx, r.Key, r.Role, r.Text))
		case "takeover":
			return wrap(e.Takeover(ctx, r.Key, r.Text))
		case "escalate":
			return wrap(e.Escalate(ctx, r.Key, r.Text))
		case "ack":
			return wrap(e.Ack(r.ID))
		case "pause":
			return ok(e.Pause(true))
		case "resume":
			text := e.Pause(false)
			if e.IsOffline() {
				t, err := e.GoOnline(ctx, false)
				if err != nil {
					return fail(fmt.Errorf("%s, but %w", text, err))
				}
				text += "\n" + t
			}
			return ok(text)
		case "offline":
			return ok(e.GoOffline())
		case "online":
			return wrap(e.GoOnline(ctx, r.Text == "force"))
		case "roles":
			var lines []string
			for _, n := range roles.Names(e.Roles) {
				rl := e.Roles[n]
				pk := e.Cfg.Resolve(n, rl.Kind)
				args := ""
				if len(pk.Args) > 0 && n != "coordinator" {
					args = " args=" + strings.Join(pk.Args, ",")
				}
				lines = append(lines, fmt.Sprintf("%-12s agent=%-7s model=%-10s thinking=%-7s worktree=%-6s%s %s  [%s]", n, pk.Agent,
					orDefault(pk.Model), orDefault(pk.Effort), rl.Worktree, args, rl.Description, rl.Source))
			}
			sort.Strings(lines)
			return ok(strings.Join(lines, "\n"))
		case "kick":
			e.Kick()
			return ok("reconcile scheduled")
		case "coordinator":
			var rec state.CoordRecord
			if err := json.Unmarshal([]byte(r.Text), &rec); err != nil {
				return fail(fmt.Errorf("coordinator record: %v", err))
			}
			return wrap(e.SetCoordinator(rec))
		case "coordinator-restart":
			return wrap(e.RestartCoordinator(r.Key == "upgrade"))
		}
		return fail(fmt.Errorf("unknown command %q", r.Cmd))
	}
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

func orDefault(s string) string {
	if s == "" {
		return "default"
	}
	return s
}

// capList is the probed capabilities, sorted, for the log ("none" if empty).
func capList(caps map[string]bool) string {
	var l []string
	for c, ok := range caps {
		if ok {
			l = append(l, c)
		}
	}
	if len(l) == 0 {
		return "none"
	}
	sort.Strings(l)
	return strings.Join(l, " ")
}
