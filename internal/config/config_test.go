package config

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The template loads, and the keys sup used to write there (team,
// coordinator, workspace) are ignored: sup works them out itself.
func TestTemplateLoadsAndOldKeysAreIgnored(t *testing.T) {
	t.Setenv("SUP_CONFIG_HOME", t.TempDir())
	t.Setenv("SUP_STATE_DIR", t.TempDir())
	root := filepath.Join(t.TempDir(), "myrepo")
	if _, err := WriteTemplate(root, "gitea"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(Path(root))
	if regexp.MustCompile(`(?m)^(team|coordinator|workspace)\s*=`).Match(b) || !strings.Contains(string(b), "# [roles.coordinator]") {
		t.Fatalf("template:\n%s", b)
	}
	os.WriteFile(Path(root), append([]byte("team = \"other\"\ncoordinator = \"w1:p2\"\nworkspace = \"wA\"\n"), b...), 0o644)
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if c.Team != "myrepo" || c.Tracker.Kind != "gitea" {
		t.Fatalf("bad config: team %q tracker %q", c.Team, c.Tracker.Kind)
	}
	// defaults survive: they were never written into the file
	if c.Limits.MaxAgents != 6 || c.Agents["claude"].InputLine == "" || len(c.Agents["claude"].AutoKeys) == 0 {
		t.Fatalf("defaults lost: %+v", c.Limits)
	}
}

func TestTeamName(t *testing.T) {
	for in, want := range map[string]string{"My Repo!": "my-repo", "123abc": "t123abc", "a-very-long-repository-name": "a-very-long-re"} {
		if got := TeamName(in); got != want {
			t.Errorf("TeamName(%q)=%q want %q", in, got, want)
		}
	}
}

func TestGlobalLayering(t *testing.T) {
	g := t.TempDir()
	t.Setenv("SUP_CONFIG_HOME", g)
	t.Setenv("SUP_STATE_DIR", t.TempDir())
	root := filepath.Join(t.TempDir(), "repo-a")
	os.WriteFile(filepath.Join(g, "config.toml"), []byte(`team = "ignored"
[machine]
max_agents_total = 9
[machine.priority]
"repo-a" = 3
"`+root+`" = 10
[limits]
max_mem = 0.7
max_agents = 3
[agents.claude]
args = ["--model", "sonnet"]
`), 0o644)
	os.MkdirAll(filepath.Join(root, Dir), 0o755)
	os.WriteFile(Path(root), []byte(`[limits]
max_agents = 5
[machine]
max_agents_total = 99
`), 0o644)
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if c.Team != "repo-a" {
		t.Fatalf("global must not set team: %q", c.Team)
	}
	if c.Limits.MaxMem != 0.7 || c.Limits.MaxAgents != 5 {
		t.Fatalf("layering: %+v", c.Limits)
	}
	if c.Machine.MaxAgentsTotal != 9 {
		t.Fatalf("repo must not override [machine]: %d", c.Machine.MaxAgentsTotal)
	}
	if c.Priority() != 10 {
		t.Fatalf("priority by repo path (not by name): %d", c.Priority())
	}
	k := c.Agents["claude"]
	if len(k.Args) != 2 || k.RoleFlag == "" {
		t.Fatalf("global agent override: %+v", k)
	}
	gc, err := LoadGlobal()
	if err != nil || gc.Machine.MaxAgentsTotal != 9 {
		t.Fatalf("LoadGlobal: %+v %v", gc, err)
	}
}

// #10: a repo's [machine.priority] must not leak into the global map.
func TestRepoCannotOverrideMachinePriority(t *testing.T) {
	g := t.TempDir()
	t.Setenv("SUP_CONFIG_HOME", g)
	t.Setenv("SUP_STATE_DIR", t.TempDir())
	root := filepath.Join(t.TempDir(), "repo-a")
	os.WriteFile(filepath.Join(g, "config.toml"), []byte("[machine.priority]\n\""+root+"\" = 3\n"), 0o644)
	os.MkdirAll(filepath.Join(root, Dir), 0o755)
	os.WriteFile(Path(root), []byte("[machine.priority]\n\""+root+"\" = 8\n\"other\" = 1\n"), 0o644)
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if p := c.Priority(); p != 3 {
		t.Fatalf("repo overrode machine priority: %d", p)
	}
	if _, ok := c.Machine.Priority["other"]; ok {
		t.Fatalf("repo added a machine priority: %v", c.Machine.Priority)
	}
}

func TestRolesLayeringAndResolve(t *testing.T) {
	g := t.TempDir()
	t.Setenv("SUP_CONFIG_HOME", g)
	os.WriteFile(filepath.Join(g, "config.toml"), []byte(`
[roles.default]
agent = "claude"
model = "sonnet"
effort = "high"
[roles.coder]
agent = "codex"
model = "gpt-5.5"
[roles.reviewer]
model = "opus"
`), 0o644)
	root := filepath.Join(t.TempDir(), "repo-m")
	os.MkdirAll(filepath.Join(root, Dir), 0o755)
	os.WriteFile(Path(root), []byte(`
[roles.coder]
effort = "xhigh"          # keeps the global agent and model
[roles.reviewer]
effort = "max"
`), 0o644)
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		role, roleKind       string
		agent, model, effort string
	}{
		{"coder", "", "codex", "gpt-5.5", "xhigh"}, // field-wise merge across files
		{"reviewer", "", "claude", "opus", "max"},
		{"writer", "", "claude", "sonnet", "high"},      // all from default
		{"coordinator", "", "claude", "sonnet", "high"}, // default covers the coordinator
		{"researcher", "pi", "pi", "", ""},              // role file kind; default model is claude's: not inherited
	}
	for _, x := range cases {
		p := c.Resolve(x.role, x.roleKind)
		if p.Agent != x.agent || p.Model != x.model || p.Effort != x.effort {
			t.Errorf("%s: %+v want %s/%s/%s", x.role, p, x.agent, x.model, x.effort)
		}
	}
	if p := Default(root).Resolve("coder", ""); p.Agent != "claude" || p.Model != "" || p.Effort != "" {
		t.Fatalf("defaults: %+v", p)
	}
	for _, k := range []string{"claude", "codex", "pi", "agy", "grok"} {
		if c.Agents[k].ModelFlag == "" || c.Agents[k].EffortFlag == "" {
			t.Errorf("%s: missing model/effort flag: %+v", k, c.Agents[k])
		}
	}
}

// F12: values that would crash the daemon are rejected at load.
func TestF12ValidateAtLoad(t *testing.T) {
	for _, conf := range []string{
		"[timing]\npoll = \"0s\"\n",
		"[timing]\nreconcile = \"-5s\"\n",
		"[agents.claude]\ninput_line = '(?m)^>'\n",
		"[agents.claude]\ninput_line = '(unclosed'\n",
		"[agents.claude]\nauto_keys = [{match = '(x', keys = ['enter']}]\n",
	} {
		root := t.TempDir()
		os.MkdirAll(filepath.Join(root, ".supervisor"), 0o755)
		os.WriteFile(filepath.Join(root, ".supervisor", "config.toml"), []byte(conf), 0o644)
		if _, err := Load(root); err == nil {
			t.Errorf("accepted:\n%s", conf)
		}
	}
	if _, err := Load(t.TempDir()); err != nil {
		t.Fatalf("defaults rejected: %v", err)
	}
}

// [roles.*] args layer like model/effort: inherited from [roles.default] on
// the same agent, replaced by a role's own list (an empty one drops them).
func TestRoleArgsLayering(t *testing.T) {
	g := t.TempDir()
	t.Setenv("SUP_CONFIG_HOME", g)
	os.WriteFile(filepath.Join(g, "config.toml"), []byte(`
[roles.default]
args = ["--disable-slash-commands"]
[roles.coder]
agent = "codex"
[timing]
fyi_batch = "10m"
`), 0o644)
	root := filepath.Join(t.TempDir(), "repo-a")
	os.MkdirAll(filepath.Join(root, Dir), 0o755)
	os.WriteFile(Path(root), []byte(`
[roles.reviewer]
args = ["--strict-mcp-config"]
[roles.writer]
args = []
`), 0o644)
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"researcher": "--disable-slash-commands", // inherited
		"reviewer":   "--strict-mcp-config",      // own list replaces the default
		"writer":     "",                         // empty list drops it
		"coder":      "",                         // another agent: not inherited
	}
	for role, want := range cases {
		if got := strings.Join(c.Resolve(role, "").Args, " "); got != want {
			t.Errorf("%s: args %q, want %q", role, got, want)
		}
	}
	if c.Timing.FYIBatch.Duration != 10*time.Minute {
		t.Errorf("fyi_batch %v", c.Timing.FYIBatch.Duration)
	}
	if d := Default(root).Timing.FYIBatch.Duration; d != 30*time.Minute {
		t.Errorf("default fyi_batch %v", d)
	}
}

// designer and ux-audit judge screens: on claude they default to opus (effort
// high unless [roles.default] sets one) and keep their skills, unless the
// role's own entry says otherwise.
func TestScreenRolesPick(t *testing.T) {
	g := t.TempDir()
	t.Setenv("SUP_CONFIG_HOME", g)
	os.WriteFile(filepath.Join(g, "config.toml"), []byte(`
[roles.default]
model = "sonnet"
effort = "max"
args = ["--disable-slash-commands", "--strict-mcp-config"]
[roles.ux-audit]
model = "sonnet"
`), 0o644)
	root := filepath.Join(t.TempDir(), "repo-d")
	os.MkdirAll(filepath.Join(root, Dir), 0o755)
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		role, roleKind             string
		agent, model, effort, args string
	}{
		{"designer", "", "claude", "opus", "max", "--strict-mcp-config"},
		{"ux-audit", "", "claude", "sonnet", "max", "--strict-mcp-config"}, // own model wins
		{"designer", "pi", "pi", "", "", ""},                               // another agent: no claude model
		{"writer", "", "claude", "sonnet", "max", "--disable-slash-commands --strict-mcp-config"},
	}
	for _, x := range cases {
		p := c.Resolve(x.role, x.roleKind)
		if p.Agent != x.agent || p.Model != x.model || p.Effort != x.effort || strings.Join(p.Args, " ") != x.args {
			t.Errorf("%s/%s: %+v want %s/%s/%s args %q", x.role, x.roleKind, p, x.agent, x.model, x.effort, x.args)
		}
	}
	if got := c.Resolve("writer", "").Args; len(got) != 2 {
		t.Fatalf("designer's pick changed [roles.default] args: %q", got)
	}
	if p := Default(root).Resolve("designer", ""); p.Model != "opus" || p.Effort != "high" {
		t.Fatalf("designer without [roles.default]: %+v", p)
	}
}

// The label rule agents get names the canonical label of each role first and
// leaves out roles the repo does not have.
func TestRoleLabels(t *testing.T) {
	p := Default(t.TempDir()).Policy
	all := func(string) bool { return true }
	want := "`design` → designer (also `ui`, `ux`); `research` → researcher (also `investigation`); `ux-audit` → ux-audit; " +
		"`docs` → writer (also `blog`, `content`, `documentation`, `writing`); anything else → coder"
	if got := p.RoleLabels(all); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	onlyWriter := func(r string) bool { return r == "writer" }
	if got := p.RoleLabels(onlyWriter); !strings.HasPrefix(got, "`docs` → writer") || strings.Contains(got, "designer") {
		t.Fatalf("roles the repo lacks are listed: %s", got)
	}
	if got := p.RoleLabels(func(string) bool { return false }); got != "" {
		t.Fatalf("no role picked by label: %q", got)
	}
}

// [roles.<role>] max_agents layers like the other role fields: a repo's 0
// lifts the machine-wide cap, a repo setting only the model keeps it, and
// [roles.default]'s does not cap other roles.
func TestRoleCapLayering(t *testing.T) {
	g := t.TempDir()
	t.Setenv("SUP_CONFIG_HOME", g)
	os.WriteFile(filepath.Join(g, "config.toml"), []byte(`
[roles.default]
max_agents = 1
[roles.coder]
max_agents = 3
[roles.reviewer]
max_agents = 2
[roles.writer]
max_agents = 4
`), 0o644)
	root := filepath.Join(t.TempDir(), "repo-cap")
	os.MkdirAll(filepath.Join(root, Dir), 0o755)
	os.WriteFile(Path(root), []byte(`
[roles.coder]
model = "opus"
[roles.reviewer]
max_agents = 0
[roles.writer]
max_agents = -1
`), 0o644)
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	for role, want := range map[string]int{"coder": 3, "reviewer": 0, "writer": 0, "researcher": 0, "qa": 0} {
		if got := c.RoleCap(role); got != want {
			t.Errorf("%s: cap %d, want %d", role, got, want)
		}
	}
	if Default(root).RoleCap("coder") != 0 {
		t.Fatal("capped by default")
	}
}

// pick_direction: on for designer unless a layer turns it off, off for the
// rest unless one turns it on; [roles.default] turns nothing on.
func TestPickDirectionLayering(t *testing.T) {
	g := t.TempDir()
	t.Setenv("SUP_CONFIG_HOME", g)
	os.WriteFile(filepath.Join(g, "config.toml"), []byte(`
[roles.default]
pick_direction = true
[roles.writer]
pick_direction = true
[roles.ux-audit]
pick_direction = true
`), 0o644)
	root := filepath.Join(t.TempDir(), "repo-pick")
	os.MkdirAll(filepath.Join(root, Dir), 0o755)
	os.WriteFile(Path(root), []byte(`
[roles.designer]
model = "sonnet"
[roles.ux-audit]
pick_direction = false
`), 0o644)
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	for role, want := range map[string]bool{"designer": true, "writer": true, "ux-audit": false, "coder": false} {
		if got := c.PicksDirection(role); got != want {
			t.Errorf("%s: picks direction %v, want %v", role, got, want)
		}
	}
	os.WriteFile(Path(root), []byte("[roles.designer]\npick_direction = false\n"), 0o644)
	if c, err = Load(root); err != nil || c.PicksDirection("designer") {
		t.Fatalf("designer still picks a direction after the repo turned it off (err %v)", err)
	}
	if !Default(root).PicksDirection("designer") || Default(root).PicksDirection("coder") {
		t.Fatal("built-in default wrong")
	}
}

func TestLoadReturnsNilOnError(t *testing.T) {
	g := t.TempDir()
	t.Setenv("SUP_CONFIG_HOME", g)
	os.WriteFile(filepath.Join(g, "config.toml"), []byte("[machine]\nmax_agents_total = 4\n[timing]\npoll = \"bogus\"\n"), 0o644)
	if c, err := LoadGlobal(); err == nil || c != nil {
		t.Fatalf("LoadGlobal bad config: c=%+v err=%v, want nil + error", c, err)
	}
	os.WriteFile(filepath.Join(g, "config.toml"), []byte(""), 0o644)
	root := filepath.Join(t.TempDir(), "repo-bad")
	os.MkdirAll(filepath.Join(root, Dir), 0o755)
	os.WriteFile(Path(root), []byte("[timing]\npoll = \"0s\"\n"), 0o644)
	if c, err := Load(root); err == nil || c != nil {
		t.Fatalf("Load invalid config: c=%+v err=%v, want nil + error", c, err)
	}
}

// The configs `sup init` writes show the keys people set by hand: they are
// the documentation at hand when editing one.
func TestTemplatesDocumentTheKeys(t *testing.T) {
	for name, want := range map[string][]string{
		"repo":   {"[policy.role_by_label]", "[roles.default]", "[roles.reviewer]", "max_agents", "pick_direction", "effort", "args"},
		"global": {"0 = no total cap", "Key: absolute repo path", "1-min load / CPU count", "estimated RAM per agent", "at most this many of the role at once"},
	} {
		text := Template
		if name == "global" {
			text = GlobalTemplate
		}
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("%s template does not mention %s", name, w)
			}
		}
	}
}
