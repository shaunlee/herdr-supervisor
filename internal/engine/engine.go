// Package engine is the supervisor core: it watches herdr agents, runs the
// issue → PR → review → merge → cleanup workflow, dispatches tracker work within
// capacity limits, and relays everything that needs judgement to the coordinator.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/shaun/supervisor/internal/capacity"
	"github.com/shaun/supervisor/internal/config"
	"github.com/shaun/supervisor/internal/gitwt"
	"github.com/shaun/supervisor/internal/herdr"
	"github.com/shaun/supervisor/internal/proc"
	"github.com/shaun/supervisor/internal/registry"
	"github.com/shaun/supervisor/internal/roles"
	"github.com/shaun/supervisor/internal/state"
	"github.com/shaun/supervisor/internal/tracker"
)

// Herdr is the subset of the herdr API the engine uses (faked in tests).
type Herdr interface {
	AgentList(ctx context.Context) ([]herdr.Agent, error)
	AgentGet(ctx context.Context, target string) (herdr.Agent, error)
	AgentStart(ctx context.Context, name, kind, paneID string, args []string, timeout time.Duration) error
	AgentPrompt(ctx context.Context, target, text string) error
	AgentSendKeys(ctx context.Context, target string, keys []string) error
	PaneVisible(ctx context.Context, paneID string) (string, error)
	PaneVisibleANSI(ctx context.Context, paneID string) (string, error)
	PaneShellPID(ctx context.Context, paneID string) (int, error)
	PaneRead(ctx context.Context, paneID string, lines int) (string, error)
	PaneGet(ctx context.Context, paneID string) (herdr.Pane, error)
	PaneList(ctx context.Context, workspaceID string) ([]herdr.Pane, error)
	PaneSplit(ctx context.Context, target, direction, cwd string, env map[string]string, ratio float64) (herdr.Pane, error)
	PaneLayout(ctx context.Context, paneID string) (herdr.Layout, error)
	PaneClose(ctx context.Context, paneID string) error
	PaneRename(ctx context.Context, paneID, label string) error
	PaneRun(ctx context.Context, paneID, command string) error
	AgentRename(ctx context.Context, target, name string) error
	TabCreate(ctx context.Context, workspaceID, label, cwd string, env map[string]string) (herdr.Tab, herdr.Pane, error)
	TabList(ctx context.Context, workspaceID string) ([]herdr.Tab, error)
	Notify(ctx context.Context, title, body, sound string) error
}

// Worktrees manages per-agent checkouts (faked in tests).
type Worktrees interface {
	BaseBranch() string
	BaseRef() string // what work is compared with: origin/<base> when there is a remote
	// BaseRefOf is BaseRef for another branch work starts from ("" = the base).
	BaseRefOf(branch string) string
	// FetchBranch brings origin's branch up to date in BaseRefOf(branch),
	// whatever the fetch refspec leaves out.
	FetchBranch(ctx context.Context, branch string) error
	// Head is the commit a checkout is on.
	Head(ctx context.Context, path string) (string, error)
	// SyncBase fast-forwards the local base branch to origin's where that
	// cannot lose work; a skip is an error (see gitwt.SyncSkip).
	SyncBase(ctx context.Context) (string, error)
	// Branch: a checkout on branch, made from base when the branch is new
	// ("" = the base branch).
	Branch(ctx context.Context, name, branch, base string) (string, error)
	Detached(ctx context.Context, name, headRef string) (string, error)
	// Path is where a checkout named name goes (whether or not it exists).
	Path(name string) string
	// PRHead checks out a PR's head commit (verified against sha when known);
	// it fails rather than substituting another ref.
	PRHead(ctx context.Context, name string, number int, headRef, sha string) (string, error)
	// List: our worktrees, path -> branch ("" detached).
	List(ctx context.Context) (map[string]string, error)
	// RemoveSafely takes a checkout out of the way without losing anything
	// (see gitwt): deleted when nothing but ignored files is in it, else moved
	// to the attic, or left in place when git cannot move it; the branch goes
	// only when its work is saved.
	RemoveSafely(ctx context.Context, path, branch string, delBranch bool, mergedSHA string) (gitwt.Removal, error)
	// PurgeAttic deletes what in the attic has nothing in it but ignored
	// files; kept: retired checkouts it keeps (path -> why).
	PurgeAttic(ctx context.Context) (gone []string, kept map[string]string, err error)
	// DeleteRemoteBranch deletes origin's branch while it is still at sha.
	DeleteRemoteBranch(ctx context.Context, branch, sha string) error
	// HasCommit reports whether a worktree's HEAD contains sha.
	HasCommit(ctx context.Context, path, sha string) (bool, error)
	// ChangedLines: line ranges of path at to that differ from from; an
	// error when from is not an ancestor of to.
	ChangedLines(ctx context.Context, from, to, path string) ([][2]int, error)
	// MergeBase: the best common ancestor of a and b.
	MergeBase(ctx context.Context, a, b string) (string, error)
	// Conflicts merges head into base in memory: the files that conflict
	// (none: clean) and base's commit; an error when it cannot be told.
	Conflicts(ctx context.Context, base, head string) (baseSHA string, files []string, err error)
	// FetchBase updates origin's base branch and returns its commit.
	FetchBase(ctx context.Context) (string, error)
	// PRCommit makes PR number's head commit (verified against sha) present.
	PRCommit(ctx context.Context, number int, headRef, sha string) (string, error)
}

type Engine struct {
	mu      sync.Mutex
	spawnMu sync.Mutex
	wg      sync.WaitGroup
	// removing: worktree removals queued or in flight (records stay in
	// St.Leftovers); removeQueue: those waiting for their record to be saved
	removing    map[string]bool
	removeQueue []state.Leftover
	// base branch sync (policy.sync_base): last run, due after a merge, last skip
	lastBaseSync time.Time
	lastWhoami   time.Time // last identity lookup (retried while incomplete)
	// adoptWait: items whose branch has an open PR that may be ours (own
	// login unknown): not dispatched until that is settled
	adoptWait map[string]int
	// orphan sweep (sweepOrphans): last run, one at a time
	lastSweep   time.Time
	sweeping    bool
	baseSyncDue bool
	baseSyncing bool // a sync runs in the background
	baseSkip    string
	// merge checks of open PRs against the base (conflict.go): due after a
	// merge, one scan at a time in the background; conflictLog: the last
	// "cannot tell" logged per item
	conflictDue      bool
	conflictScanning bool
	lastConflictScan time.Time
	conflictLog      map[string]string
	conflictTried    map[string]string // item -> PR head a scan last took up

	Cfg *config.Config
	St  *state.State
	// Book: what went wrong, and the lessons the human kept (lessons.go).
	Book    *state.Book
	Roles   map[string]*roles.Role
	Tracker tracker.Tracker
	Herdr   Herdr
	WT      Worktrees
	Sample  capacity.Sampler
	Now     func() time.Time
	Log     *log.Logger
	// Admit is the machine-wide admission check run right before each launch
	// (capacity.Gate.Admit). nil admits everything.
	Admit func() (bool, string, error)
	// HasChildren checks whether a pane's shell still runs a child (the
	// agent): a CLI that exits at startup fails fast instead of after the
	// full startup wait. nil skips the check.
	HasChildren func(pid int) (bool, error)
	// AfterTick runs after every poll/reconcile pass (outside the lock); the
	// daemon uses it to publish TeamInfo to the machine-wide registry.
	AfterTick func()
	// Teams lists the machine-wide registry (for judging other instances' claims).
	Teams func() []registry.Team
	Host  string
	// CPU returns the CPU time used by a process tree (stall detection).
	CPU      func(rootPID int) (time.Duration, error)
	Priority int
	SupBin   string // absolute path of the sup binary (for prompts/env)
	Socket   string // this daemon's control socket (exported to workers)
	// Home is the herdr pane the daemon runs in, with the terminal it held at
	// start (herdr hands pane ids out again): where agents go while no
	// coordinator is found. Zero outside herdr.
	Home struct{ Pane, Terminal string }

	coordStatus string
	// coordRestart: what `sup coordinator restart` is doing ("" = idle);
	// deliveries wait while it runs
	coordRestart string
	// termWarned: agents whose herdr terminal differs from the recorded one
	// (said once per process)
	termWarned map[string]bool
	// resuming: `sup online` is checking ownership; agents are not prompted
	// and nothing is dispatched until it finishes
	resuming     bool
	qaAsked      map[string]time.Time // last per-milestone completion check (qa.go)
	qaFullWarned bool                 // told that the whole project's open issues cannot be counted
	// offlineGen counts `sup offline` calls: a `sup online` that started
	// before one gives up (St.OwnerWait holds what it could not confirm).
	offlineGen  int
	coordSeen   bool
	coordSince  time.Time
	coordPane   string
	coordKind   string
	coordHash   string
	coordStable time.Time // since when the coordinator screen is unchanged
	// why messages that should wake the coordinator are not going out ("" =
	// nothing held), since when, and the reason last logged
	holdWhy    string
	holdSince  time.Time
	holdLogged string
	spawning   int
	// retroSpawns: the spawns among them that start a retro (no team work)
	retroSpawns map[string]bool
	kick        chan struct{}
	lastIssues  []tracker.Issue
	lastOpen    []OpenIssue // every open issue and its class (classifyOpen)
	// depsOff: dependencies could not be read at all (the CLI, the server or
	// the token); until depsRetry later only the ones read before are
	// waited for. depFailed: the issues whose read failed since the last
	// one that worked, and since when.
	depsOff       time.Time
	depFailed     map[string]bool
	depFailedFrom time.Time
	depReadable   int // queued issues whose dependencies are to be read (checkDeps)
	// roleWaitLogged: needs per role last logged as held by its cap
	roleWaitLogged map[string]int
	depBadControl  map[string]bool // issues a control read failed on: not asked again until they read
	lastPRs        []tracker.PR
	trackerOK      bool
	lastCap        capacity.Decision
	lastSample     capacity.Sample
	screenCheck    map[string]time.Time
	notifyErr      string
	gateReason     string // last machine-wide admission refusal
	saveErr        error  // latest state save failure
	saveWarned     bool
	login          string // issue tracker account (claims, assignees)
	codeLogin      string // code host account (PR authors); differs for Jira + a code host
	draining       bool   // upgrade in progress: no new spawns
}

// notify sends a herdr notification to the human; failures are logged and
// surfaced in `sup status` (herdr toasts are off by default: [ui.toast] delivery).
func (e *Engine) notify(ctx context.Context, title, body string) error {
	err := e.Herdr.Notify(ctx, title, body, "request")
	if err != nil {
		e.notifyErr = err.Error()
		e.logf("NOTIFY FAILED (%v): %s: %s", err, title, body)
	} else {
		e.notifyErr = ""
	}
	return err
}

func New(cfg *config.Config, st *state.State, rs map[string]*roles.Role, tr tracker.Tracker, hd Herdr, wt Worktrees) *Engine {
	return &Engine{
		Cfg: cfg, St: st, Book: state.NewBook(""), Roles: rs, Tracker: tr, Herdr: hd, WT: wt,
		Sample: capacity.Now, Now: time.Now, Log: log.New(os.Stderr, "", log.LstdFlags),
		kick: make(chan struct{}, 1), screenCheck: map[string]time.Time{}, CPU: proc.TreeCPU,
		conflictLog: map[string]string{}, conflictTried: map[string]string{},
	}
}

func (e *Engine) logf(format string, args ...any) { e.Log.Printf(format, args...) }

// save writes the state. A failure is remembered (SaveErr) so commands can
// say their change is not durable yet, and the coordinator hears it once;
// every later save (Poll saves each tick) retries. Caller holds e.mu.
func (e *Engine) save() {
	e.saveWith(errors.Join(e.St.Save(), e.Book.Save()))
}

func (e *Engine) forceSave() {
	e.saveWith(errors.Join(e.St.ForceSave(), e.Book.ForceSave()))
}

func (e *Engine) saveWith(err error) {
	e.saveErr = err
	if err == nil {
		if e.saveWarned {
			e.saveWarned = false
			e.logf("state saved again")
		}
		e.startRemovals() // their records are on disk now
		return
	}
	e.logf("state save: %v", err)
	if !e.saveWarned {
		e.saveWarned = true
		e.msg(state.MsgFailed, "supervisor", "", fmt.Sprintf("Saving the supervisor state failed: %v. Changes since then live only in memory and are lost if the daemon restarts. "+
			"Free disk space or fix the permissions of .supervisor/; the supervisor keeps retrying.", err), true)
		_ = e.notify(context.Background(), fmt.Sprintf("[%s] supervisor state not saved", e.Cfg.Team), err.Error())
	}
}

// SetCoordinator switches the running daemon to the coordinator `sup start`
// or `sup up` set up (rec: its name, where it runs, and whether sup may
// start it again); messages not yet delivered go to it.
func (e *Engine) SetCoordinator(rec state.CoordRecord) (string, error) {
	if rec.Name == "" {
		return "", fmt.Errorf("no coordinator name given")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.coordRestart != "" {
		return "", fmt.Errorf("a coordinator restart is in progress (%s)", e.coordRestart)
	}
	defer e.save()
	old := e.St.Coord.Name
	e.St.Coord = rec
	e.coordStatus, e.coordSeen, e.coordPane, e.coordKind = "", false, "", ""
	e.logf("coordinator %q -> %q", old, rec.Name)
	e.Kick()
	return fmt.Sprintf("daemon now uses coordinator %s (was %q)", rec.Name, old), nil
}

// teamWorkspace is the herdr workspace the team's tabs go in, asked from
// herdr now (its ids are handed out again, so none is kept): the
// coordinator's, else the one the daemon runs in; "" when neither is found.
func (e *Engine) teamWorkspace(ctx context.Context, coordinator string) string {
	if coordinator != "" {
		// (herdr also takes a pane id there: only the agent of that name counts)
		if ha, err := e.Herdr.AgentGet(ctx, coordinator); err == nil && ha.Name == coordinator && ha.WorkspaceID != "" {
			return ha.WorkspaceID
		}
	}
	if e.Home.Pane != "" {
		if pn, err := e.Herdr.PaneGet(ctx, e.Home.Pane); err == nil && pn.TerminalID == e.Home.Terminal {
			return pn.WorkspaceID
		}
	}
	return ""
}

// CheckRoles renders every role file the way a spawn would.
func (e *Engine) CheckRoles() error {
	for _, n := range append(roles.Names(e.Roles), "coordinator") {
		r := e.Roles[n]
		if r == nil {
			continue
		}
		if _, err := r.Render(e.vars(e.Cfg.Team+"-check", n, nil)); err != nil {
			return err
		}
	}
	return nil
}

// Notify is a deduplicated FYI to the coordinator (key: once per remind period).
func (e *Engine) Notify(key, text string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.notice(key, e.Cfg.Timing.Remind.Duration, state.MsgFailed, "", text, true)
	e.save()
}

// Authenticate checks that a worker request comes from that worker: its
// token must match. Agents started by an older sup have no token and are
// accepted as before. This keeps agents from reporting as each other by
// mistake; it is no boundary against a process of the same OS user, which
// can read the state file.
func (e *Engine) Authenticate(agent, token string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	a := e.St.Agents[agent]
	if a == nil || a.Token == "" || a.Token == token {
		return nil // unknown agents are rejected by the command itself
	}
	return fmt.Errorf("identity check failed: this request does not come from %s (SUP_TOKEN mismatch). Report only as yourself", agent)
}

// IsWorker reports whether name is one of this team's worker agents.
func (e *Engine) IsWorker(name string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.St.Agents[name] != nil
}

// SaveErr is the error of the latest state save (nil when it worked).
func (e *Engine) SaveErr() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.saveErr
}

// Kick schedules a reconcile pass soon.
func (e *Engine) Kick() {
	select {
	case e.kick <- struct{}{}:
	default:
	}
}

// positive guards a ticker interval (time.NewTicker panics on d <= 0).
func positive(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// Wait blocks until in-flight spawns finish (tests).
func (e *Engine) Wait() { e.wg.Wait() }

// Run drives the poll and reconcile loops until ctx ends.
func (e *Engine) Run(ctx context.Context) {
	poll := time.NewTicker(positive(e.Cfg.Timing.Poll.Duration, 3*time.Second))
	rec := time.NewTicker(positive(e.Cfg.Timing.Reconcile.Duration, 30*time.Second))
	defer poll.Stop()
	defer rec.Stop()
	tick := func() {
		if e.AfterTick != nil {
			e.AfterTick()
		}
	}
	e.Reconcile(ctx)
	tick()
	for {
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
			e.Poll(ctx)
		case <-rec.C:
			e.Reconcile(ctx)
			e.ClaimChecks(ctx)
			e.Heartbeats(ctx)
		case <-e.kick:
			e.Reconcile(ctx)
		}
		tick()
	}
}

// ---- messages ----

func (e *Engine) msg(kind, from, itemID, text string, needsReply bool) *state.Message {
	m := e.St.AddMessage(&state.Message{Kind: kind, From: from, ItemID: itemID, Text: text, NeedsReply: needsReply, Created: e.Now()})
	e.logf("msg #%d %s from=%s item=%s: %s", m.ID, kind, from, itemID, oneLine(text, 200))
	return m
}

// notice sends a deduplicated message at most once per interval.
// It returns the message, or nil when it was suppressed.
func (e *Engine) notice(key string, every time.Duration, kind, itemID, text string, needsReply bool) *state.Message {
	if t, ok := e.St.Notices[key]; ok && (every == 0 || e.Now().Sub(t) < every) {
		return nil
	}
	e.St.Notices[key] = e.Now()
	return e.msg(kind, "supervisor", itemID, text, needsReply)
}

// msgNow sends an FYI the coordinator has to act on: it is not held back
// for the next batch (see timing.fyi_batch).
func (e *Engine) msgNow(from, itemID, text string) *state.Message {
	m := e.msg(state.MsgFYI, from, itemID, text, false)
	m.Immediate = true
	return m
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return cutAt(s, n) + "…"
	}
	return s
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return cutAt(s, n) + "\n…(truncated; see `sup inbox`)"
}

// cutAt: s cut to at most n bytes, back to the start of a character, so a
// multi-byte one (CJK titles) is never split.
func cutAt(s string, n int) string {
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// screenTail keeps the last n non-blank lines.
func screenTail(s string, n int) string {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, strings.TrimRight(l, " "))
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// ---- lookups ----

func (e *Engine) itemOf(a *state.Agent) *state.Item {
	if a == nil || a.ItemID == "" {
		return nil
	}
	return e.St.Items[a.ItemID]
}

func (e *Engine) itemLabel(it *state.Item) string {
	if it == nil {
		return ""
	}
	switch it.Kind {
	case state.KindIssue:
		s := "issue #" + it.Key
		if it.Title != "" {
			s += fmt.Sprintf(" %q", oneLine(it.Title, 80))
		}
		if it.PR > 0 {
			s += fmt.Sprintf(" / PR #%d", it.PR)
		}
		return s
	case state.KindPR:
		return fmt.Sprintf("PR #%d %q", it.PR, oneLine(it.Title, 80))
	default:
		return fmt.Sprintf("task %s %q", it.Key, oneLine(it.Task, 80))
	}
}

// vars for an agent working on it (nil: none in particular).
func (e *Engine) vars(agent, role string, it *state.Item) roles.Vars {
	ih := tracker.Inline(e.Tracker.Name())
	base := e.baseOf(it)
	qaAll, qaMS, qaNew := tracker.QACommands(e.Tracker.Name(), base)
	labelAdd, labelCreate := tracker.Labels(e.Tracker.Name())
	ref := "<item>"
	if it != nil {
		ref = it.ID
	}
	return roles.Vars{
		Images:     tracker.Images(e.Tracker.Name(), ref),
		RoleLabels: e.Cfg.Policy.RoleLabels(e.hasRole), LabelAdd: labelAdd, LabelCreate: labelCreate,
		DepAdd: tracker.Deps(e.Tracker.Name()), ParkLabel: e.Cfg.Tracker.ParkLabel(),
		IssueBranch: tracker.IssueBranches(e.Tracker.Name()), Bases: e.basesText(),
		QAListAll: qaAll, QAListMilestone: qaMS, QANewIssue: qaNew,
		InlinePost: ih.Post, InlineList: ih.List, InlineReply: ih.Reply, NewIssue: tracker.NewIssue(e.Tracker.Name(), base), MergeCmd: tracker.MergeCmd(e.Tracker.Name()), IssueRef: IssueRefFormat(e.Tracker.Name()),
		FullTestLabels: backticked(e.Cfg.Policy.FullTestLabels), CoverageTarget: e.Cfg.Policy.CoverageTarget,
		Team: e.Cfg.Team, Agent: agent, Role: role, Repo: e.Cfg.Root, Sup: e.SupBin,
		Tracker: e.Tracker.Name(), IssueCmd: e.Tracker.IssueCmd(), PRCmd: e.Tracker.PRCmd(),
		BaseBranch: base, BaseRef: e.baseRefOf(it), MaxRounds: e.Cfg.Limits.MaxReviewRounds,
	}
}

// prompt sends text to a worker and marks it as expected to report.
func (e *Engine) prompt(ctx context.Context, a *state.Agent, text string) error {
	if err := e.Herdr.AgentPrompt(ctx, a.Name, text); err != nil {
		e.logf("prompt %s: %v", a.Name, err)
		return err
	}
	a.Expecting = true
	a.LastPrompt = e.Now()
	a.Nudges = 0
	a.StallAlerted = false
	return nil
}

// ---- status / snapshot ----

type AgentView struct {
	Name     string `json:"name"`
	Role     string `json:"role"`
	Status   string `json:"status"`
	Since    string `json:"since"`
	Pane     string `json:"pane"`
	Item     string `json:"item,omitempty"`
	Waiting  string `json:"waiting,omitempty"`
	Worktree string `json:"worktree,omitempty"`
	CLI      string `json:"cli,omitempty"`
	Model    string `json:"model,omitempty"`
	Effort   string `json:"effort,omitempty"`
}

type ItemView struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Role     string `json:"role"`
	Phase    string `json:"phase"`
	Worker   string `json:"worker,omitempty"`
	Reviewer string `json:"reviewer,omitempty"`
	Rounds   int    `json:"rounds,omitempty"`
	Held     string `json:"held,omitempty"`
}

type Status struct {
	Team        string            `json:"team"`
	Tracker     string            `json:"tracker"`
	TrackerOK   bool              `json:"tracker_ok"`
	Paused      bool              `json:"paused"`
	Coordinator string            `json:"coordinator"`
	CoordStatus string            `json:"coordinator_status"`
	Capacity    capacity.Decision `json:"capacity"`
	Agents      []AgentView       `json:"agents"`
	Items       []ItemView        `json:"items"`
	Open        []*state.Message  `json:"open_messages"`
	Counts      map[string]int    `json:"counts"`
	NotifyError string            `json:"notify_error,omitempty"`
	ConfigWarn  []string          `json:"config_warnings,omitempty"`
	GateReason  string            `json:"gate_reason,omitempty"`
	// CoordRestart: the step of a running coordinator restart
	CoordRestart string `json:"coordinator_restart,omitempty"`
	// DeliveryHold: why waiting messages are not reaching the coordinator,
	// and since when
	DeliveryHold      string     `json:"delivery_hold,omitempty"`
	DeliveryHoldSince *time.Time `json:"delivery_hold_since,omitempty"`
	// OfflineSince is set while the team is offline (`sup offline`)
	OfflineSince *time.Time `json:"offline_since,omitempty"`
	// Unworked: open issues nobody works on, and why
	Unworked []OpenIssue `json:"unworked,omitempty"`
	// Roles: agents per role against its max_agents, for the roles that have
	// a cap, agents or work waiting for the cap
	Roles []RoleUse `json:"roles,omitempty"`
}

type RoleUse struct {
	Role    string `json:"role"`
	Running int    `json:"running"`
	Max     int    `json:"max"`               // 0 = no cap
	Waiting int    `json:"waiting,omitempty"` // needs held back by the cap
}

// roleUse is the Status view of the role caps. Caller holds e.mu.
func (e *Engine) roleUse() []RoleUse {
	use := map[string]*RoleUse{}
	get := func(role string) *RoleUse {
		if use[role] == nil {
			use[role] = &RoleUse{Role: role, Max: e.Cfg.RoleCap(role)}
		}
		return use[role]
	}
	for role := range e.Cfg.Roles {
		if e.Cfg.RoleCap(role) > 0 && e.Roles[role] != nil && role != "coordinator" {
			get(role) // ([roles.default] and [roles.coordinator] cap nothing: see configWarnings)
		}
	}
	for _, a := range e.St.Agents {
		get(a.Role).Running++
	}
	if !e.offlineLocked() {
		_, capped := e.roleWaits()
		for _, nd := range capped {
			get(nd.role).Waiting++
		}
	}
	out := make([]RoleUse, 0, len(use))
	for _, role := range slices.Sorted(maps.Keys(use)) {
		out = append(out, *use[role])
	}
	return out
}

func (e *Engine) Status() Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.Now()
	s := Status{Team: e.Cfg.Team, Tracker: e.Tracker.Name(), TrackerOK: e.trackerOK, Paused: e.St.Paused,
		Coordinator: e.St.Coord.Name, CoordStatus: e.coordStatus, Counts: map[string]int{}, NotifyError: e.notifyErr, GateReason: e.gateReason,
		ConfigWarn: e.configWarnings(), CoordRestart: e.coordRestart, DeliveryHold: e.holdWhy}
	if e.holdWhy != "" {
		t := e.holdSince
		s.DeliveryHoldSince = &t
	}
	s.Roles = e.roleUse()
	l := e.Cfg.Limits
	s.Capacity = capacity.Decide(e.lastSample, capacity.Limits{MaxAgents: l.MaxAgents, MaxLoad: l.MaxLoad, MaxMem: l.MaxMem, AgentMemMB: l.AgentMemMB}, len(e.St.Agents))
	for _, a := range e.St.SortedAgents() {
		v := AgentView{Name: a.Name, Role: a.Role, Status: a.Status, Pane: a.PaneID, Item: a.ItemID, Worktree: a.Worktree, CLI: a.Kind, Model: modelLabel(a.Model), Effort: modelLabel(a.Effort),
			Since: now.Sub(a.StatusSince).Round(time.Second).String()}
		if !a.Ready {
			v.Status = "starting"
		}
		if a.Expecting {
			v.Waiting = "report"
		}
		if e.St.OwnerWait[a.ItemID] {
			v.Waiting = "owner check" // prompts held since `sup online` until its claim is confirmed
		}
		s.Agents = append(s.Agents, v)
	}
	if e.St.Offline {
		t := e.St.OfflineSince
		s.OfflineSince = &t
	}
	for _, it := range e.St.SortedItems() {
		s.Counts[it.Phase]++
		if it.Phase == state.PhaseDone {
			continue
		}
		v := ItemView{ID: it.ID, Label: e.itemLabel(it), Role: it.Role, Phase: it.Phase, Worker: it.Worker, Reviewer: it.Reviewer, Rounds: it.Rounds}
		if it.Held {
			v.Held = it.HeldWhy
			if v.Held == "" {
				v.Held = "held"
			}
		} else if reviewable(it) {
			if why := e.reviewWait(it); why != "" {
				v.Held = "review waits: " + why
			}
		}
		s.Items = append(s.Items, v)
	}
	s.Open = e.St.OpenMessagesCopy()
	sort.Slice(s.Open, func(i, j int) bool { return s.Open[i].ID < s.Open[j].ID })
	for _, o := range e.lastOpen {
		if o.Class != openWorking && o.Class != openQueued {
			s.Unworked = append(s.Unworked, o)
		}
	}
	return s
}

// Recover cleans up after a daemon restart: half-started spawns are discarded
// (their items go back to the queue); live agents are re-validated by Poll.
func (e *Engine) Recover(ctx context.Context) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	for _, a := range e.St.SortedAgents() {
		if a.Ready {
			continue
		}
		e.logf("recover: discarding half-started agent %s", a.Name)
		e.closePane(ctx, a.Name, a.PaneID, a.Terminal)
		if it := e.itemOf(a); it != nil {
			if it.Worker == a.Name {
				it.Worker = ""
				if it.Phase == state.PhaseWorking && it.PR == 0 {
					it.Phase = state.PhaseQueued
				}
			}
			if it.Reviewer == a.Name {
				it.Reviewer = ""
				if it.Phase == state.PhaseReviewing {
					it.Phase = state.PhasePROpen
				}
			}
		}
		delete(e.St.Agents, a.Name)
	}
}

// TeamInfo is this team's entry for the machine-wide registry (`sup ls`).
func (e *Engine) TeamInfo() registry.Team {
	e.mu.Lock()
	defer e.mu.Unlock()
	t := registry.Team{
		Team: e.Cfg.Team, Repo: e.Cfg.Root, Socket: e.Socket, PID: os.Getpid(), Updated: e.Now(),
		Priority: e.Priority, Items: map[string]int{}, Coordinator: e.St.Coord.Name, CoordStatus: e.coordStatus,
		Tracker: e.Tracker.Name(), TrackerOK: e.trackerOK, Paused: e.St.Paused, GateReason: e.gateReason,
		Instance: e.St.Instance, Host: e.Host, Offline: e.St.Offline,
	}
	for _, a := range e.St.Agents {
		if a.Ready && a.ItemID != "" {
			t.Working = append(t.Working, a.ItemID)
		}
		// starting agents count once they passed the gate (before that the
		// gate's own reservations cover them)
		if a.Ready || a.Admitted {
			t.Agents++
		}
	}
	if !e.offlineLocked() {
		// offline nothing is dispatched: nothing is waiting for a slot (nor
		// is what waits for its dependencies or its role's cap)
		t.Pending, _ = e.roleWaits()
	}
	for _, it := range e.St.Items {
		if it.Active() {
			t.Items[it.Phase]++
		}
	}
	for _, m := range e.St.OpenMessages() {
		if m.Escalated {
			t.Escalated++
		} else if m.NeedsReply {
			t.NeedsReply++
		}
	}
	return t
}

// Quiesce stops new spawns and waits for in-flight ones, then saves state.
// Used before the daemon re-execs itself.
// It returns the final save's error: state that could not be written must
// not be lost to an exec.
func (e *Engine) Quiesce() error {
	e.mu.Lock()
	if e.coordRestart != "" {
		// it may take many minutes (idle wait, exit, upgrade command):
		// draining meanwhile would stop all dispatch for that long
		step := e.coordRestart
		e.mu.Unlock()
		return fmt.Errorf("%w (%s)", ErrCoordRestart, step)
	}
	e.draining = true
	e.mu.Unlock()
	e.wg.Wait()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.forceSave()
	return e.saveErr
}

// ErrCoordRestart: Quiesce refused because a coordinator restart is under
// way; try again once CoordRestarting says it is over. Nothing was drained.
var ErrCoordRestart = errors.New("a coordinator restart is under way")

// CoordRestarting reports whether `sup coordinator restart` is running.
func (e *Engine) CoordRestarting() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.coordRestart != ""
}

// Resume undoes Quiesce (e.g. when exec failed).
func (e *Engine) Resume() {
	e.mu.Lock()
	e.draining = false
	e.mu.Unlock()
}

func backticked(xs []string) string {
	var out []string
	for _, x := range xs {
		out = append(out, "`"+x+"`")
	}
	if len(out) == 0 {
		return "(none configured)"
	}
	return strings.Join(out, ", ")
}
