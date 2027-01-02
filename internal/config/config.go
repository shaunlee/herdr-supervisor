// Package config loads the per-repo supervisor configuration (.supervisor/config.toml).
package config

import (
	"bytes"
	"cmp"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

const (
	Dir          = ".supervisor"
	DefaultAgent = "claude"
	FixLabel     = "design-fix"
)

type Duration struct{ time.Duration }

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	d.Duration = v
	return err
}
func (d Duration) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

type Tracker struct {
	Kind          string   `toml:"kind"`
	Repo          string   `toml:"repo"`
	ExcludeLabels []string `toml:"exclude_labels"`
	IncludeLabels []string `toml:"include_labels"`
	Authors       []string `toml:"authors"`
	ClaimAuthors  []string `toml:"claim_authors"`
	Bases         []string `toml:"bases"`
	JiraProject   string   `toml:"jira_project"`
	JiraJQL       string   `toml:"jira_jql"`
	CodeHost      string   `toml:"code_host"`
}

type Limits struct {
	MaxAgents       int     `toml:"max_agents"`
	MaxLoad         float64 `toml:"max_load"`
	MaxMem          float64 `toml:"max_mem"`
	AgentMemMB      int     `toml:"agent_mem_mb"`
	MaxReviewRounds int     `toml:"max_review_rounds"`
}

type Timing struct {
	Poll             Duration `toml:"poll"`
	Reconcile        Duration `toml:"reconcile"`
	IdleGrace        Duration `toml:"idle_grace"`
	Stall            Duration `toml:"stall"`
	MaxNudges        int      `toml:"max_nudges"`
	Remind           Duration `toml:"remind"`
	StartupWait      Duration `toml:"startup_wait"`
	FYIBatch         Duration `toml:"fyi_batch"`
	StaleClaim       Duration `toml:"stale_claim"`
	OwnerCheck       Duration `toml:"owner_check"`
	Heartbeat        Duration `toml:"heartbeat"`
	HeartbeatTimeout Duration `toml:"heartbeat_timeout"`
	WaitLabel        Duration `toml:"wait_label"`
	SessionKeepDays  int      `toml:"session_keep_days"`
}

type Policy struct {
	AutoDispatch         bool              `toml:"auto_dispatch"`
	AutoReview           bool              `toml:"auto_review"`
	ReviewExternalPRs    bool              `toml:"review_external_prs"`
	DefaultRole          string            `toml:"default_role"`
	RoleByLabel          map[string]string `toml:"role_by_label"`
	BaseBranch           string            `toml:"base_branch"`
	Mode                 string            `toml:"mode"`
	Claims               bool              `toml:"claims"`
	AutoUpgrade          bool              `toml:"auto_upgrade"`
	SyncBase             bool              `toml:"sync_base"`
	Rerere               bool              `toml:"rerere"`
	DeleteMergedBranches bool              `toml:"delete_merged_branches"`
	QAMilestones         bool              `toml:"qa_milestones"`
	QAFull               bool              `toml:"qa_full"`
	QAMaxRounds          int               `toml:"qa_max_rounds"`
	FullTestLabels       []string          `toml:"full_test_labels"`
	CoverageTarget       int               `toml:"coverage_target"`
}

type AgentKind struct {
	Args             []string  `toml:"args"`
	RoleFlag         string    `toml:"role_flag"`
	AutoKeys         []AutoKey `toml:"auto_keys"`
	InputLine        string    `toml:"input_line"`
	InputPlaceholder string    `toml:"input_placeholder"`
	SessionFlag      string    `toml:"session_flag"`
	ModelFlag        string    `toml:"model_flag"`
	EffortFlag       string    `toml:"effort_flag"`
	EffortValue      string    `toml:"effort_value"`
	CoordinatorArgs  []string  `toml:"coordinator_args"`
	ResumeArgs       []string  `toml:"resume_args"`
	ExitCommand      string    `toml:"exit_command"`
	UpgradeCmd       string    `toml:"upgrade_cmd"`
}

type RoleConf struct {
	Agent         string   `toml:"agent"`
	Model         string   `toml:"model"`
	Effort        string   `toml:"effort"`
	Args          []string `toml:"args"`
	MaxAgents     int      `toml:"max_agents"`
	PickDirection *bool    `toml:"pick_direction"`
}

type AutoKey struct {
	Match string   `toml:"match"`
	Keys  []string `toml:"keys"`
}

type Machine struct {
	MaxAgentsTotal int            `toml:"max_agents_total"`
	Priority       map[string]int `toml:"priority"`
}

type Config struct {
	Team    string               `toml:"-"`
	Tracker Tracker              `toml:"tracker"`
	Limits  Limits               `toml:"limits"`
	Timing  Timing               `toml:"timing"`
	Policy  Policy               `toml:"policy"`
	Agents  map[string]AgentKind `toml:"agents"`
	Roles   map[string]RoleConf  `toml:"roles"`
	Machine Machine              `toml:"machine"`
	Root    string               `toml:"-"`
}

func WaitLabel(l string) bool {
	return strings.EqualFold(l, "blocked") || strings.EqualFold(l, "question")
}

func (t Tracker) ParkLabel() string {
	first := ""
	for _, l := range t.ExcludeLabels {
		if strings.EqualFold(l, "backlog") {
			return l
		}
		if first == "" && !WaitLabel(l) && !strings.EqualFold(l, "wontfix") {
			first = l
		}
	}
	return first
}

func Default(root string) *Config {
	return &Config{
		Team:    teamFor(root),
		Tracker: Tracker{Kind: "auto", ExcludeLabels: []string{"backlog", "sup:skip", "wontfix", "blocked", "question"}},
		Limits:  Limits{MaxAgents: 6, MaxLoad: 0.85, MaxMem: 0.88, AgentMemMB: 700, MaxReviewRounds: 5},
		Timing: Timing{
			Poll: Duration{3 * time.Second}, Reconcile: Duration{30 * time.Second}, IdleGrace: Duration{90 * time.Second},
			Stall: Duration{45 * time.Minute}, MaxNudges: 2, Remind: Duration{15 * time.Minute}, StartupWait: Duration{120 * time.Second},
			FYIBatch: Duration{30 * time.Minute}, StaleClaim: Duration{6 * time.Hour}, Heartbeat: Duration{10 * time.Minute},
			HeartbeatTimeout: Duration{45 * time.Minute}, OwnerCheck: Duration{5 * time.Minute}, WaitLabel: Duration{7 * 24 * time.Hour},
			SessionKeepDays: 7,
		},
		Policy: Policy{
			AutoDispatch: true, AutoReview: true, Mode: "solo", Claims: true, AutoUpgrade: true, SyncBase: true, Rerere: true,
			DeleteMergedBranches: true, QAMilestones: true, QAFull: true, QAMaxRounds: 3, CoverageTarget: 90, DefaultRole: "coder",
			FullTestLabels: []string{"full-test", "release", "milestone"},
			RoleByLabel: map[string]string{"research": "researcher", "investigation": "researcher", "docs": "writer", "documentation": "writer",
				"writing": "writer", "content": "writer", "blog": "writer", "design": "designer", FixLabel: "designer", "ui": "designer", "ux": "designer", "ux-audit": "ux-audit"},
		},
		Agents: map[string]AgentKind{
			"claude": {
				Args: []string{"--dangerously-skip-permissions"}, RoleFlag: "--append-system-prompt-file",
				AutoKeys: []AutoKey{
					{Match: `(?s)trust this (folder|repository)|Do you trust`, Keys: []string{"down", "enter"}},
					{Match: `(?s)Bypass Permissions mode.*Yes, I accept`, Keys: []string{"down", "enter"}},
				},
				SessionFlag: "--session-id", ResumeArgs: []string{"--resume", "{}"}, ExitCommand: "/exit", UpgradeCmd: "command claude update",
				ModelFlag: "--model", EffortFlag: "--effort", InputLine: `(?m)^[ \t]*[❯>][ \t\x{00a0}]*(.*)$`, InputPlaceholder: `^(Try ".*"|Press up to edit.*)?$`,
			},
			"codex": {
				Args: []string{"-c", "approval_policy=never", "-c", "sandbox_mode=danger-full-access"}, ModelFlag: "--model",
				ResumeArgs: []string{"resume", "{}"}, EffortFlag: "-c", EffortValue: "model_reasoning_effort={}",
				AutoKeys: []AutoKey{{Match: `(?s)Trust this folder\?.*› 1\. Trust and continue`, Keys: []string{"enter"}}},
			},
			"pi":   {RoleFlag: "--append-system-prompt", SessionFlag: "--session-id", ModelFlag: "--model", EffortFlag: "--thinking", ResumeArgs: []string{"--session-id", "{}"}},
			"agy":  {Args: []string{"--dangerously-skip-permissions"}, ModelFlag: "--model", EffortFlag: "--effort", ResumeArgs: []string{"--conversation", "{}"}, AutoKeys: []AutoKey{{Match: `(?s)Do you trust the contents of this project\?.*> Yes, I trust this folder`, Keys: []string{"enter"}}}},
			"grok": {Args: []string{"--permission-mode", "bypassPermissions"}, SessionFlag: "--session-id", ResumeArgs: []string{"--resume", "{}"}, ModelFlag: "--model", EffortFlag: "--reasoning-effort"},
		},
		Roles: map[string]RoleConf{},
		Root:  root,
	}
}

var nameRe = regexp.MustCompile(`[^a-z0-9-]+`)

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

func RepoRoot(dir string) (string, error) {
	run := func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	common, err := run("rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("not inside a git repository: %s", dir)
	}
	if filepath.Base(common) == ".git" {
		return filepath.Dir(common), nil
	}
	return run("rev-parse", "--show-toplevel")
}

func Path(root string) string { return filepath.Join(root, Dir, "config.toml") }

func envDir(env string, fallback ...string) string {
	if d := os.Getenv(env); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(append([]string{home}, fallback...)...)
}

func GlobalDir() string  { return envDir("SUP_CONFIG_HOME", ".config", "sup") }
func GlobalPath() string { return filepath.Join(GlobalDir(), "config.toml") }
func StateBase() string  { return envDir("SUP_STATE_DIR", ".local", "state", "sup") }

func Load(root string) (*Config, error) {
	c := Default(root)
	if err := overlay(c, GlobalPath()); err != nil {
		return nil, err
	}
	machine := c.Machine
	machine.Priority = maps.Clone(machine.Priority)
	if err := overlay(c, Path(root)); err != nil {
		return nil, err
	}
	c.Machine, c.Root = machine, root
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Config) Validate() error {
	var bad []string
	for name, d := range map[string]Duration{"timing.poll": c.Timing.Poll, "timing.reconcile": c.Timing.Reconcile} {
		if d.Duration <= 0 {
			bad = append(bad, fmt.Sprintf("%s must be positive, not %q", name, d.Duration))
		}
	}
	if c.Timing.SessionKeepDays < 0 {
		bad = append(bad, fmt.Sprintf("timing.session_keep_days must not be negative, not %d", c.Timing.SessionKeepDays))
	}
	for _, k := range slices.Sorted(maps.Keys(c.Agents)) {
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

func LoadGlobal() (*Config, error) {
	c := Default("")
	if err := overlay(c, GlobalPath()); err != nil {
		return nil, err
	}
	return c, nil
}

// mergeDefined copies every struct field whose TOML key was defined in md.
func mergeDefined[T any](dst, src T, md toml.MetaData, section, key string) T {
	dv, sv := reflect.ValueOf(&dst).Elem(), reflect.ValueOf(src)
	rt := dv.Type()
	for i := range rt.NumField() {
		if tag := rt.Field(i).Tag.Get("toml"); tag != "" && md.IsDefined(section, key, tag) {
			dv.Field(i).Set(sv.Field(i))
		}
	}
	return dst
}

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
	fileRoles, fileAgents := c.Roles, c.Agents
	c.Roles, c.Agents = defRoles, defAgents
	if c.Roles == nil {
		c.Roles = map[string]RoleConf{}
	}
	for name, fr := range fileRoles {
		c.Roles[name] = mergeDefined(c.Roles[name], fr, md, "roles", name)
	}
	for kind, fk := range fileAgents {
		if cur, ok := c.Agents[kind]; ok {
			c.Agents[kind] = mergeDefined(cur, fk, md, "agents", kind)
		} else {
			c.Agents[kind] = fk
		}
	}
	return nil
}

type Pick struct {
	Agent, Model, Effort            string
	Args                            []string
	ModelInherited, EffortInherited bool
}

var canonicalLabel = map[string]string{"writer": "docs", "researcher": "research", "designer": "design", "ux-audit": "ux-audit"}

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
		canon := canonicalLabel[r]
		slices.SortFunc(ls, func(a, b string) int {
			if a == canon {
				return -1
			}
			if b == canon {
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

type screenRole struct{ Agent, Model, Effort, Drop string }

var (
	screenRoles = map[string]screenRole{
		"designer": {"claude", "opus", "high", "--disable-slash-commands"},
		"ux-audit": {"claude", "opus", "high", "--disable-slash-commands"},
	}
	directionRoles = map[string]bool{"designer": true}
)

func (c *Config) Resolve(role, roleKind string) Pick {
	own, def := c.Roles[role], c.Roles["default"]
	defAgent := cmp.Or(def.Agent, DefaultAgent)
	p := Pick{Agent: cmp.Or(own.Agent, roleKind, defAgent), Model: own.Model, Effort: own.Effort}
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
		p.Args = own.Args
	}
	return p
}

func (c *Config) PicksDirection(role string) bool {
	if v := c.Roles[role].PickDirection; v != nil {
		return *v
	}
	return directionRoles[role]
}

func (c *Config) RoleCap(role string) int { return max(c.Roles[role].MaxAgents, 0) }
func (c *Config) Priority() int           { return c.Machine.Priority[c.Root] }

const GlobalTemplate = `# Machine-wide supervisor config, shared by every repo's sup daemon.
# Repo configs (.supervisor/config.toml) override everything except [machine].

[machine]
# Total agents across all repos' teams (0 = no total cap; resources still gate).
max_agents_total = 0

# When resources are tight, teams with a higher priority start agents first.
# Key: absolute repo path. Default 0.
[machine.priority]
# "/Users/me/devel/main-repo" = 10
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

const Template = `# Supervisor config. Anything not set here uses the built-in defaults
# (see: sup init --print-defaults).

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
# session_keep_days = 7      # delete the agents' own sessions this many days after their worktree is gone; 0 = at once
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

func writeIfMissing(path, content string) (bool, error) {
	if _, err := os.Stat(path); err == nil {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	return true, os.WriteFile(path, []byte(content), 0o644)
}

func WriteGlobalTemplate() (bool, error) { return writeIfMissing(GlobalPath(), GlobalTemplate) }
func WriteTemplate(root, trackerKind string) (bool, error) {
	return writeIfMissing(Path(root), fmt.Sprintf(Template, trackerKind))
}

func DefaultsTOML(root string) string {
	var buf bytes.Buffer
	_ = toml.NewEncoder(&buf).Encode(Default(root))
	return buf.String()
}

// CoordLockPath is held by whoever starts or restarts the coordinator.
func CoordLockPath(root string) string { return SocketPath(root) + "-coord" }

func SocketPath(root string) string {
	h := sha1.Sum([]byte(root))
	return filepath.Join(StateBase(), TeamName(filepath.Base(root))+"-"+hex.EncodeToString(h[:4])+".sock")
}

func (c *Config) StateDir() string               { return filepath.Join(c.Root, Dir) }
func (c *Config) WorktreeDir() string            { return filepath.Join(c.Root, Dir, "worktrees") }
func (c *Config) RunDir() string                 { return filepath.Join(c.Root, Dir, "run") }
func (c *Config) ScratchDir(agent string) string { return filepath.Join(c.RunDir(), "scratch", agent) }

func EnsureGitExclude(root string) error {
	p := filepath.Join(root, ".git", "info", "exclude")
	if b, _ := os.ReadFile(p); strings.Contains(string(b), "/"+Dir+"/") {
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

// ---- team name booking ----

func namesDir() string { return filepath.Join(StateBase(), "names") }

func teamNames(root string) [2]string {
	base := TeamName(filepath.Base(root))
	h := sha1.Sum([]byte(root))
	return [2]string{base, strings.TrimRight(base[:min(len(base), 9)], "-") + "-" + hex.EncodeToString(h[:2])}
}

func nameOwner(name string) string {
	b, err := os.ReadFile(filepath.Join(namesDir(), name))
	if err != nil {
		return ""
	}
	repo := strings.TrimSpace(string(b))
	if _, err := os.Stat(repo); err != nil {
		return ""
	}
	return repo
}

func teamFor(root string) string {
	names := teamNames(root)
	for _, n := range names {
		if nameOwner(n) == root {
			return n
		}
	}
	for _, n := range names {
		if nameOwner(n) == "" {
			return n
		}
	}
	return names[1]
}

func BookTeam(root string) (string, error) {
	if err := os.MkdirAll(namesDir(), 0o700); err != nil {
		return "", err
	}
	for range 2 {
		name := teamFor(root)
		p := filepath.Join(namesDir(), name)
		if nameOwner(name) == root {
			return name, nil
		}
		if _, err := os.Lstat(p); err == nil {
			if err := os.WriteFile(p+".tmp", []byte(root+"\n"), 0o600); err != nil {
				return "", err
			}
			return name, os.Rename(p+".tmp", p)
		}
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		_, err = f.WriteString(root + "\n")
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		return name, err
	}
	return teamFor(root), nil
}
