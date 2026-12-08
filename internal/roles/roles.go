// Package roles loads role definitions: markdown files with TOML front matter
// delimited by "+++" lines. Built-in roles are embedded; files in
// <repo>/.supervisor/roles/*.md override or add roles.
package roles

import (
	"bytes"
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"text/template"

	"github.com/BurntSushi/toml"
)

//go:embed defaults/*.md
var defaults embed.FS

//go:embed protocol.md
var protocol string

// Worktree modes.
const (
	WorktreeBranch = "branch" // new branch sup/<item> from base (coders, writers)
	WorktreePR     = "pr"     // detached checkout of the PR head (reviewers)
	WorktreeBase   = "base"   // detached checkout of the base branch (default for other roles)
	WorktreeRepo   = "repo"   // opt-out: run in the main checkout (shared, avoid)
)

type Role struct {
	Name        string   `toml:"name"`
	Description string   `toml:"description"`
	Kind        string   `toml:"kind"`     // herdr agent kind; "" = from config [roles.*] (default claude)
	Args        []string `toml:"args"`     // extra agent args appended after kind args
	Tab         string   `toml:"tab"`      // herdr tab label, default role name
	Worktree    string   `toml:"worktree"` // branch|pr|repo
	Body        string   `toml:"-"`
	Source      string   `toml:"-"`

	mu         sync.Mutex
	cachedBody string
	cachedName string
	tmpl       *template.Template
}

// Vars are available to role templates.
type Vars struct {
	Team, Agent, Role, Repo, Sup string
	Tracker, IssueCmd, PRCmd     string
	BaseBranch                   string
	BaseRef                      string // origin/<base>: compare and merge with this, not the local branch
	MaxRounds                    int
	// Inline review commands for the tracker (see tracker.Inline).
	InlinePost, InlineList, InlineReply string
	NewIssue                            string // how to file a follow-up issue
	MergeCmd                            string // merge pinned to the reviewed commit
	IssueRef                            string // how a report names an issue: "#<number>" or "PROJ-123"
	Images                              string // how to show screenshots in an issue or PR comment (tracker.Images)
	// Which label sends an issue to which role (config role_by_label), how to
	// put a label on an issue, and how to create a missing one ("" if not needed).
	RoleLabels, LabelAdd, LabelCreate string
	// How to mark an issue as blocked by another ("" if the tracker can't),
	// and the label that leaves an issue for later ("" if none).
	DepAdd, ParkLabel string
	// IssueBranch: the tracker records an issue's branch (--ref); Bases: the
	// branches this repository's issues target, when more than one.
	IssueBranch bool
	Bases       string
	// Acceptance (qa): list every issue, list a milestone's, file into one.
	QAListAll, QAListMilestone, QANewIssue string
	// Test policy (config [policy]).
	FullTestLabels string // e.g. "`full-test`, `release`"
	CoverageTarget int
}

func parse(name string, b []byte, source string) (*Role, error) {
	r := &Role{Name: name, Source: source}
	s := string(b)
	if strings.HasPrefix(s, "+++\n") {
		end := strings.Index(s[4:], "\n+++")
		if end < 0 {
			return nil, fmt.Errorf("%s: unterminated +++ front matter", source)
		}
		if _, err := toml.Decode(s[4:4+end], r); err != nil {
			return nil, fmt.Errorf("%s: %w", source, err)
		}
		s = strings.TrimLeft(s[4+end+4:], "\n")
	}
	r.Body = s
	if r.Name == "" {
		r.Name = name
	}
	if r.Tab == "" {
		r.Tab = r.Name
	}
	if r.Worktree == "" {
		r.Worktree = WorktreeBase // worktree-first: every agent gets its own checkout
	}
	return r, nil
}

// Load returns all roles: embedded defaults overlaid by repo overrides.
func Load(repoRoot string) (map[string]*Role, error) {
	out := map[string]*Role{}
	ents, _ := fs.ReadDir(defaults, "defaults")
	for _, e := range ents {
		b, _ := defaults.ReadFile("defaults/" + e.Name())
		name := strings.TrimSuffix(e.Name(), ".md")
		r, err := parse(name, b, "builtin:"+e.Name())
		if err != nil {
			return nil, err
		}
		out[r.Name] = r
	}
	if repoRoot != "" {
		dir := filepath.Join(repoRoot, ".supervisor", "roles")
		files, _ := filepath.Glob(filepath.Join(dir, "*.md"))
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				return nil, err
			}
			r, err := parse(strings.TrimSuffix(filepath.Base(f), ".md"), b, f)
			if err != nil {
				return nil, err
			}
			out[r.Name] = r
		}
	}
	return out, nil
}

// Names lists worker roles (everything but the coordinator), sorted.
func Names(m map[string]*Role) []string {
	var n []string
	for k := range m {
		if k != "coordinator" {
			n = append(n, k)
		}
	}
	sort.Strings(n)
	return n
}

// Render expands the role body template. Worker roles get the shared
// supervisor protocol appended.
func (r *Role) Render(v Vars) (string, error) {
	r.mu.Lock()
	t := r.tmpl
	if t == nil || r.cachedBody != r.Body || r.cachedName != r.Name {
		body := r.Body
		if r.Name != "coordinator" {
			body += protocol
		}
		var err error
		t, err = template.New(r.Name).Option("missingkey=error").Parse(body)
		if err != nil {
			r.mu.Unlock()
			return "", fmt.Errorf("role %s: %w", r.Name, err)
		}
		r.tmpl = t
		r.cachedBody = r.Body
		r.cachedName = r.Name
	}
	r.mu.Unlock()
	var buf bytes.Buffer
	grow := len(r.Body) + 256
	if r.Name != "coordinator" {
		grow += len(protocol)
	}
	buf.Grow(grow)
	if err := t.Execute(&buf, v); err != nil {
		return "", fmt.Errorf("role %s: %w", r.Name, err)
	}
	return buf.String(), nil
}

// Export writes the built-in role files into dir (for customization).
func Export(dir string, overwrite bool) ([]string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	var written []string
	ents, _ := fs.ReadDir(defaults, "defaults")
	for _, e := range ents {
		p := filepath.Join(dir, e.Name())
		if _, err := os.Stat(p); err == nil && !overwrite {
			continue
		}
		b, _ := defaults.ReadFile("defaults/" + e.Name())
		if err := os.WriteFile(p, b, 0o644); err != nil {
			return written, err
		}
		written = append(written, p)
	}
	return written, nil
}
