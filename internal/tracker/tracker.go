// Package tracker abstracts issue trackers / code hosts behind their CLIs and APIs.
package tracker

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Issue struct {
	Key       string    `json:"key"`
	Title     string    `json:"title"`
	URL       string    `json:"url"`
	State     string    `json:"state"`
	Labels    []string  `json:"labels"`
	Author    string    `json:"author"`
	Assignees []string  `json:"assignees"`
	Updated   time.Time `json:"updated"`
	Milestone string    `json:"milestone,omitempty"`
	Ref       string    `json:"ref,omitempty"`
}

type PR struct {
	Number    int    `json:"number"`
	Title     string `json:"title"`
	URL       string `json:"url"`
	State     string `json:"state"`
	HeadRef   string `json:"head_ref"`
	HeadSHA   string `json:"head_sha,omitempty"`
	CrossRepo bool   `json:"cross_repo,omitempty"`
	Author    string `json:"author,omitempty"`
	BaseRef   string `json:"base_ref"`
	Body      string `json:"body"`
	Draft     bool   `json:"draft"`
}

type Comment struct {
	ID      int64     `json:"id"`
	Author  string    `json:"author"`
	Body    string    `json:"body"`
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`
}

type ReviewComment struct {
	ID     int64  `json:"id"`
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Author string `json:"author"`
	Body   string `json:"body,omitempty"`
	Thread int64  `json:"thread,omitempty"`
	Old    bool   `json:"old,omitempty"`
}

type Attachment struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

type Dep struct{ Ref, Key, State string }

type (
	Tracker interface {
		Name() string
		IssueCmd() string
		PRCmd() string
		ListOpenIssues(ctx context.Context) ([]Issue, error)
		ListOpenPRs(ctx context.Context) ([]PR, error)
		GetIssue(ctx context.Context, key string) (Issue, error)
		GetPR(ctx context.Context, n int) (PR, error)
		CloseIssue(ctx context.Context, key, comment string) error
	}
	MilestoneCounter interface {
		OpenInMilestone(ctx context.Context, title string) (int, error)
	}
	OpenCounter interface {
		OpenIssues(ctx context.Context) (int, error)
	}
	Claimer interface {
		Whoami(ctx context.Context) (string, error)
		Assign(ctx context.Context, kind, key string) error
		Comment(ctx context.Context, kind, key, body string) error
		Comments(ctx context.Context, kind, key string) ([]Comment, error)
		EditComment(ctx context.Context, kind, key string, id int64, body string) error
	}
	ReviewCommenter interface {
		ReviewComments(ctx context.Context, pr int) ([]ReviewComment, error)
	}
	DepReader interface {
		BlockedBy(ctx context.Context, key string) ([]Dep, error)
	}
	Attacher interface {
		Attachments(ctx context.Context, kind, key string) ([]Attachment, error)
	}
)

var (
	ErrTruncated       = errors.New("comment list incomplete")
	ErrNoInline        = errors.New("this code host cannot list inline review comments")
	ErrDepsUnsupported = errors.New("the tracker CLI does not know dependencies")
)

const (
	maxCommentPages = 200
	refRetry        = time.Hour
)

// ---- runner & JSON decoding helpers ----

type runner struct {
	dir, bin string
	env      []string
}

func (r runner) exec(ctx context.Context, stdin string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.bin, args...)
	cmd.Dir, cmd.Env = r.dir, append(os.Environ(), r.env...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %v: %s", r.bin, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func (r runner) run(ctx context.Context, args ...string) ([]byte, error) {
	return r.exec(ctx, "", args...)
}
func (r runner) runIn(ctx context.Context, stdin string, args ...string) ([]byte, error) {
	return r.exec(ctx, stdin, args...)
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

func withRepo(repo string, args ...string) []string {
	if repo != "" {
		return append(args, "-R", repo)
	}
	return args
}

func apiRepo(repo string) string { return cmp.Or(repo, "{owner}/{repo}") }
func bodyJSON(body string) string {
	b, _ := json.Marshal(map[string]string{"body": body})
	return string(b)
}
func kindCmd(kind string) string {
	if kind == "pr" {
		return "pr"
	}
	return "issue"
}

func mapSlice[T, U any](in []T, fn func(T) U) []U {
	out := make([]U, len(in))
	for i, x := range in {
		out[i] = fn(x)
	}
	return out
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

func unmarshalStringOrKey(b []byte, dst *string, ignoreObjErr bool, keys ...string) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*dst = s
		return nil
	}
	var o map[string]any
	if err := json.Unmarshal(b, &o); err != nil {
		if ignoreObjErr {
			return nil
		}
		return err
	}
	for _, k := range keys {
		if v, ok := o[k].(string); ok && v != "" {
			*dst = v
			return nil
		}
	}
	return nil
}

type (
	label string
	ref   string
	user  string
)

func (l *label) UnmarshalJSON(b []byte) error {
	return unmarshalStringOrKey(b, (*string)(l), false, "name")
}
func (r *ref) UnmarshalJSON(b []byte) error {
	return unmarshalStringOrKey(b, (*string)(r), false, "ref", "name", "branch", "label")
}
func (u *user) UnmarshalJSON(b []byte) error {
	return unmarshalStringOrKey(b, (*string)(u), true, "login", "username", "name")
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

func labels(ls []label) []string { return mapSlice(ls, func(l label) string { return string(l) }) }

// ---- detection & factory ----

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
	case giteaHostKnown(host) || strings.Contains(host, "gitea") || strings.Contains(host, "forgejo"):
		return "gitea"
	}
	return "none"
}

func remoteHost(remote string) string {
	if u, err := url.Parse(remote); err == nil && u.Host != "" {
		return u.Hostname()
	}
	if _, after, ok := strings.Cut(remote, "@"); ok {
		remote = after
	}
	host, _, _ := strings.Cut(remote, ":")
	return host
}

func giteaHostKnown(host string) bool {
	if _, err := exec.LookPath("gt"); err != nil {
		return false
	}
	out, err := exec.Command("gt", "auth", "status").CombinedOutput()
	return (err == nil || len(out) > 0) && strings.Contains(string(out), host)
}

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

func LookPathFor(t Tracker) error {
	bins := map[string]string{"github": "gh", "gitea": "gt", "gitlab": "glab"}
	if bin := bins[t.Name()]; bin != "" {
		if _, err := exec.LookPath(bin); err != nil {
			return fmt.Errorf("tracker %s needs %q on PATH", t.Name(), bin)
		}
	}
	return nil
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
func (None) GetPR(context.Context, int) (PR, error) { return PR{}, fmt.Errorf("no tracker") }
func (None) CloseIssue(context.Context, string, string) error {
	return nil
}

// ---- shared claim parsing & ownership ----

type Claim struct {
	Instance   string    `json:"instance"`
	Host       string    `json:"host"`
	Team       string    `json:"team"`
	Agent      string    `json:"agent"`
	Role       string    `json:"role"`
	Session    string    `json:"session"`
	CLI        string    `json:"cli,omitempty"`
	Model      string    `json:"model,omitempty"`
	Effort     string    `json:"effort,omitempty"`
	State      string    `json:"state"`
	Note       string    `json:"note,omitempty"`
	Supersedes string    `json:"supersedes,omitempty"`
	Beat       string    `json:"beat,omitempty"`
	Status     string    `json:"status,omitempty"`
	CommentID  int64     `json:"-"`
	Login      string    `json:"-"`
	At         time.Time `json:"-"`
	BeatAt     time.Time `json:"-"`
}

var claimRe = regexp.MustCompile(`<!--\s*sup-claim\s+(\{.*?\})\s*-->`)

func FormatClaim(c Claim) string {
	b, _ := json.Marshal(c)
	var h string
	if c.State == "released" {
		h = "Released by the supervisor."
		if c.Session != "" {
			h = fmt.Sprintf("Released by the supervisor (session `%s`).", c.Session)
		}
	} else {
		h = fmt.Sprintf("Claimed by a supervisor %s agent\n\n- session: `%s`", c.Role, c.Session)
		if c.CLI != "" {
			h += fmt.Sprintf("\n- agent: `%s`", c.CLI)
		}
		h += fmt.Sprintf("\n- model: `%s`", cmp.Or(c.Model, "default"))
		if c.Effort != "" {
			h += fmt.Sprintf("\n- thinking: `%s`", c.Effort)
		}
		if c.Beat != "" {
			h += fmt.Sprintf("\n- heartbeat: %s (%s)", c.Beat, c.Status)
		}
		if c.Supersedes != "" {
			h += "\n\nTakes over the previous claim."
		}
	}
	if c.Note != "" {
		h += "\n\n" + c.Note
	}
	return h + "\n\n<!-- sup-claim " + string(b) + " -->"
}

// ReplaceClaim puts next in the place of claim c in a comment's body and keeps
// what people wrote below it. It refuses a body that does not start with c as
// FormatClaim wrote it: a quote of the claim, or one edited by hand.
func ReplaceClaim(body string, c, next Claim) (string, bool) {
	rest, ok := strings.CutPrefix(strings.ReplaceAll(body, "\r\n", "\n"), FormatClaim(c))
	if !ok {
		return "", false
	}
	return FormatClaim(next) + rest, true
}

func ParseClaims(cs []Comment) []Claim {
	var out []Claim
	for _, cm := range cs {
		m := claimRe.FindStringSubmatch(cm.Body)
		var c Claim
		if m == nil || json.Unmarshal([]byte(m[1]), &c) != nil || c.Instance == "" {
			continue
		}
		c.CommentID, c.Login, c.At = cm.ID, cm.Author, cm.Created
		c.BeatAt, _ = time.Parse(time.RFC3339, c.Beat)
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b Claim) int { return cmp.Compare(a.CommentID, b.CommentID) })
	return out
}

func Owner(claims []Claim, roleFilter func(string) bool) (Claim, bool) {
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
		if c.State == "active" && s.latest.State != "active" {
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
		if s.latest.State == "active" && (best == nil || s.start < best.start) {
			best = s
		}
	}
	if best == nil {
		return Claim{}, false
	}
	return best.latest, true
}

func TrustClaims(claims []Claim, selfInstance, selfLogin string, trusted func(string) bool) []Claim {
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

func WorkerRole(role string) bool { return role != "reviewer" }

type ghComment struct {
	ID        int64     `json:"id"`
	Body      string    `json:"body"`
	User      user      `json:"user"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func toComments(raw []ghComment) []Comment {
	return mapSlice(raw, func(c ghComment) Comment {
		return Comment{c.ID, string(c.User), c.Body, c.CreatedAt, c.UpdatedAt}
	})
}

func unknownField(err error, field string) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "unknown json field") && strings.Contains(err.Error(), `"`+field+`"`)
}

func depsField(err error, cli, field string) error {
	if unknownField(err, field) {
		return fmt.Errorf("%w (%s has no %q field: upgrade %s): %v", ErrDepsUnsupported, cli, field, cli, err)
	}
	return err
}

func sameRepo(a, b string) bool { return a == "" || strings.EqualFold(a, b) }

func repoOfURL(u string) string {
	parts := strings.Split(strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://"), "/")
	if len(parts) < 3 {
		return ""
	}
	return parts[1] + "/" + parts[2]
}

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
	return Issue{strconv.Itoa(i.Number), i.Title, i.URL, strings.ToLower(i.State), labels(i.Labels), string(i.Author), users(i.Assignees), i.UpdatedAt, i.Milestone.title(), ""}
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
	return PR{p.Number, p.Title, p.URL, strings.ToLower(p.State), p.HeadRefName, p.HeadRefOid, p.CrossRepo, string(p.Author), p.BaseRefName, p.Body, p.IsDraft}
}

const (
	ghIssueFields = "number,title,url,state,labels,author,assignees,updatedAt,milestone"
	ghPRFields    = "number,title,url,state,headRefName,headRefOid,baseRefName,body,isDraft,isCrossRepository,author"
)

func (g *GitHub) OpenIssues(ctx context.Context) (int, error) {
	var raw []ghIssue
	err := g.r.json(ctx, &raw, withRepo(g.repo, "issue", "list", "--state", "open", "--limit", "1", "--json", "number")...)
	return len(raw), err
}
func (g *GitHub) OpenInMilestone(ctx context.Context, title string) (int, error) {
	var raw []ghIssue
	err := g.r.json(ctx, &raw, withRepo(g.repo, "issue", "list", "--state", "open", "--milestone", title, "--limit", "1", "--json", "number")...)
	return len(raw), err
}
func (g *GitHub) ListOpenIssues(ctx context.Context) ([]Issue, error) {
	var raw []ghIssue
	if err := g.r.json(ctx, &raw, withRepo(g.repo, "issue", "list", "--state", "open", "--limit", "500", "--json", ghIssueFields)...); err != nil {
		return nil, err
	}
	return mapSlice(raw, ghIssue.issue), nil
}
func (g *GitHub) ListOpenPRs(ctx context.Context) ([]PR, error) {
	var raw []ghPR
	if err := g.r.json(ctx, &raw, withRepo(g.repo, "pr", "list", "--state", "open", "--limit", "300", "--json", ghPRFields)...); err != nil {
		return nil, err
	}
	return mapSlice(raw, ghPR.pr), nil
}
func (g *GitHub) GetIssue(ctx context.Context, key string) (Issue, error) {
	var raw ghIssue
	err := g.r.json(ctx, &raw, withRepo(g.repo, "issue", "view", key, "--json", ghIssueFields)...)
	return raw.issue(), err
}
func (g *GitHub) GetPR(ctx context.Context, n int) (PR, error) {
	var raw ghPR
	err := g.r.json(ctx, &raw, withRepo(g.repo, "pr", "view", strconv.Itoa(n), "--json", ghPRFields)...)
	return raw.pr(), err
}
func (g *GitHub) CloseIssue(ctx context.Context, key, comment string) error {
	if _, err := g.r.run(ctx, withRepo(g.repo, "issue", "close", key)...); err != nil {
		return err
	}
	if comment != "" {
		_ = g.Comment(ctx, "issue", key, comment)
	}
	return nil
}
func (g *GitHub) Whoami(ctx context.Context) (string, error) {
	out, err := g.r.run(ctx, "api", "user", "--jq", ".login")
	return strings.TrimSpace(string(out)), err
}
func (g *GitHub) Assign(ctx context.Context, kind, key string) error {
	_, err := g.r.run(ctx, withRepo(g.repo, kindCmd(kind), "edit", key, "--add-assignee", "@me")...)
	return err
}
func (g *GitHub) Comment(ctx context.Context, kind, key, body string) error {
	_, err := g.r.runIn(ctx, body, withRepo(g.repo, kindCmd(kind), "comment", key, "--body-file", "-")...)
	return err
}
func (g *GitHub) EditComment(ctx context.Context, kind, key string, id int64, body string) error {
	_, err := g.r.runIn(ctx, bodyJSON(body), "api", "-X", "PATCH", fmt.Sprintf("repos/%s/issues/comments/%d", apiRepo(g.repo), id), "--input", "-")
	return err
}
func (g *GitHub) Comments(ctx context.Context, kind, key string) ([]Comment, error) {
	repo := apiRepo(g.repo)
	var pages [][]ghComment
	err := g.r.json(ctx, &pages, "api", "--paginate", "--slurp", "repos/"+repo+"/issues/"+key+"/comments")
	var raw []ghComment
	for _, p := range pages {
		raw = append(raw, p...)
	}
	if err != nil {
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
func (g *GitHub) ReviewComments(ctx context.Context, pr int) ([]ReviewComment, error) {
	var pages [][]struct {
		ID           int64  `json:"id"`
		Path         string `json:"path"`
		Line         *int   `json:"line"`
		OriginalLine *int   `json:"original_line"`
		InReplyTo    int64  `json:"in_reply_to_id"`
		Side         string `json:"side"`
		User         user   `json:"user"`
		Body         string `json:"body"`
	}
	b, err := g.r.run(ctx, "api", fmt.Sprintf("repos/%s/pulls/%d/comments", apiRepo(g.repo), pr), "--paginate", "--slurp")
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &pages); err != nil {
		return nil, fmt.Errorf("pull comments: %w", err)
	}
	var out []ReviewComment
	for _, p := range pages {
		for _, c := range p {
			line := 0
			if c.Line != nil {
				line = *c.Line
			} else if c.OriginalLine != nil {
				line = *c.OriginalLine
			}
			out = append(out, ReviewComment{c.ID, c.Path, line, string(c.User), c.Body, cmp.Or(c.InReplyTo, c.ID), c.Side == "LEFT"})
		}
	}
	return out, nil
}
func (g *GitHub) BlockedBy(ctx context.Context, key string) ([]Dep, error) {
	var x struct {
		URL       string `json:"url"`
		BlockedBy struct {
			Nodes []struct {
				Number     int    `json:"number"`
				State      string `json:"state"`
				Repository struct {
					NameWithOwner string `json:"nameWithOwner"`
				} `json:"repository"`
			} `json:"nodes"`
		} `json:"blockedBy"`
	}
	if err := g.r.json(ctx, &x, withRepo(g.repo, "issue", "view", key, "--json", "url,blockedBy")...); err != nil {
		return nil, depsField(err, "gh", "blockedBy")
	}
	self := repoOfURL(x.URL)
	return mapSlice(x.BlockedBy.Nodes, func(b struct {
		Number     int    `json:"number"`
		State      string `json:"state"`
		Repository struct {
			NameWithOwner string `json:"nameWithOwner"`
		} `json:"repository"`
	}) Dep {
		n := strconv.Itoa(b.Number)
		d := Dep{"#" + n, n, strings.ToLower(b.State)}
		if !sameRepo(b.Repository.NameWithOwner, self) {
			d.Ref, d.Key = b.Repository.NameWithOwner+"#"+n, ""
		}
		return d
	}), nil
}

// ---- Gitea (gt) ----

type Gitea struct {
	r        runner
	repo     string
	mu       sync.Mutex
	fullName string
	noRef    time.Time
}

func (g *Gitea) Name() string     { return "gitea" }
func (g *Gitea) IssueCmd() string { return "gt issue" }
func (g *Gitea) PRCmd() string    { return "gt pr" }

func (g *Gitea) noRefNow() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.noRef.IsZero() && time.Since(g.noRef) < refRetry
}
func (g *Gitea) RefsKnown() bool { return !g.noRefNow() }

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

func (x gtIssue) issue() Issue {
	return Issue{strconv.Itoa(x.Number), x.Title, x.URL, strings.ToLower(x.State), labels(x.Labels), string(x.Author), users(x.Assignees), x.UpdatedAt, x.Milestone.title(), x.Ref}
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
	return PR{p.Number, p.Title, p.URL, st, string(p.Head), p.SHA, p.Repo != "" && !strings.EqualFold(string(p.Repo), self), string(p.Author), string(p.Base), p.Body, p.Draft}
}

const gtPRFields = "number,title,url,state,merged,head,head_sha,head_repo,base,body,draft,author"

func (g *Gitea) OpenIssues(ctx context.Context) (int, error) {
	var raw []gtIssue
	err := g.r.json(ctx, &raw, withRepo(g.repo, "issue", "list", "--state", "open", "--kind", "issues", "--limit", "1", "--json", "number")...)
	return len(raw), err
}
func (g *Gitea) OpenInMilestone(ctx context.Context, title string) (int, error) {
	var raw []gtIssue
	err := g.r.json(ctx, &raw, withRepo(g.repo, "issue", "list", "--state", "open", "--kind", "issues", "--milestone", title, "--limit", "1", "--json", "number")...)
	return len(raw), err
}
func (g *Gitea) ListOpenIssues(ctx context.Context) ([]Issue, error) {
	var raw []gtIssue
	if err := g.issueJSON(ctx, &raw, "number,title,url,state,labels,kind,author,assignees,updated_at,milestone", withRepo(g.repo, "issue", "list", "--state", "open", "--kind", "issues", "--limit", "500")...); err != nil {
		return nil, err
	}
	var out []Issue
	for _, x := range raw {
		if x.Kind == "" || x.Kind == "issue" {
			out = append(out, x.issue())
		}
	}
	return out, nil
}
func (g *Gitea) ListOpenPRs(ctx context.Context) ([]PR, error) {
	self, err := g.self(ctx)
	if err != nil {
		return nil, err
	}
	var raw []gtPR
	if err := g.r.json(ctx, &raw, withRepo(g.repo, "pr", "list", "--state", "open", "--limit", "300", "--json", gtPRFields)...); err != nil {
		return nil, err
	}
	return mapSlice(raw, func(x gtPR) PR { return x.pr(self) }), nil
}
func (g *Gitea) GetIssue(ctx context.Context, key string) (Issue, error) {
	var x gtIssue
	err := g.issueJSON(ctx, &x, "number,title,url,state,labels,author,assignees,updated_at,milestone", withRepo(g.repo, "issue", "view", key)...)
	return x.issue(), err
}
func (g *Gitea) GetPR(ctx context.Context, n int) (PR, error) {
	self, err := g.self(ctx)
	if err != nil {
		return PR{}, err
	}
	var x gtPR
	err = g.r.json(ctx, &x, withRepo(g.repo, "pr", "view", strconv.Itoa(n), "--json", gtPRFields)...)
	return x.pr(self), err
}
func (g *Gitea) CloseIssue(ctx context.Context, key, comment string) error {
	if _, err := g.r.run(ctx, withRepo(g.repo, "issue", "close", key)...); err != nil {
		return err
	}
	if comment != "" {
		_ = g.Comment(ctx, "issue", key, comment)
	}
	return nil
}
func (g *Gitea) Whoami(ctx context.Context) (string, error) {
	var u struct {
		Login string `json:"login"`
	}
	err := g.r.json(ctx, &u, "api", "user")
	return u.Login, err
}
func (g *Gitea) Assign(ctx context.Context, kind, key string) error {
	_, err := g.r.run(ctx, withRepo(g.repo, kindCmd(kind), "edit", key, "--add-assignee", "@me")...)
	return err
}
func (g *Gitea) Comment(ctx context.Context, kind, key, body string) error {
	_, err := g.r.runIn(ctx, body, withRepo(g.repo, kindCmd(kind), "comment", key, "--body-file", "-")...)
	return err
}
func (g *Gitea) EditComment(ctx context.Context, kind, key string, id int64, body string) error {
	_, err := g.r.runIn(ctx, bodyJSON(body), withRepo(g.repo, "api", "-X", "PATCH", fmt.Sprintf("repos/%s/issues/comments/%d", apiRepo(g.repo), id), "--input", "-")...)
	return err
}
func (g *Gitea) Comments(ctx context.Context, kind, key string) ([]Comment, error) {
	repo := apiRepo(g.repo)
	var all []Comment
	seen := map[int64]bool{}
	for page := 1; ; page++ {
		if page > maxCommentPages {
			return nil, fmt.Errorf("issue %s: %w (more than %d pages)", key, ErrTruncated, maxCommentPages)
		}
		var raw []ghComment
		if err := g.r.json(ctx, &raw, withRepo(g.repo, "api", fmt.Sprintf("repos/%s/issues/%s/comments?limit=50&page=%d", repo, key, page))...); err != nil {
			return nil, err
		}
		added := 0
		for _, c := range toComments(raw) {
			if !seen[c.ID] {
				seen[c.ID], all, added = true, append(all, c), added+1
			}
		}
		if added == 0 {
			return all, nil
		}
	}
}
func (g *Gitea) ReviewComments(ctx context.Context, pr int) ([]ReviewComment, error) {
	var raw []struct {
		ID      int64  `json:"id"`
		Path    string `json:"path"`
		Line    int    `json:"line"`
		OldLine int    `json:"old_line"`
		Author  user   `json:"author"`
		Body    string `json:"body"`
	}
	if err := g.r.json(ctx, &raw, withRepo(g.repo, "pr", "review", "comments", strconv.Itoa(pr), "--json", "id,path,line,old_line,author,body", "--limit", "1000")...); err != nil {
		return nil, err
	}
	return mapSlice(raw, func(c struct {
		ID      int64  `json:"id"`
		Path    string `json:"path"`
		Line    int    `json:"line"`
		OldLine int    `json:"old_line"`
		Author  user   `json:"author"`
		Body    string `json:"body"`
	}) ReviewComment {
		return ReviewComment{c.ID, c.Path, c.Line, string(c.Author), c.Body, 0, c.Line == 0 && c.OldLine > 0}
	}), nil
}
func (g *Gitea) BlockedBy(ctx context.Context, key string) ([]Dep, error) {
	self, err := g.self(ctx)
	if err != nil {
		return nil, err
	}
	var x struct {
		BlockedBy []struct {
			Number     int    `json:"number"`
			Repository string `json:"repository"`
		} `json:"blocked_by"`
	}
	if err := g.r.json(ctx, &x, withRepo(g.repo, "issue", "view", key, "--json", "number,blocked_by")...); err != nil {
		return nil, depsField(err, "gt", "blocked_by")
	}
	var out []Dep
	for _, b := range x.BlockedBy {
		n := strconv.Itoa(b.Number)
		if sameRepo(b.Repository, self) {
			out = append(out, Dep{Ref: "#" + n, Key: n})
			continue
		}
		d := Dep{Ref: b.Repository + "#" + n}
		var st struct {
			State string `json:"state"`
		}
		if err := g.r.json(ctx, &st, "issue", "view", d.Ref, "--json", "state"); err != nil {
			return nil, fmt.Errorf("dependency %s: %w", d.Ref, err)
		}
		d.State = strings.ToLower(st.State)
		out = append(out, d)
	}
	return out, nil
}
func (g *Gitea) Attachments(ctx context.Context, kind, key string) ([]Attachment, error) {
	if kind != "issue" && kind != "pr" {
		return nil, fmt.Errorf("attachments of a %q", kind)
	}
	out, err := g.r.run(ctx, withRepo(g.repo, kind, "attachment", "list", key, "--json", "name,size", "--limit", "1000")...)
	if err != nil {
		return nil, err // (the caller names the item)
	}
	var as []Attachment
	if err := json.Unmarshal(out, &as); err != nil {
		return nil, fmt.Errorf("%s %s attachments: %w", kind, key, err)
	}
	return as, nil
}

// ---- GitLab (glab) ----

type GitLab struct {
	r    runner
	repo string
}

func (g *GitLab) Name() string     { return "gitlab" }
func (g *GitLab) IssueCmd() string { return "glab issue" }
func (g *GitLab) PRCmd() string    { return "glab mr" }

func glState(s string) string {
	if st := strings.ToLower(s); st == "opened" {
		return "open"
	} else {
		return st
	}
}
func glCmd(kind string) string {
	if kind == "pr" {
		return "mr"
	}
	return "issue"
}
func glPath(kind string) string {
	if kind == "pr" {
		return "merge_requests"
	}
	return "issues"
}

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

func (x glIssue) issue() Issue {
	return Issue{strconv.Itoa(x.IID), x.Title, x.WebURL, glState(x.State), x.Labels, string(x.Author), users(x.Assignees), x.UpdatedAt, x.Milestone.title(), ""}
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
	return PR{x.IID, x.Title, x.WebURL, glState(x.State), x.SourceBranch, x.SHA, x.SourceProj != 0 && x.SourceProj != x.TargetProj, string(x.Author), x.TargetBranch, x.Description, x.Draft}
}

func (g *GitLab) OpenIssues(ctx context.Context) (int, error) {
	var raw []glIssue
	err := g.r.json(ctx, &raw, withRepo(g.repo, "issue", "list", "--per-page", "1", "--output", "json")...)
	return len(raw), err
}
func (g *GitLab) OpenInMilestone(ctx context.Context, title string) (int, error) {
	var raw []glIssue
	err := g.r.json(ctx, &raw, withRepo(g.repo, "issue", "list", "--milestone", title, "--per-page", "1", "--output", "json")...)
	return len(raw), err
}
func (g *GitLab) ListOpenIssues(ctx context.Context) ([]Issue, error) {
	var raw []glIssue
	if err := g.r.json(ctx, &raw, withRepo(g.repo, "issue", "list", "--per-page", "100", "--output", "json")...); err != nil {
		return nil, err
	}
	return mapSlice(raw, glIssue.issue), nil
}
func (g *GitLab) ListOpenPRs(ctx context.Context) ([]PR, error) {
	var raw []glMR
	if err := g.r.json(ctx, &raw, withRepo(g.repo, "mr", "list", "--per-page", "100", "--output", "json")...); err != nil {
		return nil, err
	}
	return mapSlice(raw, glMR.pr), nil
}
func (g *GitLab) GetIssue(ctx context.Context, key string) (Issue, error) {
	var x glIssue
	err := g.r.json(ctx, &x, withRepo(g.repo, "issue", "view", key, "--output", "json")...)
	return x.issue(), err
}
func (g *GitLab) GetPR(ctx context.Context, n int) (PR, error) {
	var x glMR
	err := g.r.json(ctx, &x, withRepo(g.repo, "mr", "view", strconv.Itoa(n), "--output", "json")...)
	return x.pr(), err
}
func (g *GitLab) CloseIssue(ctx context.Context, key, comment string) error {
	if _, err := g.r.run(ctx, withRepo(g.repo, "issue", "close", key)...); err != nil {
		return err
	}
	if comment != "" {
		_ = g.Comment(ctx, "issue", key, comment)
	}
	return nil
}
func (g *GitLab) Whoami(ctx context.Context) (string, error) {
	var u struct {
		Username string `json:"username"`
	}
	err := g.r.json(ctx, &u, "api", "user")
	return u.Username, err
}
func (g *GitLab) Assign(ctx context.Context, kind, key string) error {
	_, err := g.r.run(ctx, withRepo(g.repo, glCmd(kind), "update", key, "--assignee", "+@me")...)
	return err
}
func (g *GitLab) Comment(ctx context.Context, kind, key, body string) error {
	_, err := g.r.run(ctx, withRepo(g.repo, glCmd(kind), "note", key, "-m", body)...)
	return err
}
func (g *GitLab) EditComment(ctx context.Context, kind, key string, id int64, body string) error {
	_, err := g.r.run(ctx, "api", "-X", "PUT", fmt.Sprintf("projects/:id/%s/%s/notes/%d", glPath(kind), key, id), "-f", "body="+body)
	return err
}
func (g *GitLab) Comments(ctx context.Context, kind, key string) ([]Comment, error) {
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
		if err := g.r.json(ctx, &raw, "api", fmt.Sprintf("projects/:id/%s/%s/notes?per_page=100&sort=asc&page=%d", glPath(kind), key, page)); err != nil {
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

// ---- per-tracker command help rendered into role prompts ----

type InlineHelp struct{ Post, List, Reply string }

func CodeHost(name string) string {
	if i := strings.LastIndex(name, "+"); i >= 0 {
		return name[i+1:]
	}
	return name
}
func IssueHost(name string) string {
	if h, _, ok := strings.Cut(name, "+"); ok {
		return h
	}
	return name
}
func IssueBranches(trackerName string) bool { return IssueHost(trackerName) == "gitea" }
func IssueRef(trackerName string) string {
	if IssueHost(trackerName) == "jira" {
		return "PROJ-123"
	}
	return "#<number>"
}
func refFlag(trackerName, branch string) string {
	if branch != "" && IssueBranches(trackerName) {
		return " --ref " + branch
	}
	return ""
}

var (
	inlineTable = map[string]InlineHelp{
		"gitea": {
			Post: "Write the findings to a JSON file, e.g. `/tmp/<you>-review.json`, as " +
				"`[{\"path\":\"src/x.go\",\"new_position\":42,\"body\":\"…\"}]`. `new_position` is the line number in the new file. " +
				"Use `old_position` for a deleted line. Then run `gt pr review <PR> --comment -b \"<summary>\" --comments-file /tmp/<you>-review.json --yes`. " +
				"Use `--request-changes` instead of `--comment` if Gitea allows it, since it rejects that on your own account's PRs.",
			List:  "`gt pr review comments <PR> --json id,path,line,body,author --limit 200`",
			Reply: "`gt pr review reply <PR> <comment-id> -F <file>` (or `-b \"…\"`). After replying, mark the thread resolved with `gt pr review resolve <PR> <comment-id>`.",
		},
		"github": {
			Post: "Write a JSON body, e.g. `/tmp/<you>-review.json`: " +
				"`{\"event\":\"COMMENT\",\"body\":\"<summary>\",\"comments\":[{\"path\":\"src/x.go\",\"line\":42,\"side\":\"RIGHT\",\"body\":\"…\"}]}`. " +
				"Then run `gh api repos/{owner}/{repo}/pulls/<PR>/reviews --input /tmp/<you>-review.json`. " +
				"Use `REQUEST_CHANGES` if GitHub allows it, since it rejects that on your own account's PRs.",
			List:  "`gh api repos/{owner}/{repo}/pulls/<PR>/comments --paginate --jq '.[] | {id, path, line, body, in_reply_to_id}'`",
			Reply: "`gh api repos/{owner}/{repo}/pulls/<PR>/comments/<comment-id>/replies -F body=@<file>` (or `-f body='…'`).",
		},
		"gitlab": {
			Post:  "Create one diff discussion per finding with `glab api --method POST projects/:id/merge_requests/<MR>/discussions`, passing `body` plus `position[position_type]=text`, `position[new_path]`, `position[new_line]`, and the MR's `position[base_sha]`/`position[start_sha]`/`position[head_sha]` from `glab api projects/:id/merge_requests/<MR>/versions`. (untested)",
			List:  "`glab api projects/:id/merge_requests/<MR>/discussions`",
			Reply: "`glab api --method POST projects/:id/merge_requests/<MR>/discussions/<discussion-id>/notes -f body='…'`, then resolve with `--method PUT …/discussions/<id> -f resolved=true`. (untested)",
		},
	}
	mergeTable = map[string]string{
		"gitea":  "`gt pr merge <PR> --match-head-commit <reviewed-sha> --method squash --delete-branch --yes` (drop `--method squash` if the repo does not allow it)",
		"github": "`gh pr merge <PR> --match-head-commit <reviewed-sha> --squash --delete-branch` (use `--merge` or `--rebase` if the repo does not allow squash)",
		"gitlab": "`glab mr merge <PR> --sha <reviewed-sha> --squash --remove-source-branch --yes` (untested)",
	}
	depsTable = map[string]string{
		"gitea":  "`--blocked-by <M>` on `gt issue create`, or `gt issue edit <N> --add-blocked-by <M>`",
		"github": "`--blocked-by <M>` on `gh issue create`, or `gh issue edit <N> --add-blocked-by <M>`",
	}
	labelsTable = map[string][2]string{
		"gitea":  {"`--label <name>` on `gt issue create`, or `gt issue edit <N> --add-label <name>`", "`gt label create <name>`"},
		"github": {"`--label <name>` on `gh issue create`, or `gh issue edit <N> --add-label <name>`", "`gh label create <name>`"},
		"gitlab": {"`--label <name>` on `glab issue create`, or `glab issue update <N> --label <name>` (untested)", "`glab label create --name <name>` (untested)"},
		"jira":   {"set the label on the issue with the Jira CLI or REST API (untested)", ""},
		"none":   {"", ""},
	}
)

func Inline(trackerName string) InlineHelp {
	if h, ok := inlineTable[CodeHost(trackerName)]; ok {
		return h
	}
	return InlineHelp{
		"Post one inline comment per finding on the PR diff (file + line) using your tracker's CLI or API.",
		"List the PR's inline review comments with your tracker's CLI or API.",
		"Reply inside each inline comment's thread with your tracker's CLI or API.",
	}
}
func MergeCmd(trackerName string) string {
	return cmp.Or(mergeTable[CodeHost(trackerName)], "merge with your tracker's CLI, making it refuse the merge unless the PR head is still the reviewed commit")
}
func Deps(trackerName string) string { return depsTable[trackerName] }
func Labels(trackerName string) (string, string) {
	if l, ok := labelsTable[IssueHost(trackerName)]; ok {
		return l[0], l[1]
	}
	return "set the label with your tracker's CLI or API", "create the label with your tracker's CLI or API"
}
func NewIssue(trackerName, branch string) string {
	switch IssueHost(trackerName) {
	case "gitea":
		return "`gt issue create --title \"…\" -F <body-file>" + refFlag(trackerName, branch) + "`"
	case "github":
		return "`gh issue create --title \"…\" --body-file <body-file>`"
	case "gitlab":
		return "`glab issue create --title \"…\" --description \"…\"` (untested)"
	case "jira":
		return "create a Jira issue in the project with the Jira CLI or REST API (untested)"
	case "none":
		return "there is no tracker: list each one under `Out of scope:` as `- <title>: <problem>` without a number"
	}
	return "create an issue with your tracker's CLI or API"
}
func Images(trackerName, ref string) string {
	if IssueHost(trackerName) == CodeHost(trackerName) {
		switch trackerName {
		case "gitea":
			return "upload each image with `gt issue attachment upload <N> <file> --json url` (N: the issue's or the PR's number), then show it with `![<caption>](<url>)`, the URL it prints"
		case "github":
			return "`gh` cannot upload images: commit them to the branch `sup-shots/" + ref + "` (not your work branch) in a second worktree in your scratch (`git worktree add \"$SUP_SCRATCH/shots-wt\" sup-shots/" + ref + "`, with `-b` when the branch is new; if git says the branch is checked out in a worktree that is missing, run `git worktree prune` first), push it, then `git worktree remove \"$SUP_SCRATCH/shots-wt\"` so the next designer can check the branch out (that is not deleting your scratch files). Show each image with `![<caption>](https://github.com/<owner>/<repo>/blob/sup-shots/" + ref + "/<file>?raw=true)` (untested)"
		}
	}
	return "this tracker has no tested way to upload images: list each image's absolute path instead"
}
func QACommands(trackerName, branch string) (string, string, string) {
	switch IssueHost(trackerName) {
	case "gitea":
		return "`gt issue list --state all --kind issues --limit 1000 --json number,title,state,milestone,ref`",
			"`gt issue list --state all --kind issues --milestone \"<title>\" --limit 500 --json number,title,state,ref`",
			"`gt issue create --title \"QA: …\" -F <body-file> --milestone \"<title>\"" + refFlag(trackerName, branch) + "`"
	case "github":
		return "`gh issue list --state all --limit 1000 --json number,title,state,milestone`",
			"`gh issue list --state all --milestone \"<title>\" --limit 500 --json number,title,state`",
			"`gh issue create --title \"QA: …\" --body-file <body-file> --milestone \"<title>\"`"
	case "gitlab":
		return "`glab issue list --all --per-page 100 --output json` (untested; page through all)",
			"`glab issue list --all --milestone \"<title>\" --per-page 100 --output json` (untested)",
			"`glab issue create --title \"QA: …\" --description \"…\" --milestone \"<title>\"` (untested)"
	case "jira":
		return "search the project's issues in every status with the Jira CLI or REST API (untested)",
			"search with JQL `fixVersion = \"<title>\"` in every status (untested)",
			"create a Jira issue with fix version \"<title>\" (untested)"
	case "none":
		return "there is no tracker: work from the repository's docs", "there is no tracker", "there is no tracker: describe each problem in the report"
	}
	return "list all issues with your tracker's CLI or API", "list the milestone's issues with your tracker's CLI or API", "create an issue in the milestone with your tracker's CLI or API"
}
