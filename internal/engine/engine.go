package engine

import (
	"cmp"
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

	"github.com/shaunlee/herdr-supervisor/internal/capacity"
	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/gitwt"
	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/proc"
	"github.com/shaunlee/herdr-supervisor/internal/registry"
	"github.com/shaunlee/herdr-supervisor/internal/roles"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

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

type Worktrees interface {
	BaseBranch() string
	BaseRef() string
	BaseRefOf(branch string) string
	FetchBranch(ctx context.Context, branch string) error
	Head(ctx context.Context, path string) (string, error)
	SyncBase(ctx context.Context) (string, error)
	Branch(ctx context.Context, name, branch, base string) (string, error)
	Detached(ctx context.Context, name, headRef string) (string, error)
	Path(name string) string
	PRHead(ctx context.Context, name string, number int, headRef, sha string) (string, error)
	List(ctx context.Context) (map[string]string, error)
	RemoveSafely(ctx context.Context, path, branch string, delBranch bool, mergedSHA string) (gitwt.Removal, error)
	PurgeAttic(ctx context.Context) (gone []string, kept map[string]string, err error)
	DeleteRemoteBranch(ctx context.Context, branch, sha string) error
	HasCommit(ctx context.Context, path, sha string) (bool, error)
	ChangedLines(ctx context.Context, from, to, path string) ([][2]int, error)
	MergeBase(ctx context.Context, a, b string) (string, error)
	Conflicts(ctx context.Context, base, head string) (baseSHA string, files []string, err error)
	FetchBase(ctx context.Context) (string, error)
	PRCommit(ctx context.Context, number int, headRef, sha string) (string, error)
}

type Engine struct {
	mu, spawnMu                                           sync.Mutex
	wg                                                    sync.WaitGroup
	removing, retroSpawns, depFailed, newCheckouts        map[string]bool
	depBadControl                                         map[string]bool
	removeQueue                                           []state.Leftover
	lastBaseSync, lastWhoami, lastSweep, lastConflictScan time.Time
	coordSince, coordStable, holdSince, depsOff           time.Time
	depFailedFrom                                         time.Time
	roleWaitLogged                                        map[string]int
	owners                                                map[string]*ownerRecord
	ownerTicket                                           int
	prTried                                               map[int]int
	prClaiming                                            map[string]bool
	sweeping, baseSyncDue, baseSyncing, conflictDue       bool
	conflictScanning, resuming, qaFullWarned, coordSeen   bool
	trackerOK, saveWarned, draining                       bool
	baseSkip, coordStatus, coordRestart, coordPane        string
	coordKind, coordHash, holdWhy, holdLogged             string
	notifyErr, gateReason, login, codeLogin               string
	conflictLog, conflictTried                            map[string]string
	coordDoubt                                            coordDoubt
	qaAsked, screenCheck, agentDoubt                      map[string]time.Time
	offlineGen, spawning, depReadable                     int
	kick                                                  chan struct{}
	lastIssues                                            []tracker.Issue
	lastOpen                                              []OpenIssue
	lastPRs                                               []tracker.PR
	lastCap                                               capacity.Decision
	lastSample                                            capacity.Sample
	saveErr                                               error

	Cfg         *config.Config
	St          *state.State
	Book        *state.Book
	Roles       map[string]*roles.Role
	Tracker     tracker.Tracker
	Herdr       Herdr
	WT          Worktrees
	Sample      capacity.Sampler
	Now         func() time.Time
	Log         *log.Logger
	Admit       func() (bool, string, error)
	HasChildren func(pid int) (bool, error)
	// CoordLock fails while `sup start` starts the coordinator. Nil: no lock.
	CoordLock func() (unlock func(), err error)
	Started   func(pid int) (string, error)
	AfterTick func()
	Teams     func() []registry.Team
	Host      string
	CPU       func(rootPID int) (time.Duration, error)
	Priority  int
	SupBin    string
	Socket    string
	Home      struct{ Pane, Terminal string }
}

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
		kick: make(chan struct{}, 1), screenCheck: map[string]time.Time{}, CPU: proc.TreeCPU, Started: proc.Started,
		conflictLog: map[string]string{}, conflictTried: map[string]string{},
	}
}

func (e *Engine) logf(format string, args ...any) { e.Log.Printf(format, args...) }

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
		e.startRemovals()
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
	e.St.Coord, e.coordStatus, e.coordSeen, e.coordPane, e.coordKind = rec, "", false, "", ""
	e.coordDoubt = coordDoubt{}
	e.logf("coordinator %q -> %q", old, rec.Name)
	e.Kick()
	return fmt.Sprintf("daemon now uses coordinator %s (was %q)", rec.Name, old), nil
}

func (e *Engine) teamWorkspace(ctx context.Context, coordinator string) string {
	if coordinator != "" {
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

func (e *Engine) CheckRoles() error {
	for _, n := range append(roles.Names(e.Roles), "coordinator") {
		if r := e.Roles[n]; r != nil {
			if _, err := r.Render(e.vars(e.Cfg.Team+"-check", n, nil)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *Engine) Notify(key, text string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.notice(key, e.Cfg.Timing.Remind.Duration, state.MsgFailed, "", text, true)
	e.save()
}

func (e *Engine) Authenticate(agent, token string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if a := e.St.Agents[agent]; a == nil || a.Token == "" || a.Token == token {
		return nil
	}
	return fmt.Errorf("identity check failed: this request does not come from %s (SUP_TOKEN mismatch). Report only as yourself", agent)
}

func (e *Engine) IsWorker(name string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.St.Agents[name] != nil
}

func (e *Engine) SaveErr() error { e.mu.Lock(); defer e.mu.Unlock(); return e.saveErr }
func (e *Engine) Kick() {
	select {
	case e.kick <- struct{}{}:
	default:
	}
}
func (e *Engine) Wait() { e.wg.Wait() }

func positive(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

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

func (e *Engine) msg(kind, from, itemID, text string, needsReply bool) *state.Message {
	m := e.St.AddMessage(&state.Message{Kind: kind, From: from, ItemID: itemID, Text: text, NeedsReply: needsReply, Created: e.Now()})
	e.logf("msg #%d %s from=%s item=%s: %s", m.ID, kind, from, itemID, oneLine(text, 200))
	return m
}

func (e *Engine) notice(key string, every time.Duration, kind, itemID, text string, needsReply bool) *state.Message {
	if t, ok := e.St.Notices[key]; ok && (every == 0 || e.Now().Sub(t) < every) {
		return nil
	}
	e.St.Notices[key] = e.Now()
	return e.msg(kind, "supervisor", itemID, text, needsReply)
}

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

func cutAt(s string, n int) string {
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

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

func (e *Engine) vars(agent, role string, it *state.Item) roles.Vars {
	name, base := e.Tracker.Name(), e.baseOf(it)
	ih := tracker.Inline(name)
	qaAll, qaMS, qaNew := tracker.QACommands(name, base)
	labelAdd, labelCreate := tracker.Labels(name)
	ref := "<item>"
	if it != nil {
		ref = it.ID
	}
	return roles.Vars{
		Images: tracker.Images(name, ref), RoleLabels: e.Cfg.Policy.RoleLabels(e.hasRole), LabelAdd: labelAdd, LabelCreate: labelCreate,
		DepAdd: tracker.Deps(name), ParkLabel: e.Cfg.Tracker.ParkLabel(), IssueBranch: tracker.IssueBranches(name), Bases: e.basesText(),
		QAListAll: qaAll, QAListMilestone: qaMS, QANewIssue: qaNew,
		InlinePost: ih.Post, InlineList: ih.List, InlineReply: ih.Reply, NewIssue: tracker.NewIssue(name, base), MergeCmd: tracker.MergeCmd(name), IssueRef: IssueRefFormat(name),
		FullTestLabels: backticked(e.Cfg.Policy.FullTestLabels), CoverageTarget: e.Cfg.Policy.CoverageTarget,
		Team: e.Cfg.Team, Agent: agent, Role: role, Repo: e.Cfg.Root, Sup: e.SupBin,
		Tracker: name, IssueCmd: e.Tracker.IssueCmd(), PRCmd: e.Tracker.PRCmd(),
		BaseBranch: base, BaseRef: e.baseRefOf(it), MaxRounds: e.Cfg.Limits.MaxReviewRounds,
	}
}

func (e *Engine) prompt(ctx context.Context, a *state.Agent, text string) error {
	_, err := e.reach(ctx, a)
	if err == nil {
		err = e.Herdr.AgentPrompt(ctx, a.Name, text)
	}
	if err != nil {
		e.logf("prompt %s: %v", a.Name, err)
		return err
	}
	a.Expecting, a.LastPrompt, a.Nudges, a.StallAlerted = true, e.Now(), 0, false
	return nil
}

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
	Team              string            `json:"team"`
	Tracker           string            `json:"tracker"`
	TrackerOK         bool              `json:"tracker_ok"`
	Paused            bool              `json:"paused"`
	Coordinator       string            `json:"coordinator"`
	CoordStatus       string            `json:"coordinator_status"`
	Capacity          capacity.Decision `json:"capacity"`
	Agents            []AgentView       `json:"agents"`
	Items             []ItemView        `json:"items"`
	Open              []*state.Message  `json:"open_messages"`
	Counts            map[string]int    `json:"counts"`
	NotifyError       string            `json:"notify_error,omitempty"`
	ConfigWarn        []string          `json:"config_warnings,omitempty"`
	GateReason        string            `json:"gate_reason,omitempty"`
	CoordRestart      string            `json:"coordinator_restart,omitempty"`
	DeliveryHold      string            `json:"delivery_hold,omitempty"`
	DeliveryHoldSince *time.Time        `json:"delivery_hold_since,omitempty"`
	OfflineSince      *time.Time        `json:"offline_since,omitempty"`
	Unworked          []OpenIssue       `json:"unworked,omitempty"`
	Roles             []RoleUse         `json:"roles,omitempty"`
}

type RoleUse struct {
	Role    string `json:"role"`
	Running int    `json:"running"`
	Max     int    `json:"max"`
	Waiting int    `json:"waiting,omitempty"`
}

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
			get(role)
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
	now, l := e.Now(), e.Cfg.Limits
	s := Status{Team: e.Cfg.Team, Tracker: e.Tracker.Name(), TrackerOK: e.trackerOK, Paused: e.St.Paused,
		Coordinator: e.St.Coord.Name, CoordStatus: e.coordStatus, Counts: map[string]int{}, NotifyError: e.notifyErr, GateReason: e.gateReason,
		ConfigWarn: e.configWarnings(), CoordRestart: e.coordRestart, DeliveryHold: e.holdWhy, Roles: e.roleUse(),
		Capacity: capacity.Decide(e.lastSample, capacity.Limits{MaxAgents: l.MaxAgents, MaxLoad: l.MaxLoad, MaxMem: l.MaxMem, AgentMemMB: l.AgentMemMB}, len(e.St.Agents))}
	if e.holdWhy != "" {
		t := e.holdSince
		s.DeliveryHoldSince = &t
	}
	if e.St.Offline {
		t := e.St.OfflineSince
		s.OfflineSince = &t
	}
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
			v.Waiting = "owner check"
		}
		s.Agents = append(s.Agents, v)
	}
	for _, it := range e.St.SortedItems() {
		s.Counts[it.Phase]++
		if it.Phase == state.PhaseDone {
			continue
		}
		v := ItemView{ID: it.ID, Label: e.itemLabel(it), Role: it.Role, Phase: it.Phase, Worker: it.Worker, Reviewer: it.Reviewer, Rounds: it.Rounds}
		if it.Held {
			v.Held = cmp.Or(it.HeldWhy, "held")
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

func (e *Engine) Recover(ctx context.Context) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	for i, l := range e.St.Leftovers {
		e.St.Leftovers[i] = e.holdOlder(ctx, l)
	}
	for _, a := range e.St.SortedAgents() {
		if a.Ready {
			continue
		}
		e.logf("recover: discarding half-started agent %s", a.Name)
		e.closePane(ctx, e.paneOf(a))
		e.leaveBehind(cmp.Or(e.itemLabel(e.itemOf(a)), a.Name), a.Name) // it may have had its prompt already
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
		if a.Ready || a.Admitted {
			t.Agents++
		}
	}
	if !e.offlineLocked() {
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

func (e *Engine) Quiesce() error {
	e.mu.Lock()
	if e.coordRestart != "" {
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

var ErrCoordRestart = errors.New("a coordinator restart is under way")

func (e *Engine) CoordRestarting() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.coordRestart != ""
}

func (e *Engine) Resume() { e.mu.Lock(); e.draining = false; e.mu.Unlock() }

func backticked(xs []string) string {
	if len(xs) == 0 {
		return "(none configured)"
	}
	return "`" + strings.Join(xs, "`, `") + "`"
}
