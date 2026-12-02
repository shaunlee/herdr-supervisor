// Package config loads the per-repo supervisor configuration (.supervisor/config.toml).
package config

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

const Dir = ".supervisor"

type Duration struct{ time.Duration }

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	d.Duration = v
	return err
}

func (d Duration) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

type Tracker struct {
	// Kind: auto|github|gitea|gitlab|jira|none
	Kind string `toml:"kind"`
	// Repo overrides OWNER/REPO detection (passed as -R to gh/gt/glab).
	Repo string `toml:"repo"`
	// Issues with any of these labels are never dispatched.
	ExcludeLabels []string `toml:"exclude_labels"`
	// If set, only issues carrying at least one of these labels are dispatched.
	IncludeLabels []string `toml:"include_labels"`
	// If set, only issues opened by these users are dispatched. Recommended for
	// public repos: workers run with bypassed permissions.
	Authors []string `toml:"authors"`
	// Accounts whose sup claim comments are honored besides your own login and
	// the issue's current assignees (assigning requires write access, so a
	// drive-by commenter cannot forge a claim).
	ClaimAuthors []string `toml:"claim_authors"`
	// Bases: the branches issues target (Gitea: the issue's ref), when more
	// than one. Then an issue must name one of them to be dispatched; the
	// work merges into that branch. Empty: issues without a ref target the
	// base branch (policy.base_branch).
	Bases []string `toml:"bases"`
	// Jira-only settings (issues come from Jira, PRs from CodeHost).
	JiraProject string `toml:"jira_project"`
	JiraJQL     string `toml:"jira_jql"`
	CodeHost    string `toml:"code_host"`
}

type Limits struct {
	MaxAgents       int     `toml:"max_agents"`
	MaxLoad         float64 `toml:"max_load"`     // 1-min load average / ncpu
	MaxMem          float64 `toml:"max_mem"`      // used memory ratio
	AgentMemMB      int     `toml:"agent_mem_mb"` // estimated RAM per agent
	MaxReviewRounds int     `toml:"max_review_rounds"`
}

type Timing struct {
	Poll        Duration `toml:"poll"`
	Reconcile   Duration `toml:"reconcile"`
	IdleGrace   Duration `toml:"idle_grace"`
	Stall       Duration `toml:"stall"`
	MaxNudges   int      `toml:"max_nudges"`
	Remind      Duration `toml:"remind"`
	StartupWait Duration `toml:"startup_wait"`
	// FYIBatch holds FYI messages back so they don't wake the coordinator one
	// by one: they go out with the next message that needs it, or once the
	// oldest has waited this long. 0 delivers every FYI at once.
	FYIBatch Duration `toml:"fyi_batch"`
	// StaleClaim: a foreign claim that is alive (fresh heartbeat) but has no
	// agent working on it, or an old claim without heartbeats, is offered for
	// takeover after this long. Claims with a "working" heartbeat never go stale.
	StaleClaim Duration `toml:"stale_claim"`
	// OwnerCheck: how often to re-verify that our claims still stand.
	OwnerCheck Duration `toml:"owner_check"`
	// Heartbeat: how often a running daemon refreshes its claim comments.
	Heartbeat Duration `toml:"heartbeat"`
	// HeartbeatTimeout: a remote claim whose heartbeat is older than this is
	// treated as abandoned (machine or sup down), regardless of task length.
	HeartbeatTimeout Duration `toml:"heartbeat_timeout"`
	// WaitLabel: an issue labelled blocked or question (it waits for
	// something) comes back to the coordinator after this long.
	WaitLabel Duration `toml:"wait_label"`
}

type Policy struct {
	AutoDispatch      bool              `toml:"auto_dispatch"`
	AutoReview        bool              `toml:"auto_review"`
	ReviewExternalPRs bool              `toml:"review_external_prs"`
	DefaultRole       string            `toml:"default_role"`
	RoleByLabel       map[string]string `toml:"role_by_label"`
	BaseBranch        string            `toml:"base_branch"`
	// Mode: "solo" (one developer, possibly several machines) or "team"
	// (several people). Team mode never auto-takes-over other people's claims
	// and does not dispatch issues assigned to you that sup has not claimed.
	Mode string `toml:"mode"`
	// Claims: assign + claim-comment every issue/PR a worker takes.
	Claims bool `toml:"claims"`
	// AutoUpgrade: re-exec the daemon when the sup binary changes.
	AutoUpgrade bool `toml:"auto_upgrade"`
	// SyncBase: keep the local base branch (e.g. main) fast-forwarded to
	// origin's as PRs merge, where that cannot lose work.
	SyncBase bool `toml:"sync_base"`
	// Rerere: turn on git's rerere (reuse of recorded conflict resolutions)
	// for the repository when rerere.enabled is not set anywhere.
	Rerere bool `toml:"rerere"`
	// DeleteMergedBranches: after a verified merge, delete the PR's remote
	// sup/* branch (only while it is still at the merged commit).
	DeleteMergedBranches bool `toml:"delete_merged_branches"`
	// Acceptance (role qa): start one when a milestone's issues are all
	// done (QAMilestones), and when every issue is (QAFull). After
	// QAMaxRounds rounds that keep filing issues, the next waits for the
	// coordinator.
	QAMilestones bool `toml:"qa_milestones"`
	QAFull       bool `toml:"qa_full"`
	QAMaxRounds  int  `toml:"qa_max_rounds"`
	// Workers run incremental tests by default (what the change touches).
	// Issues with one of these labels need the full suite (phase wrap-up,
	// release, or a human asked for it); adding the label mid-work tells the
	// running workers.
	FullTestLabels []string `toml:"full_test_labels"`
	// CoverageTarget is the line coverage (percent) new and changed code must
	// reach, in unit tests and in e2e tests. 0 = no number, just "high".
	CoverageTarget int `toml:"coverage_target"`
}

// AgentKind describes how to launch one herdr agent kind.
type AgentKind struct {
	Args []string `toml:"args"`
	// RoleFlag passes the rendered role file, e.g. "--append-system-prompt-file".
	// Empty means the role text is sent with the first prompt.
	RoleFlag string `toml:"role_flag"`
	// AutoKeys answers known startup dialogs: regex on the screen -> keys.
	AutoKeys []AutoKey `toml:"auto_keys"`
	// InputLine finds the input box on screen (last match, group 1 = typed text);
	// InputPlaceholder matches placeholder text that means "empty". Used to avoid
	// injecting supervisor messages while the human is typing to the coordinator.
	InputLine        string `toml:"input_line"`
	InputPlaceholder string `toml:"input_placeholder"`
	// SessionFlag starts the agent with a supervisor-chosen session id
	// (claude: --session-id <uuid>), so claims can name the session up front.
	SessionFlag string `toml:"session_flag"`
	// ModelFlag / EffortFlag pass [roles.*] model and effort to the CLI.
	// EffortValue formats the effort value ("{}" = the level), for CLIs
	// without a dedicated flag (codex: -c model_reasoning_effort={}).
	ModelFlag   string `toml:"model_flag"`
	EffortFlag  string `toml:"effort_flag"`
	EffortValue string `toml:"effort_value"`
	// CoordinatorArgs replace Args for the coordinator. Workers run with
	// Args (approvals bypassed); the coordinator should not, since it reads
	// untrusted issue text. claude gets a sup-only --allowedTools list instead.
	CoordinatorArgs []string `toml:"coordinator_args"`
	// ResumeArgs continue a session ("{}" = its id), placed first (codex
	// takes a subcommand). Used to bring the coordinator back after a restart.
	ResumeArgs []string `toml:"resume_args"`
	// ExitCommand is typed to make the CLI quit (claude: /exit); empty means
	// `sup coordinator restart` refuses this kind.
	ExitCommand string `toml:"exit_command"`
	// UpgradeCmd upgrades the CLI, run in the coordinator's pane by
	// `sup coordinator restart --upgrade`. Only from config, never from a request.
	UpgradeCmd string `toml:"upgrade_cmd"`
}

// RoleConf is one [roles.<name>] entry. Empty fields inherit: agent from the
// role file's kind, then [roles.default]; model and effort from
// [roles.default] only when the role runs the same agent (model names and
// levels are agent specific).
type RoleConf struct {
	Agent  string `toml:"agent"`  // herdr agent kind: claude, codex, pi, agy, grok, gemini, ...
	Model  string `toml:"model"`  // passed to the agent's model flag
	Effort string `toml:"effort"` // thinking / reasoning level, e.g. low, medium, high, xhigh, max
	// Args are extra CLI args for the role's workers, after the agent kind's
	// args and the role file's. The coordinator does not use them (see
	// [agents.<kind>] coordinator_args).
	Args []string `toml:"args"`
	// MaxAgents caps how many of the role's agents run at once, in-flight
	// work (reviewers, replacement workers) included. 0 = no cap. Only the
	// role's own entry counts, not [roles.default].
	MaxAgents int `toml:"max_agents"`
	// PickDirection: a human picks the design direction before the role's
	// work is implemented and reviewed (see PicksDirection). nil = the
	// built-in default: on for designer.
	PickDirection *bool `toml:"pick_direction"`
}

type AutoKey struct {
	Match string   `toml:"match"`
	Keys  []string `toml:"keys"`
}

// Machine holds machine-wide settings (only read from the global config).
type Machine struct {
	MaxAgentsTotal int            `toml:"max_agents_total"`
	Priority       map[string]int `toml:"priority"`
}

type Config struct {
	Team        string               `toml:"team"`
	Coordinator string               `toml:"coordinator"` // herdr pane id or agent name
	Workspace   string               `toml:"workspace"`   // herdr workspace id for role tabs
	Tracker     Tracker              `toml:"tracker"`
	Limits      Limits               `toml:"limits"`
	Timing      Timing               `toml:"timing"`
	Policy      Policy               `toml:"policy"`
	Agents      map[string]AgentKind `toml:"agents"`
	// Roles picks the coding agent, model and thinking level per role:
	// [roles.default] for every agent (coordinator included),
	// [roles.coordinator], and role names ([roles.coder], [roles.reviewer]...).
	Roles   map[string]RoleConf `toml:"roles"`
	Machine Machine             `toml:"machine"`

	// Derived, not serialized.
	Root string `toml:"-"`
}

// WaitLabel: an exclude label that says the issue waits for something, not
// that it was decided against; such an issue comes back after wait_label.
func WaitLabel(l string) bool {
	switch strings.ToLower(l) {
	case "blocked", "question":
		return true
	}
	return false
}

// ParkLabel is the label that leaves an issue for later: backlog when the
// team excludes it, else the first exclude label that is a decision ("" if
// none is).
func (t Tracker) ParkLabel() string {
	first := ""
	for _, l := range t.ExcludeLabels {
		switch {
		case strings.EqualFold(l, "backlog"):
			return l
		case first == "" && !WaitLabel(l) && !strings.EqualFold(l, "wontfix"):
			first = l
		}
	}
	return first
}

func Default(root string) *Config {
	return &Config{
		Team: TeamName(filepath.Base(root)),
		Tracker: Tracker{
			Kind:          "auto",
			ExcludeLabels: []string{"backlog", "sup:skip", "wontfix", "blocked", "question"},
		},
		Limits: Limits{MaxAgents: 6, MaxLoad: 0.85, MaxMem: 0.88, AgentMemMB: 700, MaxReviewRounds: 5},
		Timing: Timing{
			Poll:             Duration{3 * time.Second},
			Reconcile:        Duration{30 * time.Second},
			IdleGrace:        Duration{90 * time.Second},
			Stall:            Duration{45 * time.Minute},
			MaxNudges:        2,
			Remind:           Duration{15 * time.Minute},
			StartupWait:      Duration{120 * time.Second},
			FYIBatch:         Duration{30 * time.Minute},
			StaleClaim:       Duration{6 * time.Hour},
			Heartbeat:        Duration{10 * time.Minute},
			HeartbeatTimeout: Duration{45 * time.Minute},
			OwnerCheck:       Duration{5 * time.Minute},
			WaitLabel:        Duration{7 * 24 * time.Hour},
		},
		Policy: Policy{
			AutoDispatch:         true,
			AutoReview:           true,
			Mode:                 "solo",
			Claims:               true,
			AutoUpgrade:          true,
			SyncBase:             true,
			Rerere:               true,
			DeleteMergedBranches: true,
			QAMilestones:         true,
			QAFull:               true,
			QAMaxRounds:          3,
			FullTestLabels:       []string{"full-test", "release", "milestone"},
			CoverageTarget:       90,
			DefaultRole:          "coder",
			RoleByLabel: map[string]string{"research": "researcher", "investigation": "researcher",
				"docs": "writer", "documentation": "writer", "writing": "writer", "content": "writer", "blog": "writer",
				"design": "designer", FixLabel: "designer", "ui": "designer", "ux": "designer", "ux-audit": "ux-audit"},
		},
		Agents: map[string]AgentKind{
			"claude": {
				Args:     []string{"--dangerously-skip-permissions"},
				RoleFlag: "--append-system-prompt-file",
				AutoKeys: []AutoKey{
					{Match: `(?s)trust this folder|Do you trust`, Keys: []string{"down", "enter"}},
					{Match: `(?s)Bypass Permissions mode.*Yes, I accept`, Keys: []string{"down", "enter"}},
				},
				SessionFlag: "--session-id",
				ResumeArgs:  []string{"--resume", "{}"},
				ExitCommand: "/exit",
				// `command` skips shell functions that wrap claude with extra flags
				UpgradeCmd:       "command claude update",
				ModelFlag:        "--model",
				EffortFlag:       "--effort",
				InputLine:        `(?m)^[ \t]*[❯>][ \t\x{00a0}]*(.*)$`,
				InputPlaceholder: `^(Try ".*"|Press up to edit.*)?$`,
			},
			// role text goes with the first prompt (no system prompt file flag).
			// Bypass via config keys, not --dangerously-bypass-approvals-and-sandbox:
			// codex rejects that flag twice, and shell wrappers often add it.
			"codex": {Args: []string{"-c", "approval_policy=never", "-c", "sandbox_mode=danger-full-access"}, ModelFlag: "--model",
				ResumeArgs: []string{"resume", "{}"},
				EffortFlag: "-c", EffortValue: "model_reasoning_effort={}",
				AutoKeys: []AutoKey{{Match: `(?s)Trust this folder\?.*› 1\. Trust and continue`, Keys: []string{"enter"}}}},
			// pi has no approval prompts
			"pi": {RoleFlag: "--append-system-prompt", SessionFlag: "--session-id", ModelFlag: "--model", EffortFlag: "--thinking",
				ResumeArgs: []string{"--session-id", "{}"}},
			"agy": {Args: []string{"--dangerously-skip-permissions"}, ModelFlag: "--model", EffortFlag: "--effort",
				ResumeArgs: []string{"--conversation", "{}"},
				AutoKeys:   []AutoKey{{Match: `(?s)Do you trust the contents of this project\?.*> Yes, I trust this folder`, Keys: []string{"enter"}}}},
			// --permission-mode, not --always-approve: grok rejects that flag twice.
			// Role text goes with the first prompt: --rules takes text, and herdr
			// refuses multi-line arguments.
			"grok": {Args: []string{"--permission-mode", "bypassPermissions"}, SessionFlag: "--session-id",
				ResumeArgs: []string{"--resume", "{}"},
				ModelFlag:  "--model", EffortFlag: "--reasoning-effort"},
		},
		Roles: map[string]RoleConf{},
		Root:  root,
	}
}

var nameRe = regexp.MustCompile(`[^a-z0-9-]+`)

// TeamName turns a repo dir name into a short herdr-agent-name-safe prefix.
func TeamName(s string) string {
	s = strings.Trim(nameRe.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		s = "t" + s
	}
	if len(s) > 14 {
		s = strings.TrimRight(s[:14], "-")
	}
	return s
}

// RepoRoot returns the main working tree of the repository containing dir
// (resolving git worktrees back to the primary checkout).
func RepoRoot(dir string) (string, error) {
	cmd := exec.Command("git", "rev-parse", "--path-format=absolute", "--git-common-dir")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("not inside a git repository: %s", dir)
	}
	common := strings.TrimSpace(string(out))
	if filepath.Base(common) == ".git" {
		return filepath.Dir(common), nil
	}
	// bare/odd layout: fall back to toplevel
	cmd = exec.Command("git", "rev-parse", "--show-toplevel")
	cmd.Dir = dir
	out, err = cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func Path(root string) string { return filepath.Join(root, Dir, "config.toml") }

// Load reads config from root, layering it over defaults.
// GlobalDir holds the machine-wide config (~/.config/sup, or $SUP_CONFIG_HOME).
func GlobalDir() string {
	if d := os.Getenv("SUP_CONFIG_HOME"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "sup")
}

func GlobalPath() string { return filepath.Join(GlobalDir(), "config.toml") }

// Load builds the config for a repo: built-in defaults, then the machine-wide
// config, then the repo's .supervisor/config.toml.
func Load(root string) (*Config, error) {
	c := Default(root)
	// machine-wide layer: repo identity keys are ignored there
	team, coord, ws := c.Team, c.Coordinator, c.Workspace
	if err := overlay(c, GlobalPath()); err != nil {
		return nil, err
	}
	c.Team, c.Coordinator, c.Workspace = team, coord, ws
	// repo layer: [machine] is machine-wide only
	machine := c.Machine
	machine.Priority = maps.Clone(machine.Priority) // the repo overlay must not write into the global map
	if err := overlay(c, Path(root)); err != nil {
		return nil, err
	}
	c.Machine = machine
	c.Root = root
	c.Team = TeamName(c.Team)
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// Validate rejects values that would crash or wedge the daemon: loop
// intervals must be positive, and screen patterns must compile (input_line
// needs a capture group for the typed text).
func (c *Config) Validate() error {
	var bad []string
	for name, d := range map[string]Duration{"timing.poll": c.Timing.Poll, "timing.reconcile": c.Timing.Reconcile} {
		if d.Duration <= 0 {
			bad = append(bad, fmt.Sprintf("%s must be positive, not %q", name, d.Duration))
		}
	}
	kinds := make([]string, 0, len(c.Agents))
	for k := range c.Agents {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		a := c.Agents[k]
		if a.InputLine != "" {
			if re, err := regexp.Compile(a.InputLine); err != nil {
				bad = append(bad, fmt.Sprintf("agents.%s.input_line: %v", k, err))
			} else if re.NumSubexp() < 1 {
				bad = append(bad, fmt.Sprintf("agents.%s.input_line needs a capture group for the typed text", k))
			}
		}
		for i, ak := range a.AutoKeys {
			if _, err := regexp.Compile(ak.Match); err != nil {
				bad = append(bad, fmt.Sprintf("agents.%s.auto_keys[%d].match: %v", k, i, err))
			}
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("config: %s", strings.Join(bad, "; "))
	}
	return nil
}

// LoadGlobal returns built-in defaults plus the machine-wide config only.
func LoadGlobal() (*Config, error) {
	c := Default("")
	if err := overlay(c, GlobalPath()); err != nil {
		return nil, err
	}
	return c, nil
}

// overlay decodes the TOML file at path over c (missing file = no-op).
func overlay(c *Config, path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defAgents, defRoles := c.Agents, c.Roles
	c.Agents, c.Roles = nil, nil
	md, err := toml.Decode(string(b), c)
	if err != nil {
		c.Agents, c.Roles = defAgents, defRoles
		return fmt.Errorf("%s: %w", path, err)
	}
	// [roles.*]: a repo setting only the model keeps the global agent
	fileRoles := c.Roles
	c.Roles = defRoles
	if c.Roles == nil {
		c.Roles = map[string]RoleConf{}
	}
	for name, fr := range fileRoles {
		r := c.Roles[name]
		set := func(f string) bool { return md.IsDefined("roles", name, f) }
		if set("agent") {
			r.Agent = fr.Agent
		}
		if set("model") {
			r.Model = fr.Model
		}
		if set("effort") {
			r.Effort = fr.Effort
		}
		if set("args") {
			r.Args = fr.Args
		}
		if set("max_agents") {
			r.MaxAgents = fr.MaxAgents
		}
		if set("pick_direction") {
			r.PickDirection = fr.PickDirection
		}
		c.Roles[name] = r
	}
	// merge agent kinds field by field so a partial override keeps the defaults
	file := c.Agents
	c.Agents = defAgents
	for kind, fk := range file {
		k, ok := c.Agents[kind]
		if !ok {
			c.Agents[kind] = fk
			continue
		}
		set := func(f string) bool { return md.IsDefined("agents", kind, f) }
		if set("args") {
			k.Args = fk.Args
		}
		if set("role_flag") {
			k.RoleFlag = fk.RoleFlag
		}
		if set("auto_keys") {
			k.AutoKeys = fk.AutoKeys
		}
		if set("input_line") {
			k.InputLine = fk.InputLine
		}
		if set("input_placeholder") {
			k.InputPlaceholder = fk.InputPlaceholder
		}
		if set("session_flag") {
			k.SessionFlag = fk.SessionFlag
		}
		if set("resume_args") {
			k.ResumeArgs = fk.ResumeArgs
		}
		if set("exit_command") {
			k.ExitCommand = fk.ExitCommand
		}
		if set("upgrade_cmd") {
			k.UpgradeCmd = fk.UpgradeCmd
		}
		if set("model_flag") {
			k.ModelFlag = fk.ModelFlag
		}
		if set("effort_flag") {
			k.EffortFlag = fk.EffortFlag
		}
		if set("effort_value") {
			k.EffortValue = fk.EffortValue
		}
		if set("coordinator_args") {
			k.CoordinatorArgs = fk.CoordinatorArgs
		}
		c.Agents[kind] = k
	}
	return nil
}

// DefaultAgent is the agent kind used when nothing more specific is set.
const DefaultAgent = "claude"

// Pick is the resolved agent setup for one role.
type Pick struct {
	Agent  string // herdr agent kind
	Model  string // "" = not set here (role file args or the CLI's own default)
	Effort string
	Args   []string // extra worker args from [roles.<role>] or [roles.default]
	// Inherited marks model/effort taken from [roles.default]; a --model in
	// the role file beats an inherited model but not the role's own entry.
	ModelInherited, EffortInherited bool
}

// FixLabel marks a design issue whose fix is spelled out (ux-audit files
// its smaller findings with it): it is built as described, without a human
// picking a direction first. Only ux-audit is told about it, so it is left
// out of RoleLabels: an agent filing a design issue must not skip the pick.
const FixLabel = "design-fix"

// canonicalLabel is the label named first for a built-in role: the one agents
// put on the issues they file for it.
var canonicalLabel = map[string]string{"writer": "docs", "researcher": "research", "designer": "design", "ux-audit": "ux-audit"}

// RoleLabels says which label sends an issue to which role, for the agents
// that file issues: "`docs` → writer (also `writing`), …; anything else →
// coder". hasRole leaves out roles this repo does not have. "" when no label
// picks a role.
func (p Policy) RoleLabels(hasRole func(string) bool) string {
	byRole := map[string][]string{}
	for l, r := range p.RoleByLabel {
		if hasRole(r) && r != p.DefaultRole && l != FixLabel {
			byRole[r] = append(byRole[r], l)
		}
	}
	if len(byRole) == 0 {
		return ""
	}
	var parts []string
	for _, r := range slices.Sorted(maps.Keys(byRole)) {
		ls := byRole[r]
		slices.SortFunc(ls, func(a, b string) int {
			switch canon := canonicalLabel[r]; {
			case a == canon:
				return -1
			case b == canon:
				return 1
			}
			return strings.Compare(a, b)
		})
		part := fmt.Sprintf("`%s` → %s", ls[0], r)
		if len(ls) > 1 {
			part += " (also `" + strings.Join(ls[1:], "`, `") + "`)"
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "; ") + "; anything else → " + p.DefaultRole
}

// screenRole is the built-in pick for a role that judges what it sees on
// screen: a model that reads images well, and its (design) skills even where
// [roles.default] turns skills off. It applies only on Agent, the agent the
// model name and the dropped flag belong to.
type screenRole struct {
	Agent, Model, Effort string
	Drop                 string // an inherited [roles.default] arg left out
}

var screenRoles = map[string]screenRole{
	"designer": {Agent: "claude", Model: "opus", Effort: "high", Drop: "--disable-slash-commands"},
	"ux-audit": {Agent: "claude", Model: "opus", Effort: "high", Drop: "--disable-slash-commands"},
}

// Resolve picks the agent, model and thinking level for a role. roleKind is
// the role file's kind ("" if it does not set one).
// Agent: [roles.<role>].agent, the role file's kind, [roles.default].agent, claude.
// Model/effort: the role's own entry, else the built-in pick of a screen
// role on its agent (its effort only where [roles.default] sets none), else
// [roles.default] if same agent.
func (c *Config) Resolve(role, roleKind string) Pick {
	own, def := c.Roles[role], c.Roles["default"]
	defAgent := def.Agent
	if defAgent == "" {
		defAgent = DefaultAgent
	}
	p := Pick{Agent: own.Agent, Model: own.Model, Effort: own.Effort}
	if p.Agent == "" {
		p.Agent = roleKind
	}
	if p.Agent == "" {
		p.Agent = defAgent
	}
	screen, isScreen := screenRoles[role]
	isScreen = isScreen && p.Agent == screen.Agent
	if isScreen {
		if p.Model == "" {
			p.Model, p.ModelInherited = screen.Model, true
		}
		if p.Effort == "" && !(p.Agent == defAgent && def.Effort != "") {
			p.Effort, p.EffortInherited = screen.Effort, true
		}
	}
	if p.Agent == defAgent {
		if p.Model == "" && def.Model != "" {
			p.Model, p.ModelInherited = def.Model, true
		}
		if p.Effort == "" && def.Effort != "" {
			p.Effort, p.EffortInherited = def.Effort, true
		}
		if own.Args == nil {
			p.Args = def.Args
		}
	}
	if isScreen && own.Args == nil {
		p.Args = slices.DeleteFunc(slices.Clone(p.Args), func(a string) bool { return a == screen.Drop })
	}
	if own.Args != nil {
		p.Args = own.Args // an empty list drops [roles.default]'s
	}
	return p
}

// directionRoles pick their direction with a human unless the config
// says otherwise.
var directionRoles = map[string]bool{"designer": true}

// PicksDirection: the role's work waits for a human to pick its direction
// (options first, then the picked one is built and reviewed). Only the
// role's own entry counts, not [roles.default].
func (c *Config) PicksDirection(role string) bool {
	if v := c.Roles[role].PickDirection; v != nil {
		return *v
	}
	return directionRoles[role]
}

// RoleCap is how many agents of role may run at once (0 = no cap).
func (c *Config) RoleCap(role string) int {
	return max(c.Roles[role].MaxAgents, 0)
}

// Priority returns this repo's machine-wide priority (by team name or repo path).
func (c *Config) Priority() int {
	if p, ok := c.Machine.Priority[c.Root]; ok {
		return p
	}
	return c.Machine.Priority[c.Team]
}

// GlobalTemplate is written by `sup init --global`.
const GlobalTemplate = `# Machine-wide supervisor config, shared by every repo's sup daemon.
# Repo configs (.supervisor/config.toml) override everything except [machine].

[machine]
# Total agents across all repos' teams (0 = no total cap; resources still gate).
max_agents_total = 0

# When resources are tight, teams with a higher priority start agents first.
# Key: team name (shown by "sup ls") or absolute repo path. Default 0.
[machine.priority]
# "my-main-repo" = 10
# "/Users/me/devel/side-project" = -5

# Resource limits apply to every launch on this machine.
[limits]
# max_load = 0.85        # 1-min load / CPU count
# max_mem = 0.88         # used memory ratio
# agent_mem_mb = 700     # estimated RAM per agent
# max_agents = 6         # per-repo cap for new items (repos may override)

# Coding agent, model and thinking level per role, for every repo (repos
# override field by field). [roles.default] applies to all agents, the
# coordinator included; [roles.<role>] overrides it.
# [roles.default]
# agent = "claude"       # claude | codex | pi | agy | grok | gemini | ... (herdr agent kinds)
# model = "sonnet"
# effort = "high"        # thinking level
# args = ["--disable-slash-commands"]  # extra worker args (not the coordinator): no skill list in each worker's context
# [roles.reviewer]
# model = "opus"
# effort = "max"
# max_agents = 2         # at most this many of the role at once, reviews included (0 = no cap)
`

// WriteGlobalTemplate creates the machine-wide config if missing.
func WriteGlobalTemplate() (bool, error) {
	if _, err := os.Stat(GlobalPath()); err == nil {
		return false, nil
	}
	if err := os.MkdirAll(GlobalDir(), 0o755); err != nil {
		return false, err
	}
	return true, os.WriteFile(GlobalPath(), []byte(GlobalTemplate), 0o644)
}

// Template is the commented starter config written by `sup init`. Only values
// that differ from the built-in defaults belong in a repo's config, so later
// default improvements keep reaching existing repos.
const Template = `# Supervisor config. Anything not set here uses the built-in defaults
# (see: sup init --print-defaults).
team = %q
coordinator = ""   # set by "sup start" / "sup up"
workspace = ""     # herdr workspace for role tabs; set by "sup start" / "sup up"

[tracker]
kind = %q          # auto | github | gitea | gitlab | jira | none
# repo = "owner/name"                       # override remote detection
# include_labels = ["agent"]                # only dispatch issues with one of these labels (the others are asked about)
# authors = ["your-login"]                  # only dispatch issues opened by these users (recommended for public repos)
# exclude_labels = ["backlog", "sup:skip", "wontfix", "blocked", "question"]  # left alone; blocked/question come back after wait_label
# bases = ["main", "dev"]                   # issues target several branches (Gitea: the issue's ref); one without a ref is asked about

[limits]
# max_agents = 6
# max_load = 0.85        # 1-min load / CPU count
# max_mem = 0.88         # used memory ratio
# agent_mem_mb = 700
# max_review_rounds = 5

[policy]
# auto_dispatch = true
# auto_review = true
# mode = "solo"          # solo | team (several people work on this repo)
# claims = true          # assign + claim-comment what workers take
# auto_upgrade = true    # re-exec the daemon when the sup binary is rebuilt
# sync_base = true       # fast-forward the local base branch (main) to origin after merges, only when that loses nothing
# rerere = true          # turn on git rerere (reuse conflict resolutions) unless rerere.enabled is set already
# delete_merged_branches = true  # delete a merged PR's remote sup/* branch (only while it is at the merged commit)
# qa_milestones = true   # acceptance (role qa) when every issue of a milestone is done
# qa_full = true         # full acceptance when every issue is done
# qa_max_rounds = 3      # rounds that keep filing issues before the coordinator decides
# full_test_labels = ["full-test", "release", "milestone"]  # these issues run the full test suite (default: incremental only)
# coverage_target = 90   # %% line coverage for new/changed code, unit and e2e

[timing]
# fyi_batch = "30m"          # FYIs wait for the next decision (or this long) instead of waking the coordinator; "0" = at once
# stall = "45m"              # frozen screen + idle process tree for this long = stuck
# heartbeat = "10m"          # refresh our claim comments
# heartbeat_timeout = "45m"  # a remote claim without heartbeat for this long = probably abandoned
# stale_claim = "6h"         # alive claim with no agent working (held/waiting) before asking
# wait_label = "168h"        # an issue labelled blocked/question this long goes back to the coordinator
# review_external_prs = false
# default_role = "coder"
# base_branch = "main"
# [policy.role_by_label]
# docs = "writer"
# research = "researcher"
# ui = "designer"
# ux-audit = "ux-audit"

# Coding agent, model and thinking level per role. Unset fields inherit from
# [roles.default] (model/effort only when the agent is the same).
# [roles.default]        # every agent, coordinator included
# agent = "claude"       # claude | codex | pi | agy | grok | gemini | ... (herdr agent kinds)
# model = "sonnet"
# effort = "high"        # thinking level: low | medium | high | xhigh | max (per agent)
# args = ["--disable-slash-commands"]  # extra worker args (not the coordinator); this one saves the skill list on every call
# [roles.coordinator]
# model = "opus"
# [roles.coder]
# agent = "codex"
# model = "gpt-5.5"
# effort = "high"
# [roles.reviewer]
# model = "opus"
# effort = "max"
# max_agents = 2         # at most this many of the role at once, reviews included (0 = no cap; not inherited from [roles.default])
# [roles.designer]       # designer and ux-audit on claude default to opus, effort high, and drop --disable-slash-commands
# pick_direction = true  # a human picks from the designer's options before it is built and reviewed (designer: on by default)
# model = "opus"
`

// WriteTemplate creates the starter config if none exists.
func WriteTemplate(root, team, trackerKind string) (bool, error) {
	if _, err := os.Stat(Path(root)); err == nil {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Join(root, Dir), 0o755); err != nil {
		return false, err
	}
	return true, os.WriteFile(Path(root), []byte(fmt.Sprintf(Template, team, trackerKind)), 0o644)
}

// DefaultsTOML renders the full built-in defaults (for reference).
func DefaultsTOML(root string) string {
	var buf bytes.Buffer
	_ = toml.NewEncoder(&buf).Encode(Default(root))
	return buf.String()
}

var topKeyRe = regexp.MustCompile(`^([a-z_]+)\s*=`)

// SetTopLevel updates (or inserts) top-level string keys, leaving the rest of the file untouched.
func SetTopLevel(root string, kv map[string]string) error {
	b, err := os.ReadFile(Path(root))
	if err != nil {
		return err
	}
	lines := strings.Split(string(b), "\n")
	done := map[string]bool{}
	firstSection := len(lines)
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "[") {
			firstSection = i
			break
		}
		if m := topKeyRe.FindStringSubmatch(t); m != nil {
			if v, ok := kv[m[1]]; ok {
				lines[i] = fmt.Sprintf("%s = %q", m[1], v)
				done[m[1]] = true
			}
		}
	}
	var add []string
	for k, v := range kv {
		if !done[k] {
			add = append(add, fmt.Sprintf("%s = %q", k, v))
		}
	}
	sort.Strings(add)
	lines = append(lines[:firstSection], append(add, lines[firstSection:]...)...)
	return os.WriteFile(Path(root), []byte(strings.Join(lines, "\n")), 0o644)
}

// SocketPath is the daemon's control socket. Kept short for macOS sun_path limits.
func SocketPath(root string) string {
	h := sha1.Sum([]byte(root))
	dir := os.Getenv("SUP_STATE_DIR")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".local", "state", "sup")
	}
	return filepath.Join(dir, TeamName(filepath.Base(root))+"-"+hex.EncodeToString(h[:4])+".sock")
}

func (c *Config) StateDir() string    { return filepath.Join(c.Root, Dir) }
func (c *Config) WorktreeDir() string { return filepath.Join(c.Root, Dir, "worktrees") }
func (c *Config) RunDir() string      { return filepath.Join(c.Root, Dir, "run") }

// ScratchDir is an agent's private directory for report files and other
// temporaries ($SUP_SCRATCH). It lives outside every worktree (an untracked
// file there would keep the worktree from being removed) and the supervisor
// deletes it when the agent goes, so nothing is left in /tmp.
func (c *Config) ScratchDir(agent string) string { return filepath.Join(c.RunDir(), "scratch", agent) }

// EnsureGitExclude keeps .supervisor/ out of git status.
func EnsureGitExclude(root string) error {
	p := filepath.Join(root, ".git", "info", "exclude")
	b, _ := os.ReadFile(p)
	if strings.Contains(string(b), "/"+Dir+"/") {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString("\n/" + Dir + "/\n")
	return err
}

// SetFlag replaces every "flag <value>" / "flag=<value>" whose value matches
// format with one "flag <formatted value>" at the end. format is "" or "{}"
// for plain values, or e.g. "model_reasoning_effort={}" for codex's "-c":
// only -c pairs setting that key are replaced. A kind without the flag is
// left alone.
func SetFlag(args []string, flag, format, value string) []string {
	if flag == "" {
		return args
	}
	if format == "" {
		format = "{}"
	}
	prefix := format[:strings.Index(format+"{}", "{}")]
	out := make([]string, 0, len(args)+2)
	for i := 0; i < len(args); i++ {
		if args[i] == flag && i+1 < len(args) && strings.HasPrefix(args[i+1], prefix) {
			i++
			continue
		}
		if v, ok := strings.CutPrefix(args[i], flag+"="); ok && strings.HasPrefix(v, prefix) {
			continue
		}
		out = append(out, args[i])
	}
	return append(out, flag, strings.ReplaceAll(format, "{}", value))
}
