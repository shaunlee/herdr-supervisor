// Package roles loads role definitions (markdown with TOML +++ front matter).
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

const (
	WorktreeBranch = "branch"
	WorktreePR     = "pr"
	WorktreeBase   = "base"
	WorktreeRepo   = "repo"
)

type Role struct {
	Name        string   `toml:"name"`
	Description string   `toml:"description"`
	Kind        string   `toml:"kind"`
	Args        []string `toml:"args"`
	Tab         string   `toml:"tab"`
	Worktree    string   `toml:"worktree"`
	Body        string   `toml:"-"`
	Source      string   `toml:"-"`

	mu         sync.Mutex
	cachedBody string
	cachedName string
	tmpl       *template.Template
}

type Vars struct {
	Team, Agent, Role, Repo, Sup           string
	Tracker, IssueCmd, PRCmd               string
	BaseBranch, BaseRef                    string
	MaxRounds                              int
	InlinePost, InlineList, InlineReply    string
	NewIssue, MergeCmd, IssueRef, Images   string
	RoleLabels, LabelAdd, LabelCreate      string
	DepAdd, ParkLabel, Bases               string
	IssueBranch                            bool
	QAListAll, QAListMilestone, QANewIssue string
	FullTestLabels                         string
	CoverageTarget                         int
}

func parse(name string, b []byte, source string) (*Role, error) {
	r := &Role{Name: name, Source: source}
	s := string(b)
	if rest, ok := strings.CutPrefix(s, "+++\n"); ok {
		fm, body, ok := strings.Cut(rest, "\n+++")
		if !ok {
			return nil, fmt.Errorf("%s: unterminated +++ front matter", source)
		}
		if _, err := toml.Decode(fm, r); err != nil {
			return nil, fmt.Errorf("%s: %w", source, err)
		}
		s = strings.TrimLeft(body, "\n")
	}
	r.Body = s
	if r.Name == "" {
		r.Name = name
	}
	if r.Tab == "" {
		r.Tab = r.Name
	}
	if r.Worktree == "" {
		r.Worktree = WorktreeBase
	}
	return r, nil
}

func Load(repoRoot string) (map[string]*Role, error) {
	out := map[string]*Role{}
	ents, _ := fs.ReadDir(defaults, "defaults")
	for _, e := range ents {
		b, _ := defaults.ReadFile("defaults/" + e.Name())
		r, err := parse(strings.TrimSuffix(e.Name(), ".md"), b, "builtin:"+e.Name())
		if err != nil {
			return nil, err
		}
		out[r.Name] = r
	}
	if repoRoot != "" {
		files, _ := filepath.Glob(filepath.Join(repoRoot, ".supervisor", "roles", "*.md"))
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
