// Package tracker abstracts issue trackers / code hosts behind their CLIs.
package tracker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Issue struct {
	Key       string    `json:"key"` // "12" or "PROJ-12"
	Title     string    `json:"title"`
	URL       string    `json:"url"`
	State     string    `json:"state"` // open|closed
	Labels    []string  `json:"labels"`
	Author    string    `json:"author"`
	Assignees []string  `json:"assignees"`
	Updated   time.Time `json:"updated"`
	Milestone string    `json:"milestone,omitempty"` // title (Jira: the first fix version)
	// Ref: the branch (or tag) the issue is about, where the tracker keeps
	// one (Gitea): "dev", "refs/heads/dev", "refs/tags/v1"; "" for none.
	Ref string `json:"ref,omitempty"`
}

// MilestoneCounter confirms that a milestone has no open issue left (the open
// list may be cut by its limit, or lag).
type MilestoneCounter interface {
	// OpenInMilestone counts open issues in the milestone; any number > 0
	// may be reported as 1.
	OpenInMilestone(ctx context.Context, title string) (int, error)
}

// OpenCounter counts the open issues of the whole repository (or Jira
// project), whatever the team's filters (labels, jira_jql) let through: full
// acceptance needs every issue closed. Any number > 0 may be reported as 1.
type OpenCounter interface {
	OpenIssues(ctx context.Context) (int, error)
}

type milestone struct {
	Title string `json:"title"`
}

func (m *milestone) title() string {
	if m == nil {
		return ""
	}
	return m.Title
}

type PR struct {
	Number  int    `json:"number"`
	Title   string `json:"title"`
	URL     string `json:"url"`
	State   string `json:"state"` // open|closed|merged
	HeadRef string `json:"head_ref"`
	HeadSHA string `json:"head_sha,omitempty"` // commit the PR currently points at (reviewer checkout check)
	// CrossRepo: the head branch lives in another repository (fork PR).
	CrossRepo bool   `json:"cross_repo,omitempty"`
	Author    string `json:"author,omitempty"` // login that opened the PR
	BaseRef   string `json:"base_ref"`
	Body      string `json:"body"`
	Draft     bool   `json:"draft"`
}

type Tracker interface {
	Name() string
	IssueCmd() string // e.g. "gh issue"
	PRCmd() string    // e.g. "gh pr"
	ListOpenIssues(ctx context.Context) ([]Issue, error)
	ListOpenPRs(ctx context.Context) ([]PR, error)
	GetIssue(ctx context.Context, key string) (Issue, error)
	GetPR(ctx context.Context, n int) (PR, error)
	CloseIssue(ctx context.Context, key, comment string) error
}

// ---- runner ----

type runner struct {
	dir string
	bin string
	env []string
}

func (r runner) run(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.bin, args...)
	cmd.Dir = r.dir
	cmd.Env = append(os.Environ(), r.env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %v: %s", r.bin, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// runIn runs with stdin (for --body-file -).
func (r runner) runIn(ctx context.Context, stdin string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.bin, args...)
	cmd.Dir = r.dir
	cmd.Env = append(os.Environ(), r.env...)
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %v: %s", r.bin, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func (r runner) json(ctx context.Context, v any, args ...string) error {
	out, err := r.run(ctx, args...)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(out, v); err != nil {
		return fmt.Errorf("%s %s: decode: %w", r.bin, strings.Join(args, " "), err)
	}
	return nil
}

// label decodes either "name" or {"name": "..."}.
type label string

func (l *label) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*l = label(s)
		return nil
	}
	var o struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(b, &o); err != nil {
		return err
	}
	*l = label(o.Name)
	return nil
}

// ref decodes a branch given as "name" or {"ref"|"name"|"label": "..."}.
type ref string

func (r *ref) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*r = ref(s)
		return nil
	}
	var o map[string]any
	if err := json.Unmarshal(b, &o); err != nil {
		return err
	}
	for _, k := range []string{"ref", "name", "branch", "label"} {
		if v, ok := o[k].(string); ok && v != "" {
			*r = ref(v)
			return nil
		}
	}
	return nil
}

// user decodes "login" or {"login"|"username"|"name": "..."}.
type user string

func (u *user) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*u = user(s)
		return nil
	}
	var o map[string]any
	if err := json.Unmarshal(b, &o); err != nil {
		return nil
	}
	for _, k := range []string{"login", "username", "name"} {
		if v, ok := o[k].(string); ok && v != "" {
			*u = user(v)
			return nil
		}
	}
	return nil
}

func users(us []user) []string {
	out := make([]string, 0, len(us))
	for _, u := range us {
		if u != "" {
			out = append(out, string(u))
		}
	}
	return out
}

func labels(ls []label) []string {
	out := make([]string, len(ls))
	for i, l := range ls {
		out[i] = string(l)
	}
	return out
}

func repoArgs(repo string) []string {
	if repo == "" {
		return nil
	}
	return []string{"-R", repo}
}

// ---- detection ----

// Detect picks a tracker kind from the git remote of dir.
func Detect(dir string) string {
	cmd := exec.Command("git", "remote", "get-url", "origin")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "none"
	}
	host := remoteHost(strings.TrimSpace(string(out)))
	switch {
	case host == "github.com" || strings.HasSuffix(host, ".github.com"):
		return "github"
	case strings.Contains(host, "gitlab"):
		return "gitlab"
	}
	if giteaHostKnown(host) {
		return "gitea"
	}
	if strings.Contains(host, "gitea") || strings.Contains(host, "forgejo") {
		return "gitea"
	}
	return "none"
}

func remoteHost(remote string) string {
	if u, err := url.Parse(remote); err == nil && u.Host != "" {
		return u.Hostname()
	}
	// scp-like: git@host:owner/repo.git
	if i := strings.Index(remote, "@"); i >= 0 {
		remote = remote[i+1:]
	}
	if i := strings.Index(remote, ":"); i >= 0 {
		return remote[:i]
	}
	return remote
}

// giteaHostKnown checks whether `gt` has a login for host.
func giteaHostKnown(host string) bool {
	if _, err := exec.LookPath("gt"); err != nil {
		return false
	}
	out, err := exec.Command("gt", "auth", "status").CombinedOutput()
	if err != nil && len(out) == 0 {
		return false
	}
	return strings.Contains(string(out), host)
}

// New constructs a tracker of the given kind for the repo at dir.
func New(kind, dir, repo string, jira JiraConfig) (Tracker, error) {
	if kind == "" || kind == "auto" {
		kind = Detect(dir)
	}
	switch kind {
	case "github":
		return &GitHub{r: runner{dir: dir, bin: "gh"}, repo: repo}, nil
	case "gitea":
		return &Gitea{r: runner{dir: dir, bin: "gt"}, repo: repo}, nil
	case "gitlab":
		return &GitLab{r: runner{dir: dir, bin: "glab"}, repo: repo}, nil
	case "jira":
		host := jira.CodeHost
		if host == "" || host == "auto" {
			host = Detect(dir)
		}
		if host == "jira" {
			return nil, fmt.Errorf("jira code_host must be a git host")
		}
		code, err := New(host, dir, repo, JiraConfig{})
		if err != nil {
			return nil, err
		}
		return NewJira(jira, code)
	case "none":
		return None{}, nil
	}
	return nil, fmt.Errorf("unknown tracker kind %q", kind)
}

// ---- None ----

type None struct{}

func (None) Name() string                                    { return "none" }
func (None) IssueCmd() string                                { return "(no tracker)" }
func (None) PRCmd() string                                   { return "(no tracker)" }
func (None) ListOpenIssues(context.Context) ([]Issue, error) { return nil, nil }
func (None) ListOpenPRs(context.Context) ([]PR, error)       { return nil, nil }
func (None) GetIssue(context.Context, string) (Issue, error) {
	return Issue{}, fmt.Errorf("no tracker")
}
func (None) GetPR(context.Context, int) (PR, error)           { return PR{}, fmt.Errorf("no tracker") }
func (None) CloseIssue(context.Context, string, string) error { return nil }

// ---- GitHub (gh) ----

type GitHub struct {
	r    runner
	repo string
}

func (g *GitHub) Name() string     { return "github" }
func (g *GitHub) IssueCmd() string { return "gh issue" }
func (g *GitHub) PRCmd() string    { return "gh pr" }

type ghIssue struct {
	Number    int        `json:"number"`
	Title     string     `json:"title"`
	URL       string     `json:"url"`
	State     string     `json:"state"`
	Labels    []label    `json:"labels"`
	Author    user       `json:"author"`
	Assignees []user     `json:"assignees"`
	UpdatedAt time.Time  `json:"updatedAt"`
	Milestone *milestone `json:"milestone"`
}

func (i ghIssue) issue() Issue {
	return Issue{Key: strconv.Itoa(i.Number), Title: i.Title, URL: i.URL, State: strings.ToLower(i.State), Labels: labels(i.Labels),
		Author: string(i.Author), Assignees: users(i.Assignees), Updated: i.UpdatedAt, Milestone: i.Milestone.title()}
}

func (g *GitHub) OpenIssues(ctx context.Context) (int, error) {
	var raw []ghIssue
	args := append([]string{"issue", "list", "--state", "open", "--limit", "1", "--json", "number"}, repoArgs(g.repo)...)
	err := g.r.json(ctx, &raw, args...)
	return len(raw), err
}

func (g *GitHub) OpenInMilestone(ctx context.Context, title string) (int, error) {
	var raw []ghIssue
	args := append([]string{"issue", "list", "--state", "open", "--milestone", title, "--limit", "1", "--json", "number"}, repoArgs(g.repo)...)
	err := g.r.json(ctx, &raw, args...)
	return len(raw), err
}

type ghPR struct {
	Number      int    `json:"number"`
	Title       string `json:"title"`
	URL         string `json:"url"`
	State       string `json:"state"`
	HeadRefName string `json:"headRefName"`
	HeadRefOid  string `json:"headRefOid"`
	CrossRepo   bool   `json:"isCrossRepository"`
	Author      user   `json:"author"`
	BaseRefName string `json:"baseRefName"`
	Body        string `json:"body"`
	IsDraft     bool   `json:"isDraft"`
}

func (p ghPR) pr() PR {
	return PR{Number: p.Number, Title: p.Title, URL: p.URL, State: strings.ToLower(p.State),
		HeadRef: p.HeadRefName, HeadSHA: p.HeadRefOid, CrossRepo: p.CrossRepo, Author: string(p.Author), BaseRef: p.BaseRefName, Body: p.Body, Draft: p.IsDraft}
}

func (g *GitHub) ListOpenIssues(ctx context.Context) ([]Issue, error) {
	var raw []ghIssue
	args := append([]string{"issue", "list", "--state", "open", "--limit", "500", "--json", "number,title,url,state,labels,author,assignees,updatedAt,milestone"}, repoArgs(g.repo)...)
	if err := g.r.json(ctx, &raw, args...); err != nil {
		return nil, err
	}
	out := make([]Issue, len(raw))
	for i, x := range raw {
		out[i] = x.issue()
	}
	return out, nil
}

func (g *GitHub) ListOpenPRs(ctx context.Context) ([]PR, error) {
	var raw []ghPR
	args := append([]string{"pr", "list", "--state", "open", "--limit", "300", "--json", "number,title,url,state,headRefName,headRefOid,baseRefName,body,isDraft,isCrossRepository,author"}, repoArgs(g.repo)...)
	if err := g.r.json(ctx, &raw, args...); err != nil {
		return nil, err
	}
	out := make([]PR, len(raw))
	for i, x := range raw {
		out[i] = x.pr()
	}
	return out, nil
}

func (g *GitHub) GetIssue(ctx context.Context, key string) (Issue, error) {
	var raw ghIssue
	args := append([]string{"issue", "view", key, "--json", "number,title,url,state,labels,author,assignees,updatedAt,milestone"}, repoArgs(g.repo)...)
	err := g.r.json(ctx, &raw, args...)
	return raw.issue(), err
}

func (g *GitHub) GetPR(ctx context.Context, n int) (PR, error) {
	var raw ghPR
	args := append([]string{"pr", "view", strconv.Itoa(n), "--json", "number,title,url,state,headRefName,headRefOid,baseRefName,body,isDraft,isCrossRepository,author"}, repoArgs(g.repo)...)
	err := g.r.json(ctx, &raw, args...)
	return raw.pr(), err
}

func (g *GitHub) CloseIssue(ctx context.Context, key, comment string) error {
	if _, err := g.r.run(ctx, append([]string{"issue", "close", key}, repoArgs(g.repo)...)...); err != nil {
		return err
	}
	// only once it is closed: a close that keeps failing is retried, and
	// must not leave one more comment each time
	if comment != "" {
		_ = g.Comment(ctx, "issue", key, comment)
	}
	return nil
}

// ---- Gitea (gt) ----

type Gitea struct {
	r    runner
	repo string

	mu       sync.Mutex
	fullName string // owner/name of this repo (fork detection)
	// noRef: when the CLI did not know the issue's ref field (issues have no
	// branch then); it is asked again after refRetry, it may be upgraded
	noRef time.Time
}

const refRetry = time.Hour

// issueJSON reads issues (fields) with their ref where the CLI knows that
// field; an older one is asked again without it (no branch, rather than no
// issues).
func (g *Gitea) issueJSON(ctx context.Context, v any, fields string, args ...string) error {
	if g.noRefNow() {
		return g.r.json(ctx, v, append(args, "--json", fields)...)
	}
	err := g.r.json(ctx, v, append(args, "--json", fields+",ref")...)
	if unknownField(err, "ref") {
		g.mu.Lock()
		g.noRef = time.Now()
		g.mu.Unlock()
		err = g.r.json(ctx, v, append(args, "--json", fields)...)
	}
	return err
}

func (g *Gitea) noRefNow() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.noRef.IsZero() && time.Since(g.noRef) < refRetry
}

// RefsKnown: the CLI reports an issue's ref (its branch).
func (g *Gitea) RefsKnown() bool { return !g.noRefNow() }

// self returns this repo's owner/name (configured, or asked once).
func (g *Gitea) self(ctx context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fullName != "" {
		return g.fullName, nil
	}
	if g.repo != "" {
		g.fullName = g.repo
		return g.fullName, nil
	}
	var x struct {
		FullName string `json:"full_name"`
	}
	if err := g.r.json(ctx, &x, "repo", "view", "--json", "full_name"); err != nil {
		return "", fmt.Errorf("repo lookup (for fork detection): %w", err)
	}
	if x.FullName == "" {
		return "", fmt.Errorf("repo lookup returned no full_name")
	}
	g.fullName = x.FullName
	return g.fullName, nil
}

func (g *Gitea) Name() string     { return "gitea" }
func (g *Gitea) IssueCmd() string { return "gt issue" }
func (g *Gitea) PRCmd() string    { return "gt pr" }

type gtIssue struct {
	Number    int        `json:"number"`
	Title     string     `json:"title"`
	URL       string     `json:"url"`
	State     string     `json:"state"`
	Labels    []label    `json:"labels"`
	Kind      string     `json:"kind"`
	Author    user       `json:"author"`
	Assignees []user     `json:"assignees"`
	UpdatedAt time.Time  `json:"updated_at"`
	Milestone *milestone `json:"milestone"`
	Ref       string     `json:"ref"`
}

func (g *Gitea) OpenIssues(ctx context.Context) (int, error) {
	var raw []gtIssue
	args := append([]string{"issue", "list", "--state", "open", "--kind", "issues", "--limit", "1", "--json", "number"}, repoArgs(g.repo)...)
	err := g.r.json(ctx, &raw, args...)
	return len(raw), err
}

func (g *Gitea) OpenInMilestone(ctx context.Context, title string) (int, error) {
	var raw []gtIssue
	args := append([]string{"issue", "list", "--state", "open", "--kind", "issues", "--milestone", title, "--limit", "1", "--json", "number"}, repoArgs(g.repo)...)
	err := g.r.json(ctx, &raw, args...)
	return len(raw), err
}

type gtPR struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	URL    string `json:"url"`
	State  string `json:"state"`
	Merged bool   `json:"merged"`
	Head   ref    `json:"head"`
	SHA    string `json:"head_sha"`
	Repo   ref    `json:"head_repo"`
	Author user   `json:"author"`
	Base   ref    `json:"base"`
	Body   string `json:"body"`
	Draft  bool   `json:"draft"`
}

func (p gtPR) pr(self string) PR {
	st := strings.ToLower(p.State)
	if p.Merged {
		st = "merged"
	}
	return PR{Number: p.Number, Title: p.Title, URL: p.URL, State: st, HeadRef: string(p.Head), HeadSHA: p.SHA,
		CrossRepo: p.Repo != "" && !strings.EqualFold(string(p.Repo), self), Author: string(p.Author), BaseRef: string(p.Base), Body: p.Body, Draft: p.Draft}
}

func (g *Gitea) ListOpenIssues(ctx context.Context) ([]Issue, error) {
	var raw []gtIssue
	args := append([]string{"issue", "list", "--state", "open", "--kind", "issues", "--limit", "500"}, repoArgs(g.repo)...)
	if err := g.issueJSON(ctx, &raw, "number,title,url,state,labels,kind,author,assignees,updated_at,milestone", args...); err != nil {
		return nil, err
	}
	var out []Issue
	for _, x := range raw {
		if x.Kind != "" && x.Kind != "issue" {
			continue
		}
		out = append(out, Issue{Key: strconv.Itoa(x.Number), Title: x.Title, URL: x.URL, State: strings.ToLower(x.State), Labels: labels(x.Labels),
			Author: string(x.Author), Assignees: users(x.Assignees), Updated: x.UpdatedAt, Milestone: x.Milestone.title(), Ref: x.Ref})
	}
	return out, nil
}

const gtPRFields = "number,title,url,state,merged,head,head_sha,head_repo,base,body,draft,author"

func (g *Gitea) ListOpenPRs(ctx context.Context) ([]PR, error) {
	self, err := g.self(ctx)
	if err != nil {
		return nil, err
	}
	var raw []gtPR
	args := append([]string{"pr", "list", "--state", "open", "--limit", "300", "--json", gtPRFields}, repoArgs(g.repo)...)
	if err := g.r.json(ctx, &raw, args...); err != nil {
		return nil, err
	}
	out := make([]PR, len(raw))
	for i, x := range raw {
		out[i] = x.pr(self)
	}
	return out, nil
}

func (g *Gitea) GetIssue(ctx context.Context, key string) (Issue, error) {
	var x gtIssue
	args := append([]string{"issue", "view", key}, repoArgs(g.repo)...)
	err := g.issueJSON(ctx, &x, "number,title,url,state,labels,author,assignees,updated_at,milestone", args...)
	return Issue{Key: strconv.Itoa(x.Number), Title: x.Title, URL: x.URL, State: strings.ToLower(x.State), Labels: labels(x.Labels),
		Author: string(x.Author), Assignees: users(x.Assignees), Updated: x.UpdatedAt, Milestone: x.Milestone.title(), Ref: x.Ref}, err
}

func (g *Gitea) GetPR(ctx context.Context, n int) (PR, error) {
	self, err := g.self(ctx)
	if err != nil {
		return PR{}, err
	}
	var x gtPR
	args := append([]string{"pr", "view", strconv.Itoa(n), "--json", gtPRFields}, repoArgs(g.repo)...)
	err = g.r.json(ctx, &x, args...)
	return x.pr(self), err
}

func (g *Gitea) CloseIssue(ctx context.Context, key, comment string) error {
	if _, err := g.r.run(ctx, append([]string{"issue", "close", key}, repoArgs(g.repo)...)...); err != nil {
		return err
	}
	// only once it is closed: a close that keeps failing is retried, and
	// must not leave one more comment each time
	if comment != "" {
		_ = g.Comment(ctx, "issue", key, comment)
	}
	return nil
}

// ---- GitLab (glab) — untested ----

type GitLab struct {
	r    runner
	repo string
}

func (g *GitLab) Name() string     { return "gitlab" }
func (g *GitLab) IssueCmd() string { return "glab issue" }
func (g *GitLab) PRCmd() string    { return "glab mr" }

type glIssue struct {
	Author    user       `json:"author"`
	Assignees []user     `json:"assignees"`
	UpdatedAt time.Time  `json:"updated_at"`
	IID       int        `json:"iid"`
	Title     string     `json:"title"`
	WebURL    string     `json:"web_url"`
	State     string     `json:"state"`
	Labels    []string   `json:"labels"`
	Milestone *milestone `json:"milestone"`
}

func (g *GitLab) OpenIssues(ctx context.Context) (int, error) {
	var raw []glIssue
	args := append([]string{"issue", "list", "--per-page", "1", "--output", "json"}, repoArgs(g.repo)...)
	err := g.r.json(ctx, &raw, args...)
	return len(raw), err
}

func (g *GitLab) OpenInMilestone(ctx context.Context, title string) (int, error) {
	var raw []glIssue
	args := append([]string{"issue", "list", "--milestone", title, "--per-page", "1", "--output", "json"}, repoArgs(g.repo)...)
	err := g.r.json(ctx, &raw, args...)
	return len(raw), err
}

func (x glIssue) issue() Issue {
	st := strings.ToLower(x.State)
	if st == "opened" {
		st = "open"
	}
	is := Issue{Key: strconv.Itoa(x.IID), Title: x.Title, URL: x.WebURL, State: st, Labels: x.Labels, Author: string(x.Author), Updated: x.UpdatedAt,
		Milestone: x.Milestone.title()}
	for _, a := range x.Assignees {
		is.Assignees = append(is.Assignees, string(a))
	}
	return is
}

type glMR struct {
	IID          int    `json:"iid"`
	Title        string `json:"title"`
	WebURL       string `json:"web_url"`
	State        string `json:"state"`
	SourceBranch string `json:"source_branch"`
	SHA          string `json:"sha"`
	SourceProj   int    `json:"source_project_id"`
	TargetProj   int    `json:"target_project_id"`
	Author       user   `json:"author"`
	TargetBranch string `json:"target_branch"`
	Description  string `json:"description"`
	Draft        bool   `json:"draft"`
}

func (x glMR) pr() PR {
	st := strings.ToLower(x.State)
	if st == "opened" {
		st = "open"
	}
	return PR{Number: x.IID, Title: x.Title, URL: x.WebURL, State: st, HeadRef: x.SourceBranch, HeadSHA: x.SHA,
		CrossRepo: x.SourceProj != 0 && x.SourceProj != x.TargetProj, Author: string(x.Author), BaseRef: x.TargetBranch, Body: x.Description, Draft: x.Draft}
}

func (g *GitLab) ListOpenIssues(ctx context.Context) ([]Issue, error) {
	var raw []glIssue
	args := append([]string{"issue", "list", "--per-page", "100", "--output", "json"}, repoArgs(g.repo)...)
	if err := g.r.json(ctx, &raw, args...); err != nil {
		return nil, err
	}
	out := make([]Issue, len(raw))
	for i, x := range raw {
		out[i] = x.issue()
	}
	return out, nil
}

func (g *GitLab) ListOpenPRs(ctx context.Context) ([]PR, error) {
	var raw []glMR
	args := append([]string{"mr", "list", "--per-page", "100", "--output", "json"}, repoArgs(g.repo)...)
	if err := g.r.json(ctx, &raw, args...); err != nil {
		return nil, err
	}
	out := make([]PR, len(raw))
	for i, x := range raw {
		out[i] = x.pr()
	}
	return out, nil
}

func (g *GitLab) GetIssue(ctx context.Context, key string) (Issue, error) {
	var x glIssue
	args := append([]string{"issue", "view", key, "--output", "json"}, repoArgs(g.repo)...)
	err := g.r.json(ctx, &x, args...)
	return x.issue(), err
}

func (g *GitLab) GetPR(ctx context.Context, n int) (PR, error) {
	var x glMR
	args := append([]string{"mr", "view", strconv.Itoa(n), "--output", "json"}, repoArgs(g.repo)...)
	err := g.r.json(ctx, &x, args...)
	return x.pr(), err
}

func (g *GitLab) CloseIssue(ctx context.Context, key, comment string) error {
	if _, err := g.r.run(ctx, append([]string{"issue", "close", key}, repoArgs(g.repo)...)...); err != nil {
		return err
	}
	// only once it is closed (see GitHub.CloseIssue)
	if comment != "" {
		_ = g.Comment(ctx, "issue", key, comment)
	}
	return nil
}

// LookPathFor returns an error if the CLI for a tracker is not installed.
func LookPathFor(t Tracker) error {
	bin := ""
	switch t.(type) {
	case *GitHub:
		bin = "gh"
	case *Gitea:
		bin = "gt"
	case *GitLab:
		bin = "glab"
	}
	if bin == "" {
		return nil
	}
	if _, err := exec.LookPath(bin); err != nil {
		return fmt.Errorf("tracker %s needs %q on PATH", t.Name(), bin)
	}
	return nil
}
