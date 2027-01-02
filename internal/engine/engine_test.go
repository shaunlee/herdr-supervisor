package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/capacity"
	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/gitwt"
	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/registry"
	"github.com/shaunlee/herdr-supervisor/internal/roles"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// ---- fakes ----

type fakeHerdr struct {
	mu            sync.Mutex
	n             int
	panes         map[string]herdr.Pane
	agents        map[string]*herdr.Agent // by name
	screens       map[string]string       // pane -> visible
	prompts       map[string][]string     // target -> texts
	keys          map[string][][]string
	closed        []string
	tabs          map[string]string // tab id -> label
	notes         []string
	tabWS         []string                     // the workspace of each tab created
	notifyErr     error                        // Notify fails with it (toasts off)
	startArgs     map[string][]string          // launch args per agent
	startStatus   string                       // agent status right after start (default idle)
	startErr      error                        // refuses every AgentStart
	defaultScreen string                       // screen of newly started agents
	onStart       func(name string)            // runs after an agent starts (outside the lock)
	onPrompt      func(t, text string)         // runs after a prompt is accepted (outside the lock)
	quitOn        string                       // a prompt with this text makes the agent quit (e.g. "/exit")
	runs          map[string][]string          // pane -> commands typed with PaneRun
	upgradeExit   string                       // exit code the fake upgrade command reports ("" = 0)
	notReady      map[string]int               // target -> prompts refused with agent_not_ready first
	onANSI        func()                       // runs (outside the lock) after the screen was read with colours, the last read before typing
	onNotReady    func(t string)               // runs (outside the lock) after such a refusal
	closeErr      error                        // PaneClose fails
	listOmit      map[string]bool              // agents missing from AgentList (a stale sample)
	paneEnv       map[string]map[string]string // pane -> env it was created with
	getErr        map[string]error             // AgentGet fails for these targets
	shells        map[string]int               // terminal -> shell PID
	boot          int                          // moves every process start
	onKeys        func()                       // runs under the lock after keys are sent
	hideTerminal  string                       // PaneGet reports no terminal for this pane
	noTerminal    bool                         // new panes are returned without their terminal
	beforeRename  func(pane string)            // both run outside the lock
	afterRename   func(pane string)
	paneErr       map[string]error // PaneGet fails for these panes
	pidErr        map[string]error // PaneShellPID fails for these panes
}

func newFakeHerdr() *fakeHerdr {
	return &fakeHerdr{panes: map[string]herdr.Pane{}, agents: map[string]*herdr.Agent{}, screens: map[string]string{},
		prompts: map[string][]string{}, keys: map[string][][]string{}, tabs: map[string]string{}}
}

func (f *fakeHerdr) AgentList(ctx context.Context) ([]herdr.Agent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []herdr.Agent
	for _, a := range f.agents {
		if !f.listOmit[a.Name] {
			out = append(out, *a)
		}
	}
	return out, nil
}
func (f *fakeHerdr) AgentGet(ctx context.Context, t string) (herdr.Agent, error) {
	f.mu.Lock()
	gerr := f.getErr[t]
	f.mu.Unlock()
	if gerr != nil {
		return herdr.Agent{}, gerr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if a := f.find(t); a != nil {
		return *a, nil
	}
	return herdr.Agent{}, &herdr.Error{Code: "agent_not_found"}
}

// find resolves a target like herdr: an agent name or a pane id.
func (f *fakeHerdr) find(t string) *herdr.Agent {
	if a, ok := f.agents[t]; ok && a.Name == t {
		return a
	}
	for _, a := range f.agents {
		if a.PaneID == t {
			return a
		}
	}
	return nil
}

func (f *fakeHerdr) AgentRename(ctx context.Context, t, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.find(t)
	if a == nil {
		return &herdr.Error{Code: "agent_not_found"}
	}
	for k, v := range f.agents {
		if v == a {
			delete(f.agents, k)
		}
	}
	a.Name = name
	f.agents[name] = a
	return nil
}

func (f *fakeHerdr) PaneRun(ctx context.Context, pane, command string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.runs == nil {
		f.runs = map[string][]string{}
	}
	f.runs[pane] = append(f.runs[pane], command)
	if m := regexp.MustCompile(`SUP-UPGRADE-([0-9a-f]+)-`).FindStringSubmatch(command); m != nil {
		code := f.upgradeExit
		if code == "" {
			code = "0"
		}
		f.screens[pane] += "\n$ " + command + "\nupgraded\nSUP-UPGRADE-" + m[1] + "-" + code + "-DONE\n"
	}
	return nil
}
func (f *fakeHerdr) AgentStart(ctx context.Context, name, kind, pane string, args []string, _ time.Duration) error {
	f.mu.Lock()
	hook := f.onStart
	defer func() {
		f.mu.Unlock()
		if hook != nil {
			hook(name)
		}
	}()
	if f.startErr != nil {
		return f.startErr
	}
	p := f.panes[pane]
	st := "idle"
	if f.startStatus != "" {
		st = f.startStatus
	}
	if f.defaultScreen != "" {
		f.screens[pane] = f.defaultScreen
	}
	f.agents[name] = &herdr.Agent{Name: name, Agent: kind, Status: st, PaneID: pane, TabID: p.TabID, WorkspaceID: "w1", TerminalID: p.TerminalID}
	if f.startArgs == nil {
		f.startArgs = map[string][]string{}
	}
	f.startArgs[name] = append([]string(nil), args...)
	return nil
}
func (f *fakeHerdr) AgentPrompt(ctx context.Context, t, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a, ok := f.agents[t]; ok && a.Status == "blocked" {
		return &herdr.Error{Code: "agent_blocked"}
	}
	if f.notReady[t] > 0 {
		f.notReady[t]--
		if hook := f.onNotReady; hook != nil {
			f.mu.Unlock()
			hook(t)
			f.mu.Lock()
		}
		return &herdr.Error{Code: "agent_not_ready"}
	}
	f.prompts[t] = append(f.prompts[t], text)
	if f.quitOn != "" && text == f.quitOn {
		if a := f.find(t); a != nil {
			for k, v := range f.agents {
				if v == a {
					delete(f.agents, k)
				}
			}
		}
	}
	if hook := f.onPrompt; hook != nil {
		f.mu.Unlock()
		hook(t, text)
		f.mu.Lock()
	}
	return nil
}

func (f *fakeHerdr) allPrompts(t string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.prompts[t]...)
}
func (f *fakeHerdr) AgentSendKeys(ctx context.Context, t string, k []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys[t] = append(f.keys[t], k)
	if f.onKeys != nil {
		f.onKeys()
	}
	return nil
}
func (f *fakeHerdr) PaneVisible(ctx context.Context, p string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.screens[p], nil
}
func (f *fakeHerdr) PaneVisibleANSI(ctx context.Context, p string) (string, error) {
	if f.onANSI != nil {
		defer f.onANSI()
	}
	return f.PaneVisible(ctx, p)
}
func (f *fakeHerdr) PaneShellPID(ctx context.Context, p string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.pidErr[p]; err != nil {
		return 0, err
	}
	return f.shellOf(f.panes[p].TerminalID), nil
}

func (f *fakeHerdr) started(pid int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fmt.Sprintf("boot %d", f.boot), nil
}

// shellOf gives every terminal a shell of its own. Caller holds f.mu.
func (f *fakeHerdr) shellOf(term string) int {
	if f.shells == nil {
		f.shells = map[string]int{}
	}
	if f.shells[term] == 0 {
		f.shells[term] = 4242 + len(f.shells)
	}
	return f.shells[term]
}
func (f *fakeHerdr) PaneRead(ctx context.Context, p string, n int) (string, error) {
	return f.PaneVisible(ctx, p)
}
func (f *fakeHerdr) PaneGet(ctx context.Context, p string) (herdr.Pane, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.paneErr[p]; err != nil {
		return herdr.Pane{}, err
	}
	if x, ok := f.panes[p]; ok {
		if p == f.hideTerminal {
			x.TerminalID = ""
		}
		return x, nil
	}
	return herdr.Pane{}, &herdr.Error{Code: "pane_not_found"}
}
func (f *fakeHerdr) PaneList(ctx context.Context, ws string) ([]herdr.Pane, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []herdr.Pane
	for _, p := range f.panes {
		out = append(out, p)
	}
	return out, nil
}
func (f *fakeHerdr) newPane(tab string) herdr.Pane {
	f.n++
	p := herdr.Pane{PaneID: fmt.Sprintf("w1:p%d", f.n), TabID: tab, WorkspaceID: "w1", TerminalID: fmt.Sprintf("term-%d", f.n)}
	f.panes[p.PaneID] = p
	return p
}
func (f *fakeHerdr) PaneSplit(ctx context.Context, target, dir, cwd string, env map[string]string, r float64) (herdr.Pane, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.panes[target]
	if !ok {
		return herdr.Pane{}, &herdr.Error{Code: "pane_not_found"}
	}
	np := f.newPane(t.TabID)
	f.recordEnv(np.PaneID, env)
	return f.asReturned(np), nil
}
func (f *fakeHerdr) PaneLayout(ctx context.Context, p string) (herdr.Layout, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.panes[p].TabID
	var l herdr.Layout
	for _, x := range f.panes {
		if x.TabID == t {
			l.Panes = append(l.Panes, herdr.LayoutPane{PaneID: x.PaneID, Rect: herdr.Rect{Width: 100, Height: 40}})
		}
	}
	return l, nil
}
func (f *fakeHerdr) PaneClose(ctx context.Context, p string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closeErr != nil {
		return f.closeErr
	}
	delete(f.panes, p)
	for n, a := range f.agents {
		if a.PaneID == p {
			delete(f.agents, n)
		}
	}
	f.closed = append(f.closed, p)
	return nil
}
func (f *fakeHerdr) PaneRename(ctx context.Context, p, l string) error {
	if f.beforeRename != nil {
		f.beforeRename(p)
	}
	if f.afterRename != nil {
		defer f.afterRename(p)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if x, ok := f.panes[p]; ok {
		x.Label = l
		f.panes[p] = x
	}
	return nil
}
func (f *fakeHerdr) TabCreate(ctx context.Context, ws, label, cwd string, env map[string]string) (herdr.Tab, herdr.Pane, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	id := fmt.Sprintf("w1:t%d", f.n)
	f.tabs[id] = label
	f.tabWS = append(f.tabWS, ws)
	np := f.newPane(id)
	f.recordEnv(np.PaneID, env)
	return herdr.Tab{TabID: id, Label: label}, f.asReturned(np), nil
}

func (f *fakeHerdr) asReturned(p herdr.Pane) herdr.Pane {
	if f.noTerminal {
		p.TerminalID = ""
	}
	return p
}

// recordEnv keeps a pane's creation env. Caller holds f.mu.
func (f *fakeHerdr) recordEnv(pane string, env map[string]string) {
	if f.paneEnv == nil {
		f.paneEnv = map[string]map[string]string{}
	}
	f.paneEnv[pane] = env
}
func (f *fakeHerdr) TabList(ctx context.Context, ws string) ([]herdr.Tab, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []herdr.Tab
	for id, label := range f.tabs {
		for _, p := range f.panes {
			if p.TabID == id {
				out = append(out, herdr.Tab{TabID: id, Label: label})
				break
			}
		}
	}
	return out, nil
}
func (f *fakeHerdr) Notify(ctx context.Context, title, body, sound string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notes = append(f.notes, title+": "+body)
	return f.notifyErr
}

func (f *fakeHerdr) setStatus(name, st string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.agents[name].Status = st
	f.agents[name].StateChangeSeq++
}
func (f *fakeHerdr) lastPrompt(t string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.prompts[t]
	if len(p) == 0 {
		return ""
	}
	return p[len(p)-1]
}
func (f *fakeHerdr) promptCount(t string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.prompts[t])
}

type fakeTracker struct {
	mu        sync.Mutex
	attach    map[string][]tracker.Attachment // "issue 5" / "pr 10" -> files held there
	attachErr map[string]error                // Attachments fails for these ("issue 5")
	issues    map[string]*tracker.Issue
	prs       map[int]*tracker.PR
	closes    []string
	hidden    map[string]bool // open issues missing from list results (list limits)
	getErr    error           // GetIssue fails (rate limit, auth blip)
	closeErr  error           // CloseIssue fails
	prErr     map[int]error   // GetPR fails for these PRs
	listErr   error           // ListOpenIssues fails (network down)
	prHidden  map[int]bool    // open PRs missing from the list (list limits)
	msErr     error           // OpenInMilestone fails
	openErr   error           // OpenIssues fails
	msHidden  map[string]int  // open issues of a milestone missing from the list (limits)
	onList    func()          // runs while ListOpenIssues reads (outside the lock)
	lists     int             // ListOpenIssues/ListOpenPRs calls
}

// claimTracker adds tracker.Claimer to fakeTracker.
type claimTracker struct {
	*fakeTracker
	login    string
	nextID   int64
	comments map[string][]tracker.Comment // "issue/1", "pr/10"
	edits    int
	editErr  error // EditComment fails
	assigned []string
	// beforeReread, if set, runs right after a comment is posted (simulate races)
	afterComment func(kind, key string)
	// beforeComment, if set, runs before a comment is posted (outside the
	// lock): a comment it posts lands first
	beforeComment func(kind, key, body string)
	failRelease   int // this many release comments fail
	// onComments, if set, runs while comments are being read (simulate races)
	onComments func(kind, key string)
	readErr    error            // Comments fails
	reads      int              // Comments calls
	assignErr  map[string]error // Assign fails for "kind/key"
	onEdit     func()           // runs after a comment edit (outside the lock)
}

func (c *claimTracker) Whoami(context.Context) (string, error) { return c.login, nil }
func (c *claimTracker) Assign(_ context.Context, kind, key string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.assignErr[kind+"/"+key]; err != nil {
		return err
	}
	c.assigned = append(c.assigned, kind+"/"+key)
	if kind == "issue" {
		if is := c.issues[key]; is != nil {
			is.Assignees = append(is.Assignees, c.login)
		}
	}
	return nil
}
func (c *claimTracker) add(kind, key, author, body string) {
	c.nextID++
	c.comments[kind+"/"+key] = append(c.comments[kind+"/"+key], tracker.Comment{ID: c.nextID, Author: author, Body: body, Created: time.Unix(1_767_225_600+c.nextID, 0)})
}
func (c *claimTracker) Comment(_ context.Context, kind, key, body string) error {
	c.mu.Lock()
	if hook := c.beforeComment; hook != nil {
		c.mu.Unlock()
		hook(kind, key, body)
		c.mu.Lock()
	}
	if c.failRelease > 0 && strings.Contains(body, "released") {
		c.failRelease--
		c.mu.Unlock()
		return fmt.Errorf("tracker: 502")
	}
	c.add(kind, key, c.login, body)
	hook := c.afterComment
	c.mu.Unlock()
	if hook != nil {
		hook(kind, key)
	}
	return nil
}
func (c *claimTracker) EditComment(_ context.Context, kind, key string, id int64, body string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.editErr != nil {
		return c.editErr
	}
	cs := c.comments[kind+"/"+key]
	for i := range cs {
		if cs[i].ID == id {
			cs[i].Body = body
			c.edits++
			if hook := c.onEdit; hook != nil {
				c.mu.Unlock()
				hook()
				c.mu.Lock()
			}
			return nil
		}
	}
	return fmt.Errorf("no comment %d", id)
}
func (c *claimTracker) Comments(_ context.Context, kind, key string) ([]tracker.Comment, error) {
	if hook := c.onComments; hook != nil {
		hook(kind, key)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads++
	if c.readErr != nil {
		return nil, c.readErr
	}
	return append([]tracker.Comment(nil), c.comments[kind+"/"+key]...), nil
}
func (c *claimTracker) claims(kind, key string) []tracker.Claim {
	cs, _ := c.Comments(context.Background(), kind, key)
	return tracker.ParseClaims(cs)
}

func withClaims(x *harness) *claimTracker {
	ct := &claimTracker{fakeTracker: x.tr, login: "shaun", comments: map[string][]tracker.Comment{}}
	x.e.Tracker = ct
	x.e.Host = "mac-a"
	return ct
}

func (t *fakeTracker) Name() string     { return "fake" }
func (t *fakeTracker) IssueCmd() string { return "fk issue" }
func (t *fakeTracker) PRCmd() string    { return "fk pr" }
func (t *fakeTracker) ListOpenIssues(context.Context) ([]tracker.Issue, error) {
	t.mu.Lock()
	hook := t.onList
	t.onList = nil
	t.mu.Unlock()
	if hook != nil {
		hook()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lists++
	if t.listErr != nil {
		return nil, t.listErr
	}
	var out []tracker.Issue
	for _, i := range t.issues {
		if i.State == "open" && !t.hidden[i.Key] {
			out = append(out, *i)
		}
	}
	return out, nil
}
func (t *fakeTracker) ListOpenPRs(context.Context) ([]tracker.PR, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lists++
	var out []tracker.PR
	for _, p := range t.prs {
		if p.State == "open" && !t.prHidden[p.Number] {
			out = append(out, *p)
		}
	}
	return out, nil
}
func (t *fakeTracker) OpenIssues(_ context.Context) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.openErr != nil {
		return 0, t.openErr
	}
	n := 0
	for _, i := range t.issues {
		if i.State == "open" { // hidden ones too: the count is not cut or filtered
			n++
		}
	}
	return n, nil
}
func (t *fakeTracker) OpenInMilestone(_ context.Context, title string) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.msErr != nil {
		return 0, t.msErr
	}
	n := t.msHidden[title]
	for _, i := range t.issues {
		if i.State == "open" && i.Milestone == title {
			n++
		}
	}
	return n, nil
}
func (t *fakeTracker) GetIssue(_ context.Context, k string) (tracker.Issue, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.getErr != nil {
		return tracker.Issue{}, t.getErr
	}
	if i, ok := t.issues[k]; ok {
		return *i, nil
	}
	return tracker.Issue{}, fmt.Errorf("no issue %s", k)
}
func (t *fakeTracker) GetPR(_ context.Context, n int) (tracker.PR, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.prErr[n]; err != nil {
		return tracker.PR{}, err
	}
	if p, ok := t.prs[n]; ok {
		return *p, nil
	}
	return tracker.PR{}, fmt.Errorf("no pr %d", n)
}
func (t *fakeTracker) CloseIssue(_ context.Context, k, c string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closeErr != nil {
		return t.closeErr
	}
	t.issues[k].State = "closed"
	t.closes = append(t.closes, k)
	return nil
}

type fakeWT struct {
	fetched       []string          // FetchBranch calls
	mergeBaseWith []string          // MergeBase's first argument, each call
	from          map[string]string // checkout name -> the branch or ref it was made from
	mu            sync.Mutex
	removed       []string
	prHeadErr     error
	removeErr     error
	missing       map[string]bool // worktree path -> lacks the PR head commit
	block         chan struct{}   // Remove waits on it (a hung git)
	calls         int             // Remove calls, finished or not
	onRemove      func(path string)
	reuse         map[string]string   // branch -> existing worktree Branch hands back
	syncs         int                 // SyncBase calls
	syncBlock     chan struct{}       // SyncBase waits on it (a slow fetch)
	list          map[string]string   // List result: path -> branch
	unsaved       map[string]string   // RemoveIfSaved leaves these alone (reason)
	careful       []string            // RemoveIfSaved calls: "path branch merged=<sha>"
	remoteDel     []string            // DeleteRemoteBranch calls: "branch sha"
	detached      []string            // Detached calls: checkout names
	detachErr     error               // Detached fails
	onBase        func()              // runs on each BaseBranch call (no lock held)
	atticKept     map[string]string   // PurgeAttic's kept result
	kept          map[string]string   // RemoveSafely: the moved checkout holds this (Kept)
	changed       map[string][][2]int // ChangedLines result by path (missing: none changed)
	changeErr     error               // ChangedLines fails with it
	diffs         []string            // ChangedLines calls: "from to path"
	// changedFrom overrides changed for diffs from that commit
	changedFrom map[string]map[string][][2]int
	// merge checks: mergeBase ("" fails), conflicts by PR head, the base
	// commit FetchBase returns and that origin/main resolves to
	mergeBase   string
	conflicts   map[string][]string
	conflictErr error
	base        string
	fetchErr    error
	checks      []string // Conflicts calls: "base head"
	fetches     int      // FetchBase calls
}

func (w *fakeWT) MergeBase(_ context.Context, a, b string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.mergeBaseWith = append(w.mergeBaseWith, a)
	if w.mergeBase == "" {
		return "", errors.New("no merge base")
	}
	return w.mergeBase, nil
}

func (w *fakeWT) Conflicts(_ context.Context, base, head string) (string, []string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.checks = append(w.checks, base+" "+head)
	if w.conflictErr != nil {
		return "", nil, w.conflictErr
	}
	b := w.base
	if b == "" {
		b = "base0001"
	}
	if base != "origin/main" {
		b = base
	}
	return b, w.conflicts[head], nil
}

func (w *fakeWT) FetchBase(context.Context) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.fetches++
	if w.fetchErr != nil {
		return "", w.fetchErr
	}
	if w.base == "" {
		return "base0001", nil
	}
	return w.base, nil
}

func (w *fakeWT) PRCommit(_ context.Context, _ int, _, sha string) (string, error) { return sha, nil }

func (w *fakeWT) ChangedLines(_ context.Context, from, to, path string) ([][2]int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.diffs = append(w.diffs, from+" "+to+" "+path)
	if w.changeErr != nil {
		return nil, w.changeErr
	}
	if byPath, ok := w.changedFrom[from]; ok {
		return byPath[path], nil
	}
	return w.changed[path], nil
}

func (w *fakeWT) List(context.Context) (map[string]string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := map[string]string{}
	for k, v := range w.list {
		out[k] = v
	}
	return out, nil
}

func (w *fakeWT) Head(context.Context, string) (string, error) { return "base0001", nil }
func (w *fakeWT) PurgeAttic(context.Context) ([]string, map[string]string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return nil, w.atticKept, nil
}
func (w *fakeWT) RemoveSafely(_ context.Context, path, branch string, del bool, merged string) (gitwt.Removal, error) {
	w.mu.Lock()
	w.calls++
	w.careful = append(w.careful, fmt.Sprintf("%s %s merged=%s", path, branch, merged))
	hook := w.onRemove
	w.mu.Unlock()
	if hook != nil {
		hook(path)
	}
	if w.block != nil {
		<-w.block
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if why := w.unsaved[path]; why != "" {
		return gitwt.Removal{Left: why}, nil
	}
	if w.removeErr != nil {
		return gitwt.Removal{}, w.removeErr
	}
	w.removed = append(w.removed, path)
	delete(w.list, path)
	return gitwt.Removal{Attic: "/repo/.supervisor/attic/" + filepath.Base(path) + "-20260101-000000", Kept: w.kept[path]}, nil
}

func (w *fakeWT) DeleteRemoteBranch(_ context.Context, branch, sha string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.remoteDel = append(w.remoteDel, branch+" "+sha)
	return nil
}

func (w *fakeWT) HasCommit(_ context.Context, path, sha string) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.missing[path], nil
}

func (w *fakeWT) BaseBranch() string {
	w.mu.Lock()
	hook := w.onBase
	w.mu.Unlock()
	if hook != nil {
		hook()
	}
	return "main"
}
func (w *fakeWT) BaseRef() string { return "origin/main" }
func (w *fakeWT) BaseRefOf(branch string) string {
	if branch == "" {
		branch = "main"
	}
	return "origin/" + branch
}
func (w *fakeWT) FetchBranch(_ context.Context, branch string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.fetched = append(w.fetched, branch)
	return nil
}
func (w *fakeWT) made(name, from string) {
	if w.from == nil {
		w.from = map[string]string{}
	}
	w.from[name] = from
}
func (w *fakeWT) SyncBase(context.Context) (string, error) {
	w.mu.Lock()
	w.syncs++
	block := w.syncBlock
	w.mu.Unlock()
	if block != nil {
		<-block
	}
	return "", nil
}
func (w *fakeWT) Branch(_ context.Context, name, branch, base string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.made(name, base)
	if p := w.reuse[branch]; p != "" {
		return p, nil // the branch is checked out there already (gitwt reuses it)
	}
	return "/repo/.supervisor/worktrees/" + name, nil
}
func (w *fakeWT) Path(name string) string { return "/repo/.supervisor/worktrees/" + name }
func (w *fakeWT) Detached(_ context.Context, name, head string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.detachErr != nil {
		return "", w.detachErr
	}
	w.detached = append(w.detached, name)
	w.made(name, head)
	return "/repo/.supervisor/worktrees/" + name, nil
}
func (w *fakeWT) PRHead(_ context.Context, name string, n int, head, sha string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.prHeadErr != nil {
		return "", w.prHeadErr
	}
	return "/repo/.supervisor/worktrees/" + name, nil
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }

type harness struct {
	e  *Engine
	h  *fakeHerdr
	tr *fakeTracker
	wt *fakeWT
	c  *clock
}

func newHarness(t *testing.T, mut func(*config.Config)) *harness {
	t.Helper()
	cfg := config.Default(t.TempDir())
	cfg.Team = "tm"
	cfg.Timing.StartupWait.Duration = time.Hour
	if mut != nil {
		mut(cfg)
	}
	rs, err := roles.Load("")
	if err != nil {
		t.Fatal(err)
	}
	h := newFakeHerdr()
	h.agents["tm-coord"] = &herdr.Agent{Name: "tm-coord", Status: "idle", PaneID: "w1:p0", WorkspaceID: "w1"}
	tr := &fakeTracker{issues: map[string]*tracker.Issue{}, prs: map[int]*tracker.PR{}}
	wt := &fakeWT{}
	st := state.New("tm", "")
	st.Coord = state.CoordRecord{Name: "tm-coord"}
	e := New(cfg, st, rs, tr, h, wt)
	e.Log = log.New(io.Discard, "", 0)
	if testing.Verbose() {
		e.Log = log.New(testWriter{t}, "", 0)
	}
	c := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	e.Now = c.now
	e.Started = func(pid int) (string, error) { return h.started(pid) }
	e.Sample = func() (capacity.Sample, error) {
		return capacity.Sample{NCPU: 8, Load1: 1, LoadRatio: 0.125, MemTotalMB: 32000, MemAvailMB: 24000, MemUsed: 0.25}, nil
	}
	e.SupBin = "/usr/local/bin/sup"
	return &harness{e: e, h: h, tr: tr, wt: wt, c: c}
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

func (x *harness) reconcile() {
	x.e.Reconcile(context.Background())
	x.e.Wait()
	x.e.ClaimChecks(context.Background())
	x.e.Heartbeats(context.Background())
	x.e.Wait()
}

func (x *harness) poll() { x.e.Poll(context.Background()) }

func (x *harness) report(t *testing.T, agent, ev string, pr int, text string) string {
	t.Helper()
	out, err := x.e.Report(context.Background(), agent, ev, pr, text)
	if err != nil {
		t.Fatalf("report %s %s: %v", agent, ev, err)
	}
	return out
}

func mustContain(t *testing.T, s, sub string) {
	t.Helper()
	if !strings.Contains(s, sub) {
		t.Fatalf("expected %q in:\n%s", sub, s)
	}
}

// ---- tests ----

func TestFullIssueLifecycle(t *testing.T) {
	x := newHarness(t, noFullQA) // the all-done notice comes after acceptance (TestQAThenAllDone)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", Title: "Add login", State: "open"}

	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it == nil || it.Phase != state.PhaseWorking || it.Worker != "tm-dev-1" {
		t.Fatalf("coder not dispatched: %+v", it)
	}
	mustContain(t, x.h.lastPrompt("tm-dev-1"), "assignment: issue #1")
	if x.h.tabs[x.e.St.Tabs["coder"]] != "coder" {
		t.Fatalf("coder tab not created: %v", x.h.tabs)
	}

	// coder opens a PR
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, "tm-dev-1", EvPR, 10, "implemented")
	if it.Phase != state.PhasePROpen {
		t.Fatalf("phase %s", it.Phase)
	}
	x.reconcile()
	if it.Reviewer != "tm-rev-1" || it.Phase != state.PhaseReviewing {
		t.Fatalf("reviewer not spawned: %+v", it)
	}
	if x.e.St.Tabs["reviewer"] == x.e.St.Tabs["coder"] {
		t.Fatal("reviewer must have its own tab")
	}
	// a second coder joins the existing coder tab
	x.tr.issues["2"] = &tracker.Issue{Key: "2", Title: "second", State: "open"}
	x.reconcile()
	if a := x.e.St.Agents["tm-dev-2"]; a == nil || a.TabID != x.e.St.Tabs["coder"] {
		t.Fatalf("second coder not placed in the coder tab: %+v", a)
	}
	x.e.Release(context.Background(), "tm-dev-2")
	x.tr.issues["2"].State = "closed"
	mustContain(t, x.h.lastPrompt("tm-rev-1"), "Review PR #10")

	// findings go back to the coder
	x.report(t, "tm-rev-1", EvFindings, 10, "1. [P2] missing test")
	if it.Phase != state.PhaseFixing || it.Rounds != 1 {
		t.Fatalf("after findings: %+v", it)
	}
	mustContain(t, x.h.lastPrompt("tm-dev-1"), "1. [P2] missing test")

	// coder pushes, reviewer is asked to re-review
	x.report(t, "tm-dev-1", EvPushed, 10, "added test")
	if it.Phase != state.PhaseReviewing {
		t.Fatalf("phase %s", it.Phase)
	}
	mustContain(t, x.h.lastPrompt("tm-rev-1"), "pushed fixes")

	// merged report must be verified against the tracker
	if _, err := x.e.Report(context.Background(), "tm-rev-1", EvMerged, 10, "lgtm"); err == nil {
		t.Fatal("merged accepted while PR still open")
	}
	x.tr.prs[10].State = "merged"
	x.report(t, "tm-rev-1", EvMerged, 10, "lgtm")
	if x.tr.issues["1"].State != "closed" {
		t.Fatal("issue not closed by supervisor")
	}
	if it.Phase != state.PhaseCleanup || x.e.St.Agents["tm-rev-1"] != nil {
		t.Fatalf("reviewer not released / phase %s", it.Phase)
	}
	mustContain(t, x.h.lastPrompt("tm-dev-1"), "Clean up")

	x.report(t, "tm-dev-1", EvCleaned, 0, "removed docker stack")
	if it.Phase != state.PhaseDone || len(x.e.St.Agents) != 0 {
		t.Fatalf("not done: %+v agents=%d", it, len(x.e.St.Agents))
	}
	// tm-dev-2 was released mid-work: its branch worktree is kept for a replacement
	x.e.Wait() // worktrees are removed in the background
	if len(x.h.closed) != 3 || len(x.wt.removed) != 2 {
		t.Fatalf("panes closed=%v worktrees removed=%v", x.h.closed, x.wt.removed)
	}

	x.reconcile()
	found := false
	for _, m := range x.e.St.Messages {
		if strings.Contains(m.Text, "All issues and PRs are closed") {
			found = true
			if !m.Immediate {
				t.Fatal("the all-done notice must not wait for the FYI batch")
			}
		}
	}
	if !found {
		t.Fatal("no all-done notice")
	}
}

func TestCoordinatorDelivery(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", Title: "x", State: "open"}
	x.reconcile()
	x.e.Ask(context.Background(), "tm-dev-1", "Postgres or SQLite?")

	// coordinator busy: nothing delivered
	x.h.setStatus("tm-coord", "working")
	x.c.add(time.Minute)
	x.poll()
	if x.h.promptCount("tm-coord") != 0 {
		t.Fatal("delivered while coordinator working")
	}
	// idle, but must settle first
	x.h.setStatus("tm-coord", "idle")
	x.poll()
	if x.h.promptCount("tm-coord") != 0 {
		t.Fatal("delivered before coordinator settled")
	}
	x.c.add(10 * time.Second)
	x.poll() // screen stillness check starts
	x.c.add(5 * time.Second)
	x.poll()
	p := x.h.lastPrompt("tm-coord")
	mustContain(t, p, "Postgres or SQLite?")
	mustContain(t, p, "sup answer 1")

	// answer is forwarded to the worker
	if _, err := x.e.Answer(context.Background(), 1, "SQLite"); err != nil {
		t.Fatal(err)
	}
	mustContain(t, x.h.lastPrompt("tm-dev-1"), "SQLite")
	if m := x.e.St.Message(1); m.Closed.IsZero() {
		t.Fatal("question not closed")
	}
}

func TestBlockedDialogs(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	a := x.e.St.Agents["tm-dev-1"]

	// known dialog: auto-answered
	x.h.screens[a.PaneID] = "Is this a project you trust?\n❯ No, exit\n  Yes, I trust this folder"
	x.h.setStatus("tm-dev-1", "blocked")
	x.poll()
	if len(x.h.keys["tm-dev-1"]) != 1 {
		t.Fatalf("trust dialog not auto-answered: %v", x.h.keys)
	}
	// unknown dialog: forwarded once
	x.h.screens[a.PaneID] = "Allow network access to example.com? (y/n)"
	x.h.setStatus("tm-dev-1", "blocked")
	x.poll()
	x.poll()
	n := 0
	for _, m := range x.e.St.Messages {
		if m.Kind == state.MsgBlocked {
			n++
			mustContain(t, m.Text, "example.com")
		}
	}
	if n != 1 {
		t.Fatalf("expected 1 BLOCKED message, got %d", n)
	}
	if _, err := x.e.Keys(context.Background(), "tm-dev-1", []string{"y"}); err != nil {
		t.Fatal(err)
	}
	for _, m := range x.e.St.OpenMessages() {
		if m.Kind == state.MsgBlocked {
			t.Fatal("blocked message not closed after keys")
		}
	}
}

func TestIdleNudgeThenEscalate(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.h.setStatus("tm-dev-1", "done")
	x.poll()
	base := x.h.promptCount("tm-dev-1")
	for i := 0; i < 3; i++ {
		x.c.add(2 * time.Minute)
		x.poll()
	}
	if got := x.h.promptCount("tm-dev-1") - base; got != 2 {
		t.Fatalf("expected 2 nudges, got %d", got)
	}
	stalled := false
	for _, m := range x.e.St.Messages {
		if m.Kind == state.MsgStalled {
			stalled = true
		}
	}
	if !stalled {
		t.Fatal("no STALLED escalation after nudges")
	}
	// a report resets expectation: no more nudges
	x.e.St.Agents["tm-dev-1"].Expecting = false
	x.c.add(time.Hour)
	x.poll()
}

func TestCapacityLimit(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Limits.MaxAgents = 2 })
	for i := 1; i <= 4; i++ {
		k := fmt.Sprint(i)
		x.tr.issues[k] = &tracker.Issue{Key: k, State: "open"}
	}
	x.reconcile()
	if len(x.e.St.Agents) != 2 {
		t.Fatalf("expected 2 agents, got %d", len(x.e.St.Agents))
	}
	// review of an in-flight item takes priority over new issues
	var coder string
	for n := range x.e.St.Agents {
		coder = n
	}
	x.tr.prs[5] = &tracker.PR{Number: 5, State: "open", HeadRef: x.e.St.Agents[coder].Branch}
	x.report(t, coder, EvPR, 5, "done")
	x.e.Cfg.Limits.MaxAgents = 3
	x.reconcile()
	revs := 0
	for _, a := range x.e.St.Agents {
		if a.Role == "reviewer" {
			revs++
		}
	}
	if revs != 1 || len(x.e.St.Agents) != 3 {
		t.Fatalf("expected reviewer to take the free slot; agents=%d reviewers=%d", len(x.e.St.Agents), revs)
	}
	// memory pressure blocks new spawns
	x.e.Cfg.Limits.MaxAgents = 10
	x.e.Sample = func() (capacity.Sample, error) {
		return capacity.Sample{NCPU: 8, Load1: 1, LoadRatio: .1, MemTotalMB: 16000, MemAvailMB: 1000, MemUsed: .94}, nil
	}
	x.reconcile()
	if len(x.e.St.Agents) != 3 {
		t.Fatalf("spawned under memory pressure: %d", len(x.e.St.Agents))
	}
}

func TestReviewLoopLimit(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Limits.MaxReviewRounds = 2 })
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.tr.prs[3] = &tracker.PR{Number: 3, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, "tm-dev-1", EvPR, 3, "")
	x.reconcile()
	for i := 0; i < 3; i++ {
		x.report(t, "tm-rev-1", EvFindings, 3, fmt.Sprintf("[P2] finding round %d", i+1))
		if i < 2 {
			x.report(t, "tm-dev-1", EvPushed, 3, "")
		}
	}
	it := x.e.St.Items["issue-1"]
	if !it.Held {
		t.Fatal("loop not held")
	}
	if strings.Contains(x.h.lastPrompt("tm-dev-1"), "finding round 3") {
		t.Fatal("round beyond limit forwarded to coder")
	}
	loop := false
	for _, m := range x.e.St.Messages {
		loop = loop || m.Kind == state.MsgLoop
	}
	if !loop {
		t.Fatal("no LOOP message")
	}
}

func TestDiedWorkerRespawns(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	delete(x.h.agents, "tm-dev-1") // agent process exited
	x.poll()
	it := x.e.St.Items["issue-1"]
	if it.Worker != "" || it.Respawns != 1 {
		t.Fatalf("after death: %+v", it)
	}
	x.reconcile()
	if it.Worker != "tm-dev-2" {
		t.Fatalf("no respawn: %+v", it)
	}
	mustContain(t, x.h.lastPrompt("tm-dev-2"), "exited unexpectedly")
	// second death: held for the coordinator
	delete(x.h.agents, "tm-dev-2")
	x.poll()
	if !it.Held {
		t.Fatal("second death should hold the item")
	}
}

func TestExternalPRAndTaskSpawn(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.prs[7] = &tracker.PR{Number: 7, State: "open", HeadRef: "feature/x", Title: "human PR"}
	x.reconcile()
	q := false
	for _, m := range x.e.St.Messages {
		if m.Kind == state.MsgQuestion && strings.Contains(m.Text, "#7") {
			q = true
		}
	}
	if !q || len(x.e.St.Agents) != 0 {
		t.Fatal("external PR should be raised to the coordinator, not auto-reviewed")
	}
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "reviewer", PR: 7}); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	if x.e.St.Items["pr-7"].Reviewer == "" {
		t.Fatal("reviewer not spawned for external PR")
	}
	// findings on an external PR spawn a coder on the PR branch
	x.report(t, x.e.St.Items["pr-7"].Reviewer, EvFindings, 7, "[P1] nil deref in foo.go:12")
	x.reconcile()
	it := x.e.St.Items["pr-7"]
	if it.Worker == "" {
		t.Fatal("no coder for external PR findings")
	}
	mustContain(t, x.h.lastPrompt(it.Worker), "nil deref")

	// ad-hoc research task
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "researcher", Task: "compare ORMs"}); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	var res string
	for n, a := range x.e.St.Agents {
		if a.Role == "researcher" {
			res = n
		}
	}
	mustContain(t, x.h.lastPrompt(res), "compare ORMs")
	x.report(t, res, EvDone, 0, "use sqlc")
	if !immediateMsg(x, "use sqlc") {
		t.Fatal("an ad-hoc result must not wait for the FYI batch")
	}
	if x.e.St.Agents[res] != nil || x.e.St.Items["task-1"].Phase != state.PhaseDone {
		t.Fatal("researcher not released after done")
	}
}

func TestEscalateAndIdleWatchdog(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	m, _ := x.e.Ask(context.Background(), "tm-dev-1", "need prod DB password")
	_ = m
	if _, err := x.e.Escalate(context.Background(), "1", "credentials required"); err != nil {
		t.Fatal(err)
	}
	if len(x.h.notes) != 1 || !x.e.St.Items["issue-1"].Held {
		t.Fatalf("escalation: notes=%v", x.h.notes)
	}
	// worker released by coordinator -> nothing running, item held -> IDLE watchdog
	x.e.Release(context.Background(), "tm-dev-1")
	x.reconcile()
	idle := false
	for _, m := range x.e.St.Messages {
		idle = idle || m.Kind == state.MsgIdle
	}
	if !idle {
		t.Fatal("watchdog did not flag a stalled team")
	}
}

func TestExcludedLabelsAndRoleByLabel(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open", Labels: []string{"wontfix"}}
	x.tr.issues["2"] = &tracker.Issue{Key: "2", State: "open", Labels: []string{"research"}}
	x.reconcile()
	if x.e.St.Items["issue-1"] != nil {
		t.Fatal("excluded issue dispatched")
	}
	if it := x.e.St.Items["issue-2"]; it == nil || it.Role != "researcher" {
		t.Fatalf("role by label: %+v", it)
	}
}

// ui/design labels go to a designer, which ships through a PR; ux-audit to the
// auditor on the merged code. Both run opus with their skills on.
func TestDesignRolesByLabel(t *testing.T) {
	x := newHarness(t, func(c *config.Config) {
		c.Roles["default"] = config.RoleConf{Model: "sonnet", Args: []string{"--disable-slash-commands"}}
	})
	x.tr.issues["5"] = &tracker.Issue{Key: "5", State: "open", Labels: []string{"bug", "UI"}}
	x.tr.issues["6"] = &tracker.Issue{Key: "6", State: "open", Labels: []string{"ux-audit"}}
	x.reconcile()
	des, aud := x.e.St.Items["issue-5"], x.e.St.Items["issue-6"]
	if des == nil || des.Role != "designer" || des.Worker != "tm-des-1" {
		t.Fatalf("designer not dispatched: %+v", des)
	}
	if aud == nil || aud.Role != "ux-audit" || aud.Worker != "tm-ux-1" {
		t.Fatalf("ux-audit not dispatched: %+v", aud)
	}
	for _, n := range []string{"tm-des-1", "tm-ux-1"} {
		args := strings.Join(x.h.startArgs[n], " ")
		if !strings.Contains(args, "--model opus") || strings.Contains(args, "--disable-slash-commands") {
			t.Errorf("%s launch args: %s", n, args)
		}
	}
	if !strings.Contains(x.h.lastPrompt("tm-des-1"), "Tests: ") || strings.Contains(x.h.lastPrompt("tm-ux-1"), "Tests: ") {
		t.Error("test scope belongs to the designer's assignment, not to the audit's")
	}
	if _, err := x.e.Report(context.Background(), "tm-des-1", EvDone, 0, "looks better now"); err == nil {
		t.Fatal("a designer closed its issue without a PR")
	}
	x.report(t, "tm-ux-1", EvDone, 0, "summary table; no issues")
	if x.tr.issues["6"].State == "open" {
		t.Fatal("ux-audit done left its issue open")
	}
}

// A role label put on after the issue was filed still picks the role while
// the issue waits for its first worker; a role the coordinator chose stays,
// and so does the role of work under way.
func TestLabelAddedWhileQueuedPicksRole(t *testing.T) {
	x := newHarness(t, noDispatch)
	x.tr.issues["7"] = &tracker.Issue{Key: "7", State: "open", Labels: []string{"infra"}}
	x.tr.issues["8"] = &tracker.Issue{Key: "8", State: "open"}
	x.tr.issues["9"] = &tracker.Issue{Key: "9", State: "open"}
	x.reconcile()
	if r := x.e.St.Items["issue-7"].Role; r != "coder" {
		t.Fatalf("issue-7 role %s", r)
	}
	if _, err := x.e.Assign("8", "researcher"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "researcher", Issue: "9"}); err != nil {
		t.Fatal(err)
	}
	x.tr.issues["7"].Labels = []string{"infra", "docs"}
	x.tr.issues["8"].Labels = []string{"docs"}
	x.tr.issues["9"].Labels = []string{"docs"}
	x.reconcile()
	if r := x.e.St.Items["issue-7"].Role; r != "writer" {
		t.Fatalf("label added while queued: role %s, want writer", r)
	}
	if r := x.e.St.Items["issue-8"].Role; r != "researcher" {
		t.Fatalf("assigned role changed by labels: %s", r)
	}
	if r := x.e.St.Items["issue-9"].Role; r != "researcher" {
		t.Fatalf("spawned role changed by labels: %s", r)
	}

	setDispatch(x, true)
	x.reconcile()
	it := x.e.St.Items["issue-7"]
	if it.Worker == "" {
		t.Fatalf("issue-7 not dispatched: %+v", it)
	}
	x.tr.issues["7"].Labels = []string{"research"}
	x.reconcile()
	if it.Role != "writer" {
		t.Fatalf("role changed under a running worker: %s", it.Role)
	}
}

// State from before RoleChosen: a queued role its labels disagree with may be
// a `sup assign`, so the first sync keeps it. A role the labels agree with
// still follows a label added later.
func TestRoleChosenBeforeUpgradeKept(t *testing.T) {
	x := newHarness(t, noDispatch)
	x.tr.issues["8"] = &tracker.Issue{Key: "8", State: "open"}
	x.tr.issues["10"] = &tracker.Issue{Key: "10", State: "open"}
	now := x.e.Now()
	for _, k := range []string{"8", "10"} {
		x.e.St.Items["issue-"+k] = &state.Item{ID: "issue-" + k, Kind: state.KindIssue, Key: k, Role: "coder", Phase: state.PhaseQueued, Created: now, Updated: now}
	}
	x.e.St.Items["issue-8"].Role = "researcher" // assigned by an older sup: no RoleChosen
	x.e.St.RoleChosenKept = false
	x.reconcile()
	if r := x.e.St.Items["issue-8"].Role; r != "researcher" {
		t.Fatalf("assigned before the upgrade, now %s", r)
	}
	x.tr.issues["10"].Labels = []string{"docs"}
	x.reconcile()
	if r := x.e.St.Items["issue-10"].Role; r != "writer" {
		t.Fatalf("label added after the upgrade: %s, want writer", r)
	}
}

func TestWriterFlow(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["4"] = &tracker.Issue{Key: "4", Title: "Rewrite README", State: "open", Labels: []string{"docs"}}
	x.reconcile()
	it := x.e.St.Items["issue-4"]
	if it.Role != "writer" || it.Worker != "tm-wri-1" {
		t.Fatalf("writer not dispatched: %+v", it)
	}
	if x.h.tabs[x.e.St.Tabs["writer"]] != "writer" {
		t.Fatal("writer tab missing")
	}
	x.tr.prs[11] = &tracker.PR{Number: 11, State: "open", HeadRef: "sup/issue-4"}
	x.report(t, "tm-wri-1", EvPR, 11, "new README")
	x.reconcile()
	x.report(t, it.Reviewer, EvFindings, 11, "1. [P2] README.md:3 opens with filler")
	mustContain(t, x.h.lastPrompt("tm-wri-1"), "filler")
	// writer dies while fixing: replacement must be a writer, not a coder
	delete(x.h.agents, "tm-wri-1")
	x.poll()
	x.reconcile()
	if a := x.e.St.Agents[it.Worker]; a == nil || a.Role != "writer" {
		t.Fatalf("respawned worker should be a writer: %+v", a)
	}
	mustContain(t, x.h.lastPrompt(it.Worker), "filler")
}

func TestDeliveryWaitsForHumanTyping(t *testing.T) {
	x := newHarness(t, nil)
	x.h.agents["tm-coord"].Agent = "claude"
	x.h.screens["w1:p0"] = "─────\n❯ 幫我看一下 issue 3 的\n─────"
	x.e.mu.Lock()
	x.e.msgNow("supervisor", "", "hello")
	x.e.mu.Unlock()
	for i := 0; i < 4; i++ {
		x.c.add(10 * time.Second)
		x.poll()
	}
	if x.h.promptCount("tm-coord") != 0 {
		t.Fatal("delivered while the human had unsent text in the input box")
	}
	// Claude's dim ghost suggestion is not typed text
	x.h.screens["w1:p0"] = "─────\n❯\u00a0\x1b[2msup status\x1b[0m\r\n─────"
	x.c.add(10 * time.Second)
	x.poll()
	x.c.add(10 * time.Second)
	x.poll()
	if x.h.promptCount("tm-coord") != 1 {
		t.Fatal("not delivered once the input box was empty")
	}
}

func TestClosedIssueRetiresHeldItem(t *testing.T) {
	x := newHarness(t, noFullQA) // the all-done notice comes after acceptance (TestQAThenAllDone)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.e.Release(context.Background(), "tm-dev-1") // item held
	x.tr.issues["1"].State = "closed"
	x.reconcile()
	if it := x.e.St.Items["issue-1"]; it.Active() {
		t.Fatalf("held item for closed issue still active: %+v", it)
	}
	// working item: worker is asked to clean up, then released
	x.tr.issues["2"] = &tracker.Issue{Key: "2", State: "open"}
	x.reconcile()
	w := x.e.St.Items["issue-2"].Worker
	x.tr.issues["2"].State = "closed"
	x.reconcile()
	mustContain(t, x.h.lastPrompt(w), "Clean up")
	x.report(t, w, EvCleaned, 0, "ok")
	x.reconcile()
	found := false
	for _, m := range x.e.St.Messages {
		found = found || strings.Contains(m.Text, "All issues and PRs are closed")
	}
	if !found {
		t.Fatal("no all-done after retiring")
	}
}

func TestReportRoleChecksAndAllowlist(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Tracker.Authors = []string{"shaun"} })
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open", Author: "shaun"}
	x.tr.issues["2"] = &tracker.Issue{Key: "2", State: "open", Author: "stranger"}
	x.reconcile()
	if x.e.St.Items["issue-2"] != nil {
		t.Fatal("issue from non-allowlisted author dispatched")
	}
	if _, err := x.e.Report(context.Background(), "tm-dev-1", EvMerged, 0, ""); err == nil {
		t.Fatal("coder allowed to report merged")
	}
	if _, err := x.e.Report(context.Background(), "tm-dev-1", EvPR, 99, ""); err == nil {
		t.Fatal("unknown PR accepted")
	}
}

func TestReviewersNotDeadlockedByMaxAgents(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Limits.MaxAgents = 2 })
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.tr.issues["2"] = &tracker.Issue{Key: "2", State: "open"}
	x.tr.issues["3"] = &tracker.Issue{Key: "3", State: "open"}
	x.reconcile()
	if len(x.e.St.Agents) != 2 {
		t.Fatalf("want 2 coders, got %d", len(x.e.St.Agents))
	}
	n := 10
	for _, it := range x.e.St.SortedItems() {
		if it.Worker != "" {
			x.tr.prs[n] = &tracker.PR{Number: n, State: "open", HeadRef: "sup/" + it.ID}
			x.report(t, it.Worker, EvPR, n, "")
			n++
		}
	}
	x.reconcile()
	revs := 0
	for _, a := range x.e.St.Agents {
		if a.Role == "reviewer" {
			revs++
		}
	}
	if revs != 2 {
		t.Fatalf("reviewers blocked by max_agents: %d", revs)
	}
	if it := x.e.St.Items["issue-3"]; it.Worker != "" {
		t.Fatal("new issue must still wait for max_agents")
	}
}

func TestPhaseChecksAndItemWatchdog(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Limits.MaxAgents = 1 })
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	if _, err := x.e.Report(context.Background(), "tm-dev-1", EvCleaned, 0, ""); err == nil {
		t.Fatal("cleaned accepted while implementing")
	}
	x.tr.prs[2] = &tracker.PR{Number: 2, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, "tm-dev-1", EvPR, 2, "")
	if _, err := x.e.Report(context.Background(), "tm-dev-1", EvPR, 3, ""); err == nil {
		t.Fatal("second pr accepted while waiting for review")
	}
	// memory pressure: reviewer can't start, coder idles -> item watchdog must speak up
	x.e.Sample = func() (capacity.Sample, error) {
		return capacity.Sample{NCPU: 8, Load1: 1, LoadRatio: .1, MemTotalMB: 16000, MemAvailMB: 500, MemUsed: .97}, nil
	}
	x.e.St.Agents["tm-dev-1"].Status = "idle"
	for i := 0; i < 4; i++ {
		x.c.add(5 * time.Minute)
		x.reconcile()
	}
	found := false
	for _, m := range x.e.St.Messages {
		if m.Kind == state.MsgStalled && m.ItemID == "issue-1" {
			found = true
			mustContain(t, m.Text, "no reviewer could start")
		}
	}
	if !found {
		t.Fatal("item stuck waiting for a reviewer went unnoticed")
	}
}

func TestEscalationRenotifies(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.e.Escalate(context.Background(), "issue-1", "need a budget decision")
	for i := 0; i < 3; i++ {
		x.c.add(16 * time.Minute)
		x.reconcile()
	}
	if len(x.h.notes) < 3 {
		t.Fatalf("escalation not repeated: %v", x.h.notes)
	}
}

func TestReviewersGatedByMachineResources(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Limits.MaxAgents = 3 })
	admitLeft := 100
	x.e.Admit = func() (bool, string, error) {
		if admitLeft <= 0 {
			return false, "memory headroom exhausted", nil
		}
		admitLeft--
		return true, "", nil
	}
	for i := 1; i <= 3; i++ {
		k := fmt.Sprint(i)
		x.tr.issues[k] = &tracker.Issue{Key: k, State: "open"}
	}
	x.reconcile()
	n := 20
	for _, it := range x.e.St.SortedItems() {
		x.tr.prs[n] = &tracker.PR{Number: n, State: "open", HeadRef: "sup/" + it.ID}
		x.report(t, it.Worker, EvPR, n, "")
		n++
	}
	admitLeft = 1 // the machine only has room for one more agent
	x.reconcile()
	revs, waiting := 0, 0
	for _, it := range x.e.St.Items {
		if it.Reviewer != "" {
			revs++
		}
		if it.Phase == state.PhasePROpen {
			waiting++
			if it.Held {
				t.Fatal("postponed item must not be held")
			}
		}
	}
	if revs != 1 || waiting != 2 {
		t.Fatalf("reviewers=%d waiting=%d; want 1 and 2", revs, waiting)
	}
	for _, m := range x.e.St.Messages {
		if m.Kind == state.MsgFailed {
			t.Fatalf("postponement must not raise FAILED: %s", m.Text)
		}
	}
	mustContain(t, x.e.Status().GateReason, "memory headroom")
	// resources free up -> the waiting reviewers start
	admitLeft = 10
	x.reconcile()
	revs = 0
	for _, it := range x.e.St.Items {
		if it.Reviewer != "" {
			revs++
		}
	}
	if revs != 3 {
		t.Fatalf("reviewers after resources freed: %d", revs)
	}
}

func TestClaimsOnIssueAndPR(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	cs := ct.claims("issue", "1")
	if len(cs) != 1 || cs[0].Agent != "tm-dev-1" || cs[0].Role != "coder" || cs[0].Instance != x.e.St.Instance {
		t.Fatalf("issue claim: %+v", cs)
	}
	coder := x.e.St.Agents["tm-dev-1"]
	if coder.Session == "" || cs[0].Session != coder.Session || x.tr.issues["1"].Assignees[0] != "shaun" {
		t.Fatalf("session/assignee: %+v %+v", coder, x.tr.issues["1"])
	}
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, "tm-dev-1", EvPR, 10, "")
	ct.mu.Lock()
	early := strings.Join(ct.assigned, ",")
	ct.mu.Unlock()
	if strings.Contains(early, "pr/10") || len(ct.claims("pr", "10")) != 0 {
		t.Fatalf("the coder's report claimed the PR (assigned %s): the reviewer claims it", early)
	}
	x.reconcile()
	pcs := ct.claims("pr", "10")
	ct.mu.Lock()
	late := strings.Join(ct.assigned, ",")
	ct.mu.Unlock()
	if len(pcs) != 1 || pcs[0].Role != "reviewer" || !strings.Contains(late, "pr/10") {
		t.Fatalf("pr claims: %+v (assigned %s)", pcs, late)
	}
	pcs = append([]tracker.Claim{{}}, pcs...) // (index 1: the reviewer's, as below)
	rev := x.e.St.Agents["tm-rev-1"]
	if rev.Session == coder.Session || pcs[1].Session != rev.Session {
		t.Fatal("reviewer must run in a different session and name it in its claim")
	}
	// a reviewer sharing the implementer session is rejected
	saved := rev.Session
	rev.Session = coder.Session
	if _, err := x.e.Report(context.Background(), "tm-rev-1", EvFindings, 10, "[P1] x"); err == nil {
		t.Fatal("findings accepted from the implementer's session")
	}
	rev.Session = saved
	x.tr.prs[10].State = "merged"
	x.report(t, "tm-rev-1", EvMerged, 10, "ok")
	x.report(t, "tm-dev-1", EvCleaned, 0, "ok")
	if _, ok := tracker.Owner(ct.claims("issue", "1"), tracker.WorkerRole); ok {
		t.Fatal("claim not released after the item finished")
	}
}

func TestForeignClaimRaceAndTakeover(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	other := tracker.Claim{Instance: "other-inst", Host: "mac-b", Team: "tm", Agent: "tm-dev-9", Role: "coder", Session: "s-9", State: "active"}

	// 1. already claimed elsewhere: no agent is spent on it
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	ct.add("issue", "1", "shaun", tracker.FormatClaim(other))
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.Foreign == nil || it.Worker != "" || len(x.e.St.Agents) != 0 {
		t.Fatalf("foreign claim ignored: %+v", it)
	}

	// 2. simultaneous claim: the other instance's earlier comment wins; we back off
	x.tr.issues["2"] = &tracker.Issue{Key: "2", State: "open"}
	ct.afterComment = func(kind, key string) {
		if key != "2" {
			return
		}
		ct.afterComment = nil
		ct.mu.Lock()
		// the other claim lands *before* ours (lower id)
		cs := ct.comments["issue/2"]
		ct.comments["issue/2"] = append([]tracker.Comment{{ID: 0, Author: "shaun", Body: tracker.FormatClaim(other)}}, cs...)
		ct.mu.Unlock()
	}
	x.reconcile()
	it2 := x.e.St.Items["issue-2"]
	if it2.Foreign == nil || len(x.e.St.Agents) != 0 {
		t.Fatalf("lost race not handled: %+v", it2)
	}
	if o, _ := tracker.Owner(ct.claims("issue", "2"), tracker.WorkerRole); o.Instance != "other-inst" {
		t.Fatalf("we did not back off: %+v", o)
	}

	// 3. remote claim without heartbeats goes stale -> coordinator is asked, then takes over
	x.c.add(7 * time.Hour)
	x.reconcile()
	asked := false
	for _, m := range x.e.St.Messages {
		if m.Kind == state.MsgQuestion && m.ItemID == "issue-1" && strings.Contains(m.Text, "sup takeover issue-1") {
			asked = true
		}
	}
	if !asked {
		t.Fatal("stale remote claim not offered for takeover")
	}
	if _, err := x.e.Takeover(context.Background(), "issue-1", "abandoned"); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	o, _ := tracker.Owner(ct.claims("issue", "1"), tracker.WorkerRole)
	if o.Instance != x.e.St.Instance || it.Worker == "" {
		t.Fatalf("takeover did not claim: owner=%+v item=%+v", o, it)
	}
}

func TestLocalDeadInstanceAutoTakeover(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	dead := tracker.Claim{Instance: "dead-inst", Host: "mac-a", Team: "tm", Agent: "tm-dev-3", Role: "coder", Session: "s-3", State: "active"}
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	ct.add("issue", "1", "shaun", tracker.FormatClaim(dead))
	x.e.Teams = func() []registry.Team { return nil } // that instance is not in the registry
	x.reconcile()                                     // lost claim -> foreign
	x.c.add(2 * time.Minute)
	x.reconcile() // judged: same host, not running -> take over
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.Worker == "" {
		t.Fatalf("no automatic takeover: %+v", it)
	}
	cs := ct.claims("issue", "1")
	if last := cs[len(cs)-1]; last.Supersedes != "dead-inst" {
		t.Fatalf("takeover claim must supersede the dead instance: %+v", last)
	}
}

func TestSupersededReleasesOurWorkers(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	if x.e.St.Agents["tm-dev-1"] == nil {
		t.Fatal("no worker")
	}
	tk := tracker.Claim{Instance: "other", Host: "mac-b", Team: "tm", Agent: "tm-dev-7", Role: "coder", Session: "s7", State: "active", Supersedes: x.e.St.Instance}
	ct.add("issue", "1", "shaun", tracker.FormatClaim(tk))
	x.c.add(10 * time.Minute)
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if x.e.St.Agents["tm-dev-1"] != nil || it.Foreign == nil || it.Foreign.Instance != "other" {
		t.Fatalf("superseded item still worked on: %+v", it)
	}
}

func TestAssignedElsewhereAndTeamMode(t *testing.T) {
	x := newHarness(t, nil)
	withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open", Assignees: []string{"alice"}}
	x.tr.issues["2"] = &tracker.Issue{Key: "2", State: "open", Assignees: []string{"shaun"}}
	x.reconcile()
	if x.e.St.Items["issue-1"] != nil {
		t.Fatal("issue assigned to someone else was dispatched")
	}
	if x.e.St.Items["issue-2"] == nil {
		t.Fatal("solo mode: issue assigned to me should be dispatched")
	}
	if _, err := x.e.Takeover(context.Background(), "issue-1", "alice left"); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	if x.e.St.Items["issue-1"].Worker == "" {
		t.Fatal("takeover of an assigned issue did not dispatch")
	}

	// team mode: an issue assigned to my own account, with no agent of this
	// team on it, is staffed like in solo mode; other people's still block
	y := newHarness(t, func(c *config.Config) { c.Policy.Mode = "team" })
	withClaims(y)
	y.tr.issues["2"] = &tracker.Issue{Key: "2", State: "open", Assignees: []string{"shaun"}}
	y.tr.issues["3"] = &tracker.Issue{Key: "3", State: "open", Assignees: []string{"alice"}}
	y.reconcile()
	if it := y.e.St.Items["issue-2"]; it == nil || it.Worker == "" {
		t.Fatalf("team mode: my own assignment must be dispatched: %+v", it)
	}
	if y.e.St.Items["issue-3"] != nil {
		t.Fatal("team mode: another person's assignment must be left alone")
	}
}

func TestLongTestRunIsNotStalled(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	a := x.e.St.Agents["tm-dev-1"]
	x.h.screens[a.PaneID] = "⏺ Bash(go test ./... -count=1)\n  ⎿ Running… (2h 14m)"
	x.h.setStatus("tm-dev-1", "working")
	cpu := time.Duration(0)
	x.e.CPU = func(int) (time.Duration, error) { cpu += time.Minute; return cpu, nil } // the test suite keeps burning CPU
	for i := 0; i < 8*12; i++ {                                                        // 8 hours
		x.c.add(5 * time.Minute)
		x.poll()
	}
	for _, m := range x.e.St.Messages {
		if m.Kind == state.MsgStalled {
			t.Fatalf("busy long-running test flagged as stalled: %s", m.Text)
		}
	}
	// the process tree goes quiet: now it is a stall
	x.e.CPU = func(int) (time.Duration, error) { return cpu, nil }
	for i := 0; i < 24; i++ {
		x.c.add(5 * time.Minute)
		x.poll()
	}
	found := false
	for _, m := range x.e.St.Messages {
		found = found || m.Kind == state.MsgStalled
	}
	if !found {
		t.Fatal("idle frozen agent not flagged")
	}
}

func TestRemoteHeartbeatJudgement(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	remote := tracker.Claim{Instance: "remote", Host: "mac-b", Team: "tm", Agent: "tm-dev-5", Role: "coder", Session: "s5", State: "active",
		Beat: x.c.t.UTC().Format(time.RFC3339), Status: "working"}
	ct.add("issue", "1", "shaun", tracker.FormatClaim(remote))
	id := ct.nextID
	beat := func(status string) { // the remote daemon edits its claim comment
		r := remote
		r.Beat, r.Status = x.c.t.UTC().Format(time.RFC3339), status
		ct.EditComment(context.Background(), "issue", "1", id, tracker.FormatClaim(r))
	}
	asked := func() bool {
		for _, m := range x.e.St.OpenMessages() {
			if m.ItemID == "issue-1" && m.Kind == state.MsgQuestion {
				return true
			}
		}
		return false
	}
	x.reconcile()
	// a 10-hour full test run on the other machine: heartbeats keep coming
	for i := 0; i < 60; i++ {
		x.c.add(10 * time.Minute)
		beat("working")
		x.reconcile()
	}
	if asked() {
		t.Fatal("long-running remote task with fresh heartbeats was flagged")
	}
	// the other machine goes to sleep: heartbeats stop
	for i := 0; i < 6; i++ {
		x.c.add(10 * time.Minute)
		x.reconcile()
	}
	if !asked() {
		t.Fatal("stopped heartbeat not reported after heartbeat_timeout")
	}
	if x.e.St.Items["issue-1"].Worker != "" {
		t.Fatal("must not take over a remote claim automatically")
	}
}

func TestOurHeartbeats(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.ClaimComment == 0 {
		t.Fatal("claim comment id not recorded")
	}
	x.c.add(11 * time.Minute)
	x.reconcile()
	if ct.edits != 1 {
		t.Fatalf("heartbeat edits=%d", ct.edits)
	}
	o, _ := tracker.Owner(ct.claims("issue", "1"), tracker.WorkerRole)
	if o.Status != "working" || !o.BeatAt.Equal(x.c.t.UTC().Truncate(time.Second)) {
		t.Fatalf("heartbeat content: %+v", o)
	}
}
