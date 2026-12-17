package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

func TestLaunchModel(t *testing.T) {
	cd := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cd)
	t.Setenv("ANTHROPIC_MODEL", "")
	x := newHarness(t, nil)
	e := x.e
	if m := e.launchModel("claude", []string{"--dangerously-skip-permissions", "--model", "sonnet"}); m != "sonnet" {
		t.Fatalf("flag: %q", m)
	}
	if m := e.launchModel("claude", []string{"--model=haiku"}); m != "haiku" {
		t.Fatalf("flag=: %q", m)
	}
	if m := e.launchModel("claude", nil); m != "" {
		t.Fatalf("nothing configured: %q", m)
	}
	os.WriteFile(filepath.Join(cd, "settings.json"), []byte(`{"model":"opus"}`), 0o644)
	if m := e.launchModel("claude", nil); m != "opus" {
		t.Fatalf("user settings: %q", m)
	}
	os.MkdirAll(filepath.Join(e.Cfg.Root, ".claude"), 0o755)
	os.WriteFile(filepath.Join(e.Cfg.Root, ".claude", "settings.json"), []byte(`{"model":"sonnet"}`), 0o644)
	if m := e.launchModel("claude", nil); m != "sonnet" {
		t.Fatalf("project settings win over user settings: %q", m)
	}
	t.Setenv("ANTHROPIC_MODEL", "claude-haiku-5-5")
	if m := e.launchModel("claude", nil); m != "claude-haiku-5-5" {
		t.Fatalf("env: %q", m)
	}
	if m := e.launchModel("codex", nil); m != "" {
		t.Fatalf("other kinds only use the flag: %q", m)
	}
}

func writeTranscript(t *testing.T, dir, session string, models ...string) {
	t.Helper()
	p := filepath.Join(dir, "projects", "-tmp-wt")
	os.MkdirAll(p, 0o755)
	var b strings.Builder
	b.WriteString(`{"type":"user","message":{"role":"user","content":"hi"}}` + "\n")
	for _, m := range models {
		b.WriteString(`{"type":"assistant","message":{"model":"` + m + `","role":"assistant"}}` + "\n")
	}
	os.WriteFile(filepath.Join(p, session+".jsonl"), []byte(b.String()), 0o644)
}

func TestClaimShowsModelAndHeartbeatRefinesIt(t *testing.T) {
	cd := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cd)
	t.Setenv("ANTHROPIC_MODEL", "")
	x := newHarness(t, func(c *config.Config) {
		k := c.Agents["claude"]
		k.Args = append(append([]string{}, k.Args...), "--model", "opus")
		c.Agents["claude"] = k
	})
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	cs := ct.claims("issue", "1")
	if len(cs) != 1 || cs[0].Model != "opus" {
		t.Fatalf("claim model: %+v", cs)
	}
	body := ct.comments["issue/1"][0].Body
	if !strings.Contains(body, "model: `opus`") || strings.Contains(body[:strings.Index(body, "<!--")], "mac-a") {
		t.Fatalf("claim text: %s", body)
	}
	// the agent answered: its transcript names the exact model
	writeTranscript(t, cd, it.ClaimSession, "<synthetic>", "claude-opus-5-5", "claude-opus-5-5", "claude-fable-5-2")
	x.c.add(11 * time.Minute)
	x.reconcile()
	if c := ct.claims("issue", "1"); c[0].Model != "claude-opus-5-5" {
		t.Fatalf("heartbeat did not refine the model: %+v", c[0])
	}
	// the PR is claimed by its reviewer (with the reviewer's model), not by the coder's report
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, it.Worker, EvPR, 10, "done")
	if pc := ct.claims("pr", "10"); len(pc) != 0 {
		t.Fatalf("coder claimed the PR: %+v", pc)
	}
}
