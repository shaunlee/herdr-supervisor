package config

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

func TestPartialAgentOverrideKeepsDefaults(t *testing.T) {
	t.Setenv("SUP_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	os.MkdirAll(root+"/"+Dir, 0o755)
	os.WriteFile(Path(root), []byte("[agents.claude]\nargs = [\"--model\", \"sonnet\"]\n"), 0o644)
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	k := c.Agents["claude"]
	if k.RoleFlag == "" || len(k.AutoKeys) == 0 || k.InputLine == "" {
		t.Fatalf("partial override wiped defaults: %+v", k)
	}
	if len(k.Args) != 2 {
		t.Fatalf("args not applied: %v", k.Args)
	}
}

// Screen captured from agy 1.5.14 on first start in a new worktree.
func TestAgyTrustDialogAutoKey(t *testing.T) {
	screen := "Accessing workspace:\n/private/tmp/x/repo/.supervisor/worktrees/repo-rev-1\nDo you trust the contents of this project?\n" +
		"Antigravity CLI requires permission to read, edit, and execute files here.\n> Yes, I trust this folder\n  No, exit\n  ↑/↓ Navigate · enter Confirm\n"
	k := Default("/r").Agents["agy"]
	if len(k.AutoKeys) == 0 || !regexp.MustCompile(k.AutoKeys[0].Match).MatchString(screen) || k.AutoKeys[0].Keys[0] != "enter" {
		t.Fatalf("agy trust dialog not answered: %+v", k.AutoKeys)
	}
	if regexp.MustCompile(k.AutoKeys[0].Match).MatchString(strings.Replace(screen, "> Yes", "  Yes", 1)) {
		t.Fatal("must not press enter when the cursor is not on Yes")
	}
}

// Screen captured from codex-cli 0.171.0 on first start in a new worktree.
func TestCodexTrustDialogAutoKey(t *testing.T) {
	screen := "  Folder access\n  /private/tmp/x/repo/.supervisor/worktrees/repo-dev-1\n  Trust this folder? Codex can read, edit, and run files here, subject to your permission settings.\n" +
		"› 1. Trust and continue\n  2. Back to Agent Command Center\n  enter continue · esc back\n"
	k := Default("/r").Agents["codex"]
	if len(k.AutoKeys) == 0 || !regexp.MustCompile(k.AutoKeys[0].Match).MatchString(screen) {
		t.Fatalf("codex trust dialog not answered: %+v", k.AutoKeys)
	}
}

// Claude Code 2.1.358 asks about the repository, not the folder.
func TestClaudeTrustDialogs(t *testing.T) {
	rule := Default(t.TempDir()).Agents["claude"].AutoKeys[0]
	for _, screen := range []string{
		" Trust this repository?\n /private/tmp/x/repo\n Files here can run code without asking.\n ❯ No, exit\n   Yes, I trust this repository\n enter to confirm · esc to cancel",
		"Is this a project you trust?\n❯ No, exit\n  Yes, I trust this folder",
	} {
		if !regexp.MustCompile(rule.Match).MatchString(screen) || strings.Join(rule.Keys, " ") != "down enter" {
			t.Errorf("not answered with yes: %+v\n%s", rule, screen)
		}
	}
}
