package engine

import (
	"strings"
	"testing"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

func argAfter(args []string, flag string) (string, int) {
	v, n := "", 0
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			v, n = args[i+1], n+1
		}
	}
	return v, n
}

func has(args []string, s string) bool {
	for _, a := range args {
		if a == s {
			return true
		}
	}
	return false
}

func TestRolesPickAgentModelEffort(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	x := newHarness(t, func(c *config.Config) {
		k := c.Agents["claude"]
		k.Args = []string{"--dangerously-skip-permissions", "--model", "haiku"} // superseded
		c.Agents["claude"] = k
		c.Roles = map[string]config.RoleConf{
			"default":  {Agent: "claude", Model: "sonnet", Effort: "high"},
			"coder":    {Agent: "codex", Model: "gpt-5.5", Effort: "high"},
			"reviewer": {Model: "opus", Effort: "max"},
		}
	})
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	coder := x.h.startArgs[it.Worker]
	if k := x.h.agents[it.Worker].Agent; k != "codex" {
		t.Fatalf("coder started as %q", k)
	}
	if m, n := argAfter(coder, "--model"); m != "gpt-5.5" || n != 1 {
		t.Fatalf("coder model: %v", coder)
	}
	if v, _ := argAfter(coder, "-c"); v != "model_reasoning_effort=high" { // last -c
		t.Fatalf("codex effort: %v", coder)
	}
	if !has(coder, "approval_policy=never") || !has(coder, "sandbox_mode=danger-full-access") || has(coder, "--append-system-prompt-file") || has(coder, "--session-id") {
		t.Fatalf("codex args: %v", coder)
	}
	if !strings.Contains(x.h.lastPrompt(it.Worker), "Role: coder") {
		t.Fatal("codex has no system prompt flag: the role text must go with the first prompt")
	}
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, it.Worker, EvPR, 10, "done")
	x.reconcile()
	rv := x.h.startArgs[it.Reviewer]
	if m, n := argAfter(rv, "--model"); m != "opus" || n != 1 {
		t.Fatalf("reviewer model: %v", rv)
	}
	if e, _ := argAfter(rv, "--effort"); e != "max" || x.h.agents[it.Reviewer].Agent != "claude" {
		t.Fatalf("reviewer: %v", rv)
	}
	for _, v := range x.e.Status().Agents {
		if v.Name == it.Worker && (v.CLI != "codex" || v.Model != "gpt-5.5" || v.Effort != "high") {
			t.Fatalf("status: %+v", v)
		}
	}
}

func TestPiAndGrokRoleFlags(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	for _, kind := range []string{"pi", "grok", "agy"} {
		x := newHarness(t, func(c *config.Config) {
			c.Roles = map[string]config.RoleConf{"default": {Agent: kind, Model: "m1", Effort: "low"}}
		})
		x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
		x.reconcile()
		it := x.e.St.Items["issue-1"]
		args := x.h.startArgs[it.Worker]
		kc := x.e.Cfg.Agents[kind]
		if m, _ := argAfter(args, "--model"); m != "m1" {
			t.Errorf("%s model: %v", kind, args)
		}
		if e, _ := argAfter(args, kc.EffortFlag); e != "low" {
			t.Errorf("%s effort: %v", kind, args)
		}
		switch kind {
		case "pi":
			if f, _ := argAfter(args, "--append-system-prompt"); !strings.HasSuffix(f, ".role.md") {
				t.Errorf("pi role file: %v", args)
			}
			if s, _ := argAfter(args, "--session-id"); s == "" || s != x.e.St.Agents[it.Worker].Session {
				t.Errorf("pi session: %v", args)
			}
		case "grok":
			if has(args, "--rules") || !strings.Contains(x.h.lastPrompt(it.Worker), "Role: coder") {
				t.Errorf("grok role text must go with the first prompt: %v", args)
			}
			if v, _ := argAfter(args, "--permission-mode"); v != "bypassPermissions" {
				t.Errorf("grok bypass: %v", args)
			}
		case "agy":
			if !has(args, "--dangerously-skip-permissions") || !strings.Contains(x.h.lastPrompt(it.Worker), "Role: coder") {
				t.Errorf("agy: %v", args)
			}
		}
	}
}

func TestSetFlagAndResume(t *testing.T) {
	got := SetFlag([]string{"-c", "sandbox=x", "-c", "model_reasoning_effort=low", "--model", "a"}, "-c", "model_reasoning_effort={}", "high")
	if strings.Join(got, " ") != "-c sandbox=x --model a -c model_reasoning_effort=high" {
		t.Fatalf("codex -c: %v", got)
	}
	if got := SetFlag([]string{"--model=a", "-v"}, "--model", "{}", "b"); strings.Join(got, " ") != "-v --model b" {
		t.Fatalf("--model=: %v", got)
	}
	if got := SetFlag([]string{"-v"}, "", "{}", "b"); len(got) != 1 {
		t.Fatalf("no flag: %v", got)
	}
	if a := resumeArg("codex", []string{"-c", "model_reasoning_effort=high"}); a != "" {
		t.Fatalf("codex -c is config, not continue: %q", a)
	}
	for _, k := range []string{"claude", "pi", "grok", "agy"} {
		if a := resumeArg(k, []string{"-c"}); a != "-c" {
			t.Fatalf("%s -c must be rejected", k)
		}
	}
	if a := resumeArg("codex", []string{"resume", "--last"}); a == "" {
		t.Fatal("codex resume accepted")
	}
}

func TestRolesConfigWarnings(t *testing.T) {
	x := newHarness(t, func(c *config.Config) {
		c.Roles = map[string]config.RoleConf{
			"reviwer": {Model: "opus"},
			"writer":  {Agent: "gemini"}, // herdr knows it, sup has no settings
			"coder":   {Agent: "nope"},
		}
	})
	w := strings.Join(x.e.Status().ConfigWarn, "\n")
	for _, want := range []string{"[roles.reviwer]", `"gemini"`, `"nope"`} {
		if !strings.Contains(w, want) {
			t.Errorf("missing warning %s in:\n%s", want, w)
		}
	}
}

// A CLI that exits at startup (bad flag, not logged in) fails the spawn
// right away with its screen, instead of after the whole startup wait.
func TestExitedCLIFailsFast(t *testing.T) {
	x := newHarness(t, nil)
	x.e.HasChildren = func(int) (bool, error) { return false, nil }
	x.h.mu.Lock()
	x.h.defaultScreen = "error: the argument '--x' cannot be used multiple times"
	x.h.mu.Unlock()
	x.h.startStatus = "unknown" // never becomes ready
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	found := false
	for _, m := range x.e.St.Messages {
		if strings.Contains(m.Text, "exited right after starting") && strings.Contains(m.Text, "cannot be used multiple times") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no fast failure with the screen; messages: %+v", x.e.St.Messages)
	}
}
