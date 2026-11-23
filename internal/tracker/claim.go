package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Comment is an issue/PR conversation comment.
type Comment struct {
	ID      int64     `json:"id"`
	Author  string    `json:"author"`
	Body    string    `json:"body"`
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`
}

// Claimer can assign issues/PRs and read/write their comments. Supervisor
// workers claim what they work on: assignment to the logged-in account plus a
// claim comment that names the agent and its session.
type Claimer interface {
	Whoami(ctx context.Context) (string, error)
	Assign(ctx context.Context, kind, key string) error // kind: "issue" | "pr"
	Comment(ctx context.Context, kind, key, body string) error
	Comments(ctx context.Context, kind, key string) ([]Comment, error)
	// EditComment rewrites one of our comments (claim heartbeats, no notification noise).
	EditComment(ctx context.Context, kind, key string, id int64, body string) error
}

// Claim is the machine-readable part of a claim comment.
type Claim struct {
	Instance string `json:"instance"` // sup daemon instance (stable per repo checkout)
	Host     string `json:"host"`
	Team     string `json:"team"`
	Agent    string `json:"agent"`
	Role     string `json:"role"`
	Session  string `json:"session"`
	CLI      string `json:"cli,omitempty"`    // coding agent (herdr kind): claude, codex, pi, ...
	Model    string `json:"model,omitempty"`  // model the agent runs on
	Effort   string `json:"effort,omitempty"` // thinking level
	State    string `json:"state"`            // active | released
	Note     string `json:"note,omitempty"`
	// Supersedes ends another instance's claim (takeover).
	Supersedes string `json:"supersedes,omitempty"`
	// Heartbeat: the owning daemon rewrites its claim comment periodically
	// while it runs. Status: working | held | waiting.
	Beat   string `json:"beat,omitempty"`
	Status string `json:"status,omitempty"`

	CommentID int64     `json:"-"`
	Login     string    `json:"-"`
	At        time.Time `json:"-"`
	BeatAt    time.Time `json:"-"` // zero for claims without heartbeats (older sup)
}

var claimRe = regexp.MustCompile(`<!--\s*sup-claim\s+(\{.*?\})\s*-->`)

// FormatClaim renders a claim comment: a short human-readable part (role,
// session, model) plus a hidden marker with everything other sup instances
// need to judge ownership (instance, host, team...).
func FormatClaim(c Claim) string {
	b, _ := json.Marshal(c)
	var human string
	if c.State == "released" {
		human = "Released by the supervisor."
		if c.Session != "" {
			human = fmt.Sprintf("Released by the supervisor (session `%s`).", c.Session)
		}
	} else {
		model := c.Model
		if model == "" {
			model = "default"
		}
		human = fmt.Sprintf("Claimed by a supervisor %s agent\n\n- session: `%s`", c.Role, c.Session)
		if c.CLI != "" {
			human += fmt.Sprintf("\n- agent: `%s`", c.CLI)
		}
		human += fmt.Sprintf("\n- model: `%s`", model)
		if c.Effort != "" {
			human += fmt.Sprintf("\n- thinking: `%s`", c.Effort)
		}
		if c.Beat != "" {
			human += fmt.Sprintf("\n- heartbeat: %s (%s)", c.Beat, c.Status)
		}
		if c.Supersedes != "" {
			human += "\n\nTakes over the previous claim."
		}
	}
	if c.Note != "" {
		human += "\n\n" + c.Note
	}
	return human + "\n\n<!-- sup-claim " + string(b) + " -->"
}

// ParseClaims extracts claims from comments, oldest first.
func ParseClaims(cs []Comment) []Claim {
	var out []Claim
	for _, cm := range cs {
		m := claimRe.FindStringSubmatch(cm.Body)
		if m == nil {
			continue
		}
		var c Claim
		if json.Unmarshal([]byte(m[1]), &c) != nil || c.Instance == "" {
			continue
		}
		c.CommentID, c.Login, c.At = cm.ID, cm.Author, cm.Created
		if t, err := time.Parse(time.RFC3339, c.Beat); err == nil {
			c.BeatAt = t
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CommentID < out[j].CommentID })
	return out
}

// Owner returns the winning active claim for a role group: each instance's
// latest claim decides whether it is still active; among active instances the
// one whose active streak started earliest wins (first claimer wins races).
func Owner(claims []Claim, roleFilter func(role string) bool) (Claim, bool) {
	type streak struct {
		start  int64
		latest Claim
	}
	by := map[string]*streak{}
	for _, c := range claims {
		if roleFilter != nil && !roleFilter(c.Role) {
			continue
		}
		s := by[c.Instance]
		if s == nil {
			s = &streak{}
			by[c.Instance] = s
		}
		if c.State == "active" && (s.latest.State != "active") {
			s.start = c.CommentID
		}
		s.latest = c
		if c.State == "active" && c.Supersedes != "" && c.Supersedes != c.Instance {
			if old := by[c.Supersedes]; old != nil && old.latest.State == "active" {
				old.latest.State = "superseded"
			}
		}
	}
	var best *streak
	for _, s := range by {
		if s.latest.State != "active" {
			continue
		}
		if best == nil || s.start < best.start {
			best = s
		}
	}
	if best == nil {
		return Claim{}, false
	}
	return best.latest, true
}

// TrustClaims drops claims that must not influence ownership:
//   - claims whose comment author is not trusted (anyone can paste a marker);
//   - claims naming our own instance but written by another account;
//   - claims naming an instance whose earlier claims came from another
//     account (an instance id is pinned to the first trusted author).
//
// With selfLogin unknown ("", whoami failed) only authors accepted by trusted
// count (callers pass the configured claim_authors then): a stranger's marker
// must never block an issue or reach the coordinator.
func TrustClaims(claims []Claim, selfInstance, selfLogin string, trusted func(login string) bool) []Claim {
	pinned := map[string]string{}
	if selfLogin != "" {
		pinned[selfInstance] = selfLogin
	}
	var out []Claim
	for _, c := range claims {
		self := selfLogin != "" && strings.EqualFold(c.Login, selfLogin)
		if !self && (trusted == nil || c.Login == "" || !trusted(c.Login)) {
			continue
		}
		if p, ok := pinned[c.Instance]; ok && !strings.EqualFold(p, c.Login) {
			continue
		}
		pinned[c.Instance] = c.Login
		out = append(out, c)
	}
	return out
}

// WorkerRole reports whether a role claims an issue as its implementer.
func WorkerRole(role string) bool { return role != "reviewer" }

// ---- implementations ----

type ghComment struct {
	ID        int64     `json:"id"`
	Body      string    `json:"body"`
	User      user      `json:"user"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func toComments(raw []ghComment) []Comment {
	out := make([]Comment, len(raw))
	for i, c := range raw {
		out[i] = Comment{ID: c.ID, Author: string(c.User), Body: c.Body, Created: c.CreatedAt, Updated: c.UpdatedAt}
	}
	return out
}

func kindCmd(kind string) string {
	if kind == "pr" {
		return "pr"
	}
	return "issue"
}

// GitHub

func (g *GitHub) Whoami(ctx context.Context) (string, error) {
	out, err := g.r.run(ctx, "api", "user", "--jq", ".login")
	return strings.TrimSpace(string(out)), err
}

func (g *GitHub) Assign(ctx context.Context, kind, key string) error {
	_, err := g.r.run(ctx, append([]string{kindCmd(kind), "edit", key, "--add-assignee", "@me"}, repoArgs(g.repo)...)...)
	return err
}

func (g *GitHub) Comment(ctx context.Context, kind, key, body string) error {
	_, err := g.r.runIn(ctx, body, append([]string{kindCmd(kind), "comment", key, "--body-file", "-"}, repoArgs(g.repo)...)...)
	return err
}

func (g *GitHub) Comments(ctx context.Context, kind, key string) ([]Comment, error) {
	repo := "{owner}/{repo}"
	if g.repo != "" {
		repo = g.repo
	}
	var pages [][]ghComment
	err := g.r.json(ctx, &pages, "api", "--paginate", "--slurp", "repos/"+repo+"/issues/"+key+"/comments")
	var raw []ghComment
	for _, p := range pages {
		raw = append(raw, p...)
	}
	if err != nil {
		// older gh without --slurp: page by hand, all pages or an error
		raw = nil
		for page := 1; ; page++ {
			if page > maxCommentPages {
				return nil, fmt.Errorf("issue %s: %w (more than %d pages)", key, ErrTruncated, maxCommentPages)
			}
			var p []ghComment
			if err2 := g.r.json(ctx, &p, "api", fmt.Sprintf("repos/%s/issues/%s/comments?per_page=100&page=%d", repo, key, page)); err2 != nil {
				return nil, fmt.Errorf("%v (and paging by hand: %w)", err, err2)
			}
			raw = append(raw, p...)
			if len(p) < 100 {
				break
			}
		}
	}
	return toComments(raw), nil
}

// ErrTruncated: a comment list could not be read completely. Claims are
// judged on complete lists only: a missing page could hold the owner.
var ErrTruncated = errors.New("comment list incomplete")

const maxCommentPages = 200

func bodyJSON(body string) string {
	b, _ := json.Marshal(map[string]string{"body": body})
	return string(b)
}

func (g *GitHub) EditComment(ctx context.Context, kind, key string, id int64, body string) error {
	repo := "{owner}/{repo}"
	if g.repo != "" {
		repo = g.repo
	}
	_, err := g.r.runIn(ctx, bodyJSON(body), "api", "-X", "PATCH", fmt.Sprintf("repos/%s/issues/comments/%d", repo, id), "--input", "-")
	return err
}

// Gitea

func (g *Gitea) EditComment(ctx context.Context, kind, key string, id int64, body string) error {
	repo := "{owner}/{repo}"
	if g.repo != "" {
		repo = g.repo
	}
	_, err := g.r.runIn(ctx, bodyJSON(body), append([]string{"api", "-X", "PATCH", fmt.Sprintf("repos/%s/issues/comments/%d", repo, id), "--input", "-"}, repoArgs(g.repo)...)...)
	return err
}

func (g *Gitea) Whoami(ctx context.Context) (string, error) {
	var u struct {
		Login string `json:"login"`
	}
	err := g.r.json(ctx, &u, "api", "user")
	return u.Login, err
}

func (g *Gitea) Assign(ctx context.Context, kind, key string) error {
	_, err := g.r.run(ctx, append([]string{kindCmd(kind), "edit", key, "--add-assignee", "@me"}, repoArgs(g.repo)...)...)
	return err
}

func (g *Gitea) Comment(ctx context.Context, kind, key, body string) error {
	_, err := g.r.runIn(ctx, body, append([]string{kindCmd(kind), "comment", key, "--body-file", "-"}, repoArgs(g.repo)...)...)
	return err
}

func (g *Gitea) Comments(ctx context.Context, kind, key string) ([]Comment, error) {
	repo := "{owner}/{repo}"
	if g.repo != "" {
		repo = g.repo
	}
	var all []Comment
	seen := map[int64]bool{}
	for page := 1; ; page++ {
		if page > maxCommentPages {
			return nil, fmt.Errorf("issue %s: %w (more than %d pages)", key, ErrTruncated, maxCommentPages)
		}
		var raw []ghComment
		if err := g.r.json(ctx, &raw, append([]string{"api", fmt.Sprintf("repos/%s/issues/%s/comments?limit=50&page=%d", repo, key, page)}, repoArgs(g.repo)...)...); err != nil {
			return nil, err
		}
		// Gitea's issue comment list takes no paging (checked on 28.4: every
		// page is the whole list), so the end is a page that adds nothing
		// new; that also covers the empty page of a server that pages, and
		// its shorter pages (MAX_RESPONSE_ITEMS below the limit) go on
		added := 0
		for _, c := range toComments(raw) {
			if !seen[c.ID] {
				seen[c.ID] = true
				all = append(all, c)
				added++
			}
		}
		if added == 0 {
			break
		}
	}
	return all, nil
}

// GitLab (untested)

func (g *GitLab) Whoami(ctx context.Context) (string, error) {
	var u struct {
		Username string `json:"username"`
	}
	err := g.r.json(ctx, &u, "api", "user")
	return u.Username, err
}

func (g *GitLab) Assign(ctx context.Context, kind, key string) error {
	cmd := "issue"
	if kind == "pr" {
		cmd = "mr"
	}
	_, err := g.r.run(ctx, append([]string{cmd, "update", key, "--assignee", "+@me"}, repoArgs(g.repo)...)...)
	return err
}

func (g *GitLab) Comment(ctx context.Context, kind, key, body string) error {
	cmd := "issue"
	if kind == "pr" {
		cmd = "mr"
	}
	_, err := g.r.run(ctx, append([]string{cmd, "note", key, "-m", body}, repoArgs(g.repo)...)...)
	return err
}

func (g *GitLab) Comments(ctx context.Context, kind, key string) ([]Comment, error) {
	path := "issues"
	if kind == "pr" {
		path = "merge_requests"
	}
	var out []Comment
	for page := 1; ; page++ {
		if page > maxCommentPages {
			return nil, fmt.Errorf("%s %s: %w (more than %d pages)", kind, key, ErrTruncated, maxCommentPages)
		}
		var raw []struct {
			ID        int64     `json:"id"`
			Body      string    `json:"body"`
			Author    user      `json:"author"`
			CreatedAt time.Time `json:"created_at"`
		}
		if err := g.r.json(ctx, &raw, "api", fmt.Sprintf("projects/:id/%s/%s/notes?per_page=100&sort=asc&page=%d", path, key, page)); err != nil {
			return nil, err
		}
		for _, c := range raw {
			out = append(out, Comment{ID: c.ID, Author: string(c.Author), Body: c.Body, Created: c.CreatedAt})
		}
		if len(raw) < 100 {
			return out, nil
		}
	}
}

func (g *GitLab) EditComment(ctx context.Context, kind, key string, id int64, body string) error {
	path := "issues"
	if kind == "pr" {
		path = "merge_requests"
	}
	_, err := g.r.run(ctx, "api", "-X", "PUT", fmt.Sprintf("projects/:id/%s/%s/notes/%d", path, key, id), "-f", "body="+body)
	return err
}

// Jira (issues) + code host (PRs) — untested

func (j *Jira) EditComment(ctx context.Context, kind, key string, id int64, body string) error {
	if kind == "pr" {
		if c, ok := j.code.(Claimer); ok {
			return c.EditComment(ctx, kind, key, id, body)
		}
		return nil
	}
	return j.do(ctx, "PUT", fmt.Sprintf("/rest/api/2/issue/%s/comment/%d", key, id), map[string]string{"body": body}, nil)
}

// CodeWhoami is the login on the code host (GitHub, Gitea, GitLab), which
// PR authors are compared with. Whoami is the Jira account id, which issue
// claims and assignees use.
func (j *Jira) CodeWhoami(ctx context.Context) (string, error) {
	if c, ok := j.code.(Claimer); ok {
		return c.Whoami(ctx)
	}
	return "", fmt.Errorf("code host %s has no login lookup", j.code.Name())
}

func (j *Jira) Whoami(ctx context.Context) (string, error) {
	var me struct {
		AccountID string `json:"accountId"`
		Name      string `json:"name"`
	}
	if err := j.do(ctx, "GET", "/rest/api/2/myself", nil, &me); err != nil {
		return "", err
	}
	if me.AccountID != "" {
		return me.AccountID, nil
	}
	return me.Name, nil
}

func (j *Jira) Assign(ctx context.Context, kind, key string) error {
	if kind == "pr" {
		if c, ok := j.code.(Claimer); ok {
			return c.Assign(ctx, kind, key)
		}
		return nil
	}
	id, err := j.Whoami(ctx)
	if err != nil {
		return err
	}
	return j.do(ctx, "PUT", "/rest/api/2/issue/"+key+"/assignee", map[string]string{"accountId": id}, nil)
}

func (j *Jira) Comment(ctx context.Context, kind, key, body string) error {
	if kind == "pr" {
		if c, ok := j.code.(Claimer); ok {
			return c.Comment(ctx, kind, key, body)
		}
		return nil
	}
	return j.do(ctx, "POST", "/rest/api/2/issue/"+key+"/comment", map[string]string{"body": body}, nil)
}

func (j *Jira) Comments(ctx context.Context, kind, key string) ([]Comment, error) {
	if kind == "pr" {
		if c, ok := j.code.(Claimer); ok {
			return c.Comments(ctx, kind, key)
		}
		return nil, nil
	}
	var out []Comment
	for start, pages := 0, 0; ; pages++ {
		if pages >= maxCommentPages {
			return nil, fmt.Errorf("issue %s: %w (more than %d pages)", key, ErrTruncated, maxCommentPages)
		}
		var res struct {
			StartAt  int `json:"startAt"`
			Total    int `json:"total"`
			Comments []struct {
				ID     string `json:"id"`
				Body   string `json:"body"`
				Author struct {
					AccountID string `json:"accountId"`
				} `json:"author"`
				Created string `json:"created"`
			} `json:"comments"`
		}
		if err := j.do(ctx, "GET", fmt.Sprintf("/rest/api/2/issue/%s/comment?startAt=%d&maxResults=100&orderBy=created", key, start), nil, &res); err != nil {
			return nil, err
		}
		for _, c := range res.Comments {
			var id int64
			fmt.Sscan(c.ID, &id)
			created, _ := time.Parse("2006-01-02T15:04:05.000-0700", c.Created)
			out = append(out, Comment{ID: id, Author: c.Author.AccountID, Body: c.Body, Created: created})
		}
		start += len(res.Comments)
		if len(res.Comments) == 0 || start >= res.Total {
			return out, nil
		}
	}
}
