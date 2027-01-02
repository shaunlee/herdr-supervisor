// Package coord starts the coordinator agent for `sup start` and restarts.
package coord

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/ipc"
	"github.com/shaunlee/herdr-supervisor/internal/roles"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

var ErrBusy = errors.New("the coordinator is being started or restarted already; wait for it (`sup status`)")

// Lock is held by whoever starts or ends the coordinator of this repo. It fails
// with ErrBusy while somebody else does.
func Lock(root string) (unlock func(), err error) {
	path := config.CoordLockPath(root)
	f, err := ipc.Lock(path)
	if errors.Is(err, ipc.ErrLocked) {
		return nil, ErrBusy
	}
	if err != nil {
		return nil, fmt.Errorf("cannot lock %s.lock: %w", path, err)
	}
	return func() { f.Close() }, nil
}

type Herdr interface {
	AgentGet(ctx context.Context, target string) (herdr.Agent, error)
	AgentStart(ctx context.Context, name, kind, paneID string, args []string, timeout time.Duration) error
	AgentSendKeys(ctx context.Context, target string, keys []string) error
	AgentPrompt(ctx context.Context, target, text string) error
	AgentRename(ctx context.Context, target, name string) error
	PaneVisible(ctx context.Context, paneID string) (string, error)
	PaneGet(ctx context.Context, paneID string) (herdr.Pane, error)
	PaneRename(ctx context.Context, paneID, label string) error
	PaneRun(ctx context.Context, paneID, command string) error
	TabCreate(ctx context.Context, workspaceID, label, cwd string, env map[string]string) (herdr.Tab, herdr.Pane, error)
}

func Guide(root, sup string) (string, error) {
	cfg, err := config.Load(root)
	if err != nil {
		return "", err
	}
	rs, err := roles.Load(root)
	if err != nil {
		return "", err
	}
	tr, err := tracker.New(cfg.Tracker.Kind, root, cfg.Tracker.Repo, tracker.JiraConfig{Project: cfg.Tracker.JiraProject, JQL: cfg.Tracker.JiraJQL, CodeHost: cfg.Tracker.CodeHost})
	if err != nil {
		tr = tracker.None{}
	}
	tn := tr.Name()
	qaAll, qaMS, qaNew := tracker.QACommands(tn, "")
	labelAdd, labelCreate := tracker.Labels(tn)
	ft := "(none configured)"
	if len(cfg.Policy.FullTestLabels) > 0 {
		ft = "`" + strings.Join(cfg.Policy.FullTestLabels, "`, `") + "`"
	}
	bs := ""
	if tracker.IssueBranches(tn) && len(cfg.Tracker.Bases) >= 2 {
		bs = "`" + strings.Join(cfg.Tracker.Bases, "`, `") + "`"
	}
	return rs["coordinator"].Render(roles.Vars{
		RoleLabels: cfg.Policy.RoleLabels(func(r string) bool { return rs[r] != nil }), LabelAdd: labelAdd, LabelCreate: labelCreate, Team: cfg.Team,
		DepAdd: tracker.Deps(tn), ParkLabel: cfg.Tracker.ParkLabel(), IssueBranch: tracker.IssueBranches(tn), Bases: bs,
		Agent: "coordinator", Role: "coordinator", Repo: root, Sup: sup, Tracker: tn, IssueCmd: tr.IssueCmd(), PRCmd: tr.PRCmd(),
		BaseBranch: "main", BaseRef: "origin/main", MaxRounds: cfg.Limits.MaxReviewRounds,
		NewIssue: tracker.NewIssue(tn, ""), MergeCmd: tracker.MergeCmd(tn), IssueRef: tracker.IssueRef(tn),
		QAListAll: qaAll, QAListMilestone: qaMS, QANewIssue: qaNew, FullTestLabels: ft, CoverageTarget: cfg.Policy.CoverageTarget,
	})
}

func Allowed(kind, supBase, issueCmd, prCmd string) []string {
	if kind != "claude" {
		return nil
	}
	allow := []string{"Bash(sup:*)", "Bash(" + supBase + ":*)", "Bash(git log:*)", "Bash(git status:*)"}
	for _, c := range []string{issueCmd, prCmd} {
		if c != "" && !strings.Contains(c, "(") {
			allow = append(allow, "Bash("+c+":*)")
		}
	}
	if cli, ok := strings.CutSuffix(issueCmd, " issue"); ok && !strings.Contains(cli, "(") {
		allow = append(allow, "Bash("+cli+" label list:*)", "Bash("+cli+" label create:*)")
	}
	return allow
}

var quiet = []string{
	"--settings", `{"env":{"CLAUDE_CODE_DISABLE_BACKGROUND_TASKS":"1","CLAUDE_CODE_DISABLE_CRON":"1","CLAUDE_CODE_DISABLE_WORKFLOWS":"1"}}`,
	"--disallowedTools", "Agent", "Task", "Monitor", "ScheduleWakeup", "CronCreate", "RemoteTrigger", "Workflow",
	"SendMessage", "Skill(loop)", "Skill(schedule)",
}

func Args(kc config.AgentKind, model, effort, roleFile string, resume, session, allow []string) []string {
	args := append(append([]string{}, resume...), kc.CoordinatorArgs...)
	if kc.RoleFlag != "" {
		args = append(args, kc.RoleFlag, roleFile)
	}
	if model != "" {
		args = config.SetFlag(args, kc.ModelFlag, "{}", model)
	}
	if effort != "" {
		args = config.SetFlag(args, kc.EffortFlag, kc.EffortValue, effort)
	}
	args = append(args, session...)
	if len(allow) > 0 {
		args = append(append(append(args, quiet...), "--allowedTools"), allow...)
	}
	return args
}

type Plan struct {
	Root, Workspace, Name string
	Kind, Model, Effort   string
	Cfg                   *config.Config
	Guide                 string
	Allow                 []string
	Pane, Terminal        string
	Resume                string
	Log                   func(format string, a ...any)
	// ShowScreen puts a stuck pane's screen in the error. Only for errors the
	// user reads in a terminal: the screen may hold secrets, and a daemon's
	// errors go to its log, the inbox and desktop notifications.
	ShowScreen bool
}

type Result struct {
	Rec        state.CoordRecord
	Resumed    bool
	Note, Warn string
}

var (
	settle        = 700 * time.Millisecond
	resumeTimeout = 60 * time.Second
	freshTimeout  = 90 * time.Second
	pollEvery     = time.Second
)

// BusyRetry is the wait between tries on a pane whose shell is not ready.
var BusyRetry = 250 * time.Millisecond

const busyRetries = 60

var errPaneChanged = errors.New("not starting the coordinator there")

// startWhenShellReady starts the agent, waiting for a shell that is still
// running its startup files: herdr refuses a pane that is not at its prompt.
// herdr reuses pane IDs, so every try first confirms the pane's terminal.
func startWhenShellReady(ctx context.Context, h Herdr, p Plan, pane, terminal string, args []string, timeout time.Duration) error {
	for tries := 0; ; tries++ {
		if err := sameTerminal(ctx, h, pane, terminal); err != nil {
			return err
		}
		err := h.AgentStart(ctx, p.Name, p.Kind, pane, args, timeout)
		if !herdr.IsCode(err, "agent_pane_busy") {
			return err
		}
		if tries >= busyRetries {
			return shellNotReady(ctx, h, p, pane, terminal, err)
		}
		if tries == 0 {
			p.Log("coordinator: waiting for the shell in pane %s to reach its prompt", pane)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(BusyRetry):
		}
	}
}

func sameTerminal(ctx context.Context, h Herdr, pane, terminal string) error {
	pn, err := h.PaneGet(ctx, pane)
	if err != nil {
		return fmt.Errorf("pane %s: %w; %w", pane, err, errPaneChanged)
	}
	if terminal == "" || pn.TerminalID != terminal {
		return fmt.Errorf("pane %s now holds another terminal (%s, expected %s); %w", pane, pn.TerminalID, terminal, errPaneChanged)
	}
	return nil
}

func shellNotReady(ctx context.Context, h Herdr, p Plan, pane, terminal string, busy error) error {
	hint := "answer or quit what runs there, then try again"
	if p.Pane == "" {
		hint = "fix what keeps a new shell from its prompt, close that tab, then run `sup start` again"
	}
	err := fmt.Errorf("the shell in pane %s did not reach its prompt; %s (%w)", pane, hint, busy)
	if !p.ShowScreen {
		return err
	}
	if cerr := sameTerminal(ctx, h, pane, terminal); cerr != nil {
		return cerr
	}
	screen, _ := h.PaneVisible(ctx, pane)
	return fmt.Errorf("%w. Its screen:\n%s", err, herdr.ScreenTail(screen, 15))
}

func Launch(ctx context.Context, h Herdr, p Plan) (Result, error) {
	if p.Log == nil {
		p.Log = func(string, ...any) {}
	}
	logf := p.Log
	kc := p.Cfg.Agents[p.Kind]
	dir := filepath.Join(p.Root, config.Dir, "run")
	_ = os.MkdirAll(dir, 0o700)
	roleFile := filepath.Join(dir, "coordinator.role.md")
	_ = os.Remove(roleFile)
	if err := os.WriteFile(roleFile, []byte(p.Guide), 0o600); err != nil {
		return Result{}, err
	}
	pane, terminal := p.Pane, p.Terminal
	if pane == "" {
		_, pn, err := h.TabCreate(ctx, p.Workspace, "coordinator", p.Root, map[string]string{"SUP_REPO": p.Root})
		if err != nil {
			return Result{}, fmt.Errorf("create coordinator tab: %w", err)
		}
		pane, terminal = pn.PaneID, pn.TerminalID
		_ = h.PaneRename(ctx, pane, p.Name)
		time.Sleep(settle)
	} else {
		pn, err := h.PaneGet(ctx, pane)
		if err != nil {
			return Result{}, fmt.Errorf("pane %s: %w", pane, err)
		}
		if terminal == "" {
			terminal = pn.TerminalID
		}
		if pn.TerminalID != terminal {
			return Result{}, fmt.Errorf("pane %s now holds another terminal (%s, expected %s); not starting the coordinator there", pane, pn.TerminalID, p.Terminal)
		}
		if !samePath(pn.ForegroundCwd, p.Root) {
			if err := h.PaneRun(ctx, pane, "cd '"+strings.ReplaceAll(p.Root, "'", `'\''`)+"'"); err != nil {
				return Result{}, err
			}
			time.Sleep(settle)
		}
	}
	var res Result
	session := ""
	if p.Resume != "" {
		switch {
		case len(kc.ResumeArgs) == 0:
			res.Note = "this agent kind has no resume_args"
		case !sessionFound(p.Kind, p.Resume):
			res.Note = "its session " + p.Resume + " has no transcript (nothing was said in it yet)"
		default:
			err := startWhenShellReady(ctx, h, p, pane, terminal, Args(kc, p.Model, p.Effort, roleFile, fill(kc.ResumeArgs, p.Resume), nil, p.Allow), resumeTimeout)
			if herdr.IsCode(err, "agent_pane_busy") || errors.Is(err, errPaneChanged) {
				return res, fmt.Errorf("start coordinator: %w", err)
			}
			if err == nil || herdr.IsCode(err, "agent_not_ready") {
				if err = waitReady(ctx, h, p, pane); err == nil {
					res.Resumed, session = true, p.Resume
				}
			}
			if !res.Resumed {
				res.Note = fmt.Sprintf("resuming session %s failed: %v", p.Resume, err)
				logf("coordinator: %s; starting a fresh session", res.Note)
				if _, aerr := h.AgentGet(ctx, pane); aerr == nil {
					return res, fmt.Errorf("%s, and the pane %s still runs an agent; not starting a second one", res.Note, pane)
				}
			}
		}
	}
	if !res.Resumed {
		var sess []string
		if kc.SessionFlag != "" {
			session = state.NewID()
			sess = []string{kc.SessionFlag, session}
		}
		if err := startWhenShellReady(ctx, h, p, pane, terminal, Args(kc, p.Model, p.Effort, roleFile, nil, sess, p.Allow), freshTimeout); err != nil && !herdr.IsCode(err, "agent_not_ready") {
			return res, fmt.Errorf("start coordinator: %w", err)
		}
		werr := waitReady(ctx, h, p, pane)
		if kc.RoleFlag == "" {
			err := werr
			if err == nil {
				for range 10 {
					if err = h.AgentPrompt(ctx, p.Name, p.Guide); err == nil || !herdr.IsCode(err, "agent_not_ready") {
						break
					}
					select {
					case <-ctx.Done():
						err = ctx.Err()
					case <-time.After(pollEvery):
					}
					if ctx.Err() != nil {
						break
					}
				}
			}
			if err != nil {
				if rerr := h.AgentRename(ctx, p.Name, p.Name+"-noguide"); rerr != nil {
					return res, fmt.Errorf("the coordinator in pane %s did not get its role guide (%v), and renaming it failed (%v): it still carries the coordinator's name. Close pane %s before running `sup start` again", pane, err, rerr, pane)
				}
				return res, fmt.Errorf("the coordinator in pane %s did not get its role guide (%v); it was renamed %s-noguide. Close that pane (or answer what it waits for, then close it) and run `sup start` again", pane, err, p.Name)
			}
		} else if werr != nil {
			res.Warn = werr.Error()
			logf("coordinator: %v", werr)
		}
	}
	rec := state.CoordRecord{Name: p.Name, Pane: pane, Kind: p.Kind, Session: session, Launched: true}
	if ag, err := h.AgentGet(ctx, p.Name); err == nil {
		rec.Terminal = ag.TerminalID
		if rec.Session == "" && ag.AgentSession != nil {
			rec.Session = ag.AgentSession.Value
		}
	}
	if rec.Terminal == "" {
		if pn, err := h.PaneGet(ctx, pane); err == nil {
			rec.Terminal = pn.TerminalID
		}
	}
	res.Rec = rec
	return res, nil
}

func waitReady(ctx context.Context, h Herdr, p Plan, pane string) error {
	wait := p.Cfg.Timing.StartupWait.Duration
	if wait <= 0 {
		wait = time.Minute
	}
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		if ag, err := h.AgentGet(ctx, p.Name); err == nil {
			switch ag.Status {
			case "idle", "done":
				return nil
			case "blocked":
				screen, _ := h.PaneVisible(ctx, pane)
				for _, rule := range p.Cfg.Agents[p.Kind].AutoKeys {
					if re, err := regexp.Compile(rule.Match); err == nil && re.MatchString(screen) {
						_ = h.AgentSendKeys(ctx, p.Name, rule.Keys)
						break
					}
				}
			}
		} else if herdr.IsCode(err, "agent_not_found") && time.Until(deadline) < wait-10*time.Second {
			return fmt.Errorf("the coordinator exited while starting")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollEvery):
		}
	}
	return fmt.Errorf("coordinator not ready after %s; check its pane", wait)
}

func fill(tmpl []string, id string) []string {
	out := make([]string, len(tmpl))
	for i, a := range tmpl {
		out[i] = strings.ReplaceAll(a, "{}", id)
	}
	return out
}

func sessionFound(kind, id string) bool {
	if kind != "claude" {
		return true
	}
	if id == "" || strings.ContainsAny(id, `/\*?[`) {
		return false
	}
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".claude")
	}
	files, _ := filepath.Glob(filepath.Join(dir, "projects", "*", id+".jsonl"))
	return len(files) > 0
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ra, e1 := filepath.EvalSymlinks(a)
	rb, e2 := filepath.EvalSymlinks(b)
	if e1 != nil || e2 != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return ra == rb
}
