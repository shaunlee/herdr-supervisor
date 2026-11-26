// Package coord starts the coordinator agent: from `sup start` (CLI) and from
// the daemon when it restarts the coordinator (`sup coordinator restart`).
package coord

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/shaun/supervisor/internal/config"
	"github.com/shaun/supervisor/internal/herdr"
	"github.com/shaun/supervisor/internal/roles"
	"github.com/shaun/supervisor/internal/state"
	"github.com/shaun/supervisor/internal/tracker"
)

// Herdr is the part of herdr starting a coordinator needs.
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

// Guide renders the coordinator's role text for the repo at root.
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
	qaAll, qaMS, qaNew := tracker.QACommands(tr.Name(), "")
	labelAdd, labelCreate := tracker.Labels(tr.Name())
	hasRole := func(r string) bool { return rs[r] != nil }
	return rs["coordinator"].Render(roles.Vars{
		RoleLabels: cfg.Policy.RoleLabels(hasRole), LabelAdd: labelAdd, LabelCreate: labelCreate, Team: cfg.Team,
		DepAdd: tracker.Deps(tr.Name()), ParkLabel: cfg.Tracker.ParkLabel(),
		IssueBranch: tracker.IssueBranches(tr.Name()), Bases: bases(cfg, tr.Name()), Agent: "coordinator", Role: "coordinator", Repo: root, Sup: sup,
		Tracker: tr.Name(), IssueCmd: tr.IssueCmd(), PRCmd: tr.PRCmd(), BaseBranch: "main", BaseRef: "origin/main", MaxRounds: cfg.Limits.MaxReviewRounds,
		NewIssue: tracker.NewIssue(tr.Name(), ""), MergeCmd: tracker.MergeCmd(tr.Name()), IssueRef: tracker.IssueRef(tr.Name()),
		QAListAll: qaAll, QAListMilestone: qaMS, QANewIssue: qaNew,
		FullTestLabels: labelList(cfg.Policy.FullTestLabels), CoverageTarget: cfg.Policy.CoverageTarget})
}

func labelList(ls []string) string {
	var out []string
	for _, l := range ls {
		out = append(out, "`"+l+"`")
	}
	if len(out) == 0 {
		return "(none configured)"
	}
	return strings.Join(out, ", ")
}

// Allowed is claude's tool allow-list for the coordinator: sup itself, read
// only git, and the tracker CLIs (it runs without the workers' bypass).
func Allowed(kind, supBase, issueCmd, prCmd string) []string {
	if kind != "claude" {
		return nil
	}
	allow := []string{"Bash(sup:*)", "Bash(" + supBase + ":*)", "Bash(git log:*)", "Bash(git status:*)"}
	for _, c := range []string{issueCmd, prCmd} {
		if c != "" && !strings.Contains(c, "(") { // skip placeholders like "(no tracker)"
			allow = append(allow, "Bash("+c+":*)")
		}
	}
	// it labels the issues it files by role and creates a missing role label
	if cli, ok := strings.CutSuffix(issueCmd, " issue"); ok && !strings.Contains(cli, "(") {
		allow = append(allow, "Bash("+cli+" label list:*)", "Bash("+cli+" label create:*)")
	}
	return allow
}

// quiet keeps a claude coordinator from giving itself turns: it acts when
// the human writes or a supervisor prompt arrives, never on its own. Gone are
// background commands (Bash run_in_background), cron and /loop, workflows,
// subagents, monitors, wakeups, remote triggers and messages to other
// sessions. Checked against claude 2.1.330: with these, the tools are not in
// its context and Bash has no run_in_background. It goes with the claude
// allow-list (Allowed), so other agent kinds get neither.
var quiet = []string{
	"--settings", `{"env":{"CLAUDE_CODE_DISABLE_BACKGROUND_TASKS":"1","CLAUDE_CODE_DISABLE_CRON":"1","CLAUDE_CODE_DISABLE_WORKFLOWS":"1"}}`,
	"--disallowedTools", "Agent", "Task", "Monitor", "ScheduleWakeup", "CronCreate", "RemoteTrigger", "Workflow",
	"SendMessage", "Skill(loop)", "Skill(schedule)",
}

// Args is the coordinator's command line. resume (the kind's ResumeArgs with
// the id filled in) goes first: codex resumes through a subcommand. session
// (the kind's SessionFlag and a fresh id) goes before --disallowedTools and
// --allowedTools, which take the arguments after them.
func Args(kc config.AgentKind, model, effort, roleFile string, resume, session, allow []string) []string {
	args := append(append([]string{}, resume...), kc.CoordinatorArgs...) // never the workers' approval bypass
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
	if len(allow) > 0 { // claude: no turns of its own, and only these commands
		args = append(args, quiet...)
		args = append(append(args, "--allowedTools"), allow...)
	}
	return args
}

// Plan says how to start the coordinator.
type Plan struct {
	Root, Workspace, Name string
	Kind, Model, Effort   string
	Cfg                   *config.Config
	Guide                 string   // role text
	Allow                 []string // see Allowed
	// Pane reuses the coordinator's old pane (at its shell prompt, the CLI
	// gone); "" opens a new coordinator tab. Terminal, if set, must still be
	// the terminal in it (pane ids are handed out again).
	Pane, Terminal string
	// Resume continues this session; "" (or a session that cannot be found)
	// starts a fresh one.
	Resume string
	Log    func(format string, a ...any)
}

// Result is the started coordinator.
type Result struct {
	Rec     state.CoordRecord
	Resumed bool   // the old conversation is back
	Note    string // why it was not resumed, if it was asked to be
	Warn    string // started, but not ready yet (e.g. a dialog waits for the human)
}

var (
	settle        = 700 * time.Millisecond // let a fresh shell print its prompt
	resumeTimeout = 60 * time.Second
	freshTimeout  = 90 * time.Second
)

// Launch starts the coordinator per plan and waits until it is ready.
func Launch(ctx context.Context, h Herdr, p Plan) (Result, error) {
	logf := p.Log
	if logf == nil {
		logf = func(string, ...any) {}
	}
	kc := p.Cfg.Agents[p.Kind]
	dir := filepath.Join(p.Root, config.Dir, "run")
	_ = os.MkdirAll(dir, 0o700)
	roleFile := filepath.Join(dir, "coordinator.role.md")
	_ = os.Remove(roleFile) // rewritten owner-only
	if err := os.WriteFile(roleFile, []byte(p.Guide), 0o600); err != nil {
		return Result{}, err
	}
	pane := p.Pane
	if pane == "" {
		_, pn, err := h.TabCreate(ctx, p.Workspace, "coordinator", p.Root, map[string]string{"SUP_REPO": p.Root})
		if err != nil {
			return Result{}, fmt.Errorf("create coordinator tab: %w", err)
		}
		pane = pn.PaneID
		_ = h.PaneRename(ctx, pane, p.Name)
		time.Sleep(settle)
	} else {
		pn, err := h.PaneGet(ctx, pane)
		if err != nil {
			return Result{}, fmt.Errorf("pane %s: %w", pane, err)
		}
		if p.Terminal != "" && pn.TerminalID != p.Terminal {
			return Result{}, fmt.Errorf("pane %s now holds another terminal (%s, expected %s); not starting the coordinator there", pane, pn.TerminalID, p.Terminal)
		}
		if !samePath(pn.ForegroundCwd, p.Root) {
			// sessions are looked up per directory: resume from the repo root
			if err := h.PaneRun(ctx, pane, "cd "+shellQuote(p.Root)); err != nil {
				return Result{}, err
			}
			time.Sleep(settle)
		}
	}
	res := Result{}
	session := ""
	if p.Resume != "" {
		switch {
		case len(kc.ResumeArgs) == 0:
			res.Note = "this agent kind has no resume_args"
		case !sessionFound(p.Kind, p.Resume):
			res.Note = "its session " + p.Resume + " has no transcript (nothing was said in it yet)"
		default:
			args := Args(kc, p.Model, p.Effort, roleFile, fill(kc.ResumeArgs, p.Resume), nil, p.Allow)
			err := h.AgentStart(ctx, p.Name, p.Kind, pane, args, resumeTimeout)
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
			session = state.NewID() // never reuse an id: a CLI may refuse one it knows
			sess = []string{kc.SessionFlag, session}
		}
		args := Args(kc, p.Model, p.Effort, roleFile, nil, sess, p.Allow)
		if err := h.AgentStart(ctx, p.Name, p.Kind, pane, args, freshTimeout); err != nil && !herdr.IsCode(err, "agent_not_ready") {
			return res, fmt.Errorf("start coordinator: %w", err)
		}
		werr := waitReady(ctx, h, p, pane)
		if kc.RoleFlag == "" {
			// this kind learns its role from the first prompt (a resumed
			// session has it already): without it, it is no coordinator
			err := werr
			if err == nil {
				err = sendGuide(ctx, h, p.Name, p.Guide)
			}
			if err != nil {
				// renamed, so neither a rerun of `sup start` nor the daemon
				// takes it for the coordinator
				if rerr := h.AgentRename(ctx, p.Name, p.Name+"-noguide"); rerr != nil {
					return res, fmt.Errorf("the coordinator in pane %s did not get its role guide (%v), and renaming it failed (%v): "+
						"it still carries the coordinator's name. Close pane %s before running `sup start` again", pane, err, rerr, pane)
				}
				return res, fmt.Errorf("the coordinator in pane %s did not get its role guide (%v); it was renamed %s-noguide. "+
					"Close that pane (or answer what it waits for, then close it) and run `sup start` again", pane, err, p.Name)
			}
		} else if werr != nil {
			res.Warn = werr.Error() // its role is in its system prompt; the daemon waits until it takes input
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

// waitReady waits until the coordinator takes input, answering the startup
// dialogs the kind's auto_keys know.
func waitReady(ctx context.Context, h Herdr, p Plan, pane string) error {
	wait := p.Cfg.Timing.StartupWait.Duration
	if wait <= 0 {
		wait = time.Minute
	}
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		ag, err := h.AgentGet(ctx, p.Name)
		if err == nil {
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

var pollEvery = time.Second

// sendGuide types the role guide, retrying while the agent is not ready.
func sendGuide(ctx context.Context, h Herdr, name, guide string) error {
	var err error
	for i := 0; i < 10; i++ {
		if err = h.AgentPrompt(ctx, name, guide); err == nil || !herdr.IsCode(err, "agent_not_ready") {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollEvery):
		}
	}
	return err
}

func fill(tmpl []string, id string) []string {
	out := make([]string, len(tmpl))
	for i, a := range tmpl {
		out[i] = strings.ReplaceAll(a, "{}", id)
	}
	return out
}

// sessionFound reports whether a session can be resumed. Only claude's
// transcripts are checked (an empty session leaves none, and resuming it
// fails); other kinds are tried.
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
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	if err1 != nil || err2 != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return ra == rb
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// bases lists tracker.bases for the guide ("" unless several, on a tracker
// that records an issue's branch).
func bases(cfg *config.Config, trackerName string) string {
	if !tracker.IssueBranches(trackerName) || len(cfg.Tracker.Bases) < 2 {
		return ""
	}
	return "`" + strings.Join(cfg.Tracker.Bases, "`, `") + "`"
}
