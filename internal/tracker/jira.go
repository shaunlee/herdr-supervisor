package tracker

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type JiraConfig struct{ Project, JQL, CodeHost string }

type Jira struct {
	base, email, token, jql string
	projects                []string
	code                    Tracker
	hc                      *http.Client
}

func NewJira(c JiraConfig, code Tracker) (*Jira, error) {
	base := strings.TrimRight(os.Getenv("JIRA_URL"), "/")
	if base == "" {
		return nil, fmt.Errorf("jira: JIRA_URL not set")
	}
	var projects []string
	for _, p := range strings.Split(c.Project, ",") {
		if p = strings.TrimSpace(p); p != "" {
			projects = append(projects, p)
		}
	}
	jql := c.JQL
	if jql == "" {
		if len(projects) == 0 {
			return nil, fmt.Errorf("jira: tracker.jira_project or tracker.jira_jql required")
		}
		jql = projectClause(projects) + " AND statusCategory != Done ORDER BY created ASC"
	}
	return &Jira{base, os.Getenv("JIRA_EMAIL"), os.Getenv("JIRA_API_TOKEN"), jql, projects, code, &http.Client{Timeout: 30 * time.Second}}, nil
}

func (j *Jira) Name() string                                  { return "jira+" + j.code.Name() }
func (j *Jira) IssueCmd() string                              { return "jira issue (or the Jira REST API)" }
func (j *Jira) PRCmd() string                                 { return j.code.PRCmd() }
func (j *Jira) ListOpenPRs(ctx context.Context) ([]PR, error) { return j.code.ListOpenPRs(ctx) }
func (j *Jira) GetPR(ctx context.Context, n int) (PR, error)  { return j.code.GetPR(ctx, n) }

func (j *Jira) ReviewComments(ctx context.Context, pr int) ([]ReviewComment, error) {
	if rc, ok := j.code.(ReviewCommenter); ok {
		return rc.ReviewComments(ctx, pr)
	}
	return nil, ErrNoInline
}

func (j *Jira) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, j.base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	if j.email != "" {
		req.SetBasicAuth(j.email, j.token)
	} else if j.token != "" {
		req.Header.Set("Authorization", "Bearer "+j.token)
	}
	resp, err := j.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("jira %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(b)))
	}
	if out != nil && len(b) > 0 {
		return json.Unmarshal(b, out)
	}
	return nil
}

type jiraUser struct {
	AccountID string `json:"accountId"`
	Name      string `json:"name"`
}

func (u *jiraUser) id() string {
	if u == nil {
		return ""
	}
	return cmp.Or(u.AccountID, u.Name)
}

type jiraIssue struct {
	Key    string `json:"key"`
	Fields struct {
		Summary     string    `json:"summary"`
		Labels      []string  `json:"labels"`
		Reporter    *jiraUser `json:"reporter"`
		Assignee    *jiraUser `json:"assignee"`
		Updated     string    `json:"updated"`
		FixVersions []struct {
			Name string `json:"name"`
		} `json:"fixVersions"`
		Status struct {
			StatusCategory struct {
				Key string `json:"key"`
			} `json:"statusCategory"`
		} `json:"status"`
	} `json:"fields"`
}

const jiraFields = "summary,labels,status,reporter,assignee,updated,fixVersions"

func projectClause(ps []string) string {
	if len(ps) == 1 {
		return "project = " + strconv.Quote(ps[0])
	}
	return "project in (" + strings.Join(mapSlice(ps, strconv.Quote), ", ") + ")"
}

func (j *Jira) wholeScope() (string, error) {
	if len(j.projects) == 0 {
		return "", fmt.Errorf("jira: tracker.jira_project is not set, so the projects whose issues must all be closed are unknown; set it (comma-separated for several)")
	}
	return projectClause(j.projects), nil
}

func (j *Jira) count(ctx context.Context, jql string) (int, error) {
	q := url.Values{"jql": {jql}, "fields": {"summary"}, "maxResults": {"1"}}
	var res struct {
		Issues []jiraIssue `json:"issues"`
	}
	err := j.do(ctx, "GET", "/rest/api/3/search/jql?"+q.Encode(), nil, &res)
	return len(res.Issues), err
}

func (j *Jira) OpenIssues(ctx context.Context) (int, error) {
	scope, err := j.wholeScope()
	if err != nil {
		return 0, err
	}
	return j.count(ctx, scope+" AND statusCategory != Done")
}

func (j *Jira) OpenInMilestone(ctx context.Context, title string) (int, error) {
	scope, err := j.wholeScope()
	if err != nil {
		return 0, err
	}
	return j.count(ctx, fmt.Sprintf("%s AND fixVersion = %s AND statusCategory != Done", scope, strconv.Quote(title)))
}

func (j *Jira) conv(x jiraIssue) Issue {
	st := "open"
	if x.Fields.Status.StatusCategory.Key == "done" {
		st = "closed"
	}
	is := Issue{Key: x.Key, Title: x.Fields.Summary, URL: j.base + "/browse/" + x.Key, State: st, Labels: x.Fields.Labels, Author: x.Fields.Reporter.id()}
	if a := x.Fields.Assignee.id(); a != "" {
		is.Assignees = []string{a}
	}
	is.Updated, _ = time.Parse("2006-01-02T15:04:05.000-0700", x.Fields.Updated)
	if len(x.Fields.FixVersions) > 0 {
		is.Milestone = x.Fields.FixVersions[0].Name
	}
	return is
}

func (j *Jira) ListOpenIssues(ctx context.Context) ([]Issue, error) {
	var out []Issue
	for page, token := 0, ""; page < 20; page++ {
		q := url.Values{"jql": {j.jql}, "fields": {jiraFields}, "maxResults": {"100"}}
		if token != "" {
			q.Set("nextPageToken", token)
		}
		var res struct {
			Issues        []jiraIssue `json:"issues"`
			NextPageToken string      `json:"nextPageToken"`
		}
		if err := j.do(ctx, "GET", "/rest/api/3/search/jql?"+q.Encode(), nil, &res); err != nil {
			return nil, err
		}
		for _, x := range res.Issues {
			out = append(out, j.conv(x))
		}
		if token = res.NextPageToken; token == "" {
			break
		}
	}
	return out, nil
}

func (j *Jira) GetIssue(ctx context.Context, key string) (Issue, error) {
	var x jiraIssue
	err := j.do(ctx, "GET", "/rest/api/2/issue/"+url.PathEscape(key)+"?fields="+jiraFields, nil, &x)
	return j.conv(x), err
}

func (j *Jira) CloseIssue(ctx context.Context, key, comment string) error {
	var tr struct {
		Transitions []struct {
			ID string `json:"id"`
			To struct {
				StatusCategory struct {
					Key string `json:"key"`
				} `json:"statusCategory"`
			} `json:"to"`
		} `json:"transitions"`
	}
	if err := j.do(ctx, "GET", "/rest/api/2/issue/"+url.PathEscape(key)+"/transitions", nil, &tr); err != nil {
		return err
	}
	done := false
	for _, t := range tr.Transitions {
		if t.To.StatusCategory.Key == "done" {
			if err := j.do(ctx, "POST", "/rest/api/2/issue/"+url.PathEscape(key)+"/transitions", map[string]any{"transition": map[string]string{"id": t.ID}}, nil); err != nil {
				return err
			}
			done = true
			break
		}
	}
	if !done {
		return fmt.Errorf("jira %s: no transition to a done status", key)
	}
	if comment != "" {
		_ = j.do(ctx, "POST", "/rest/api/2/issue/"+url.PathEscape(key)+"/comment", map[string]string{"body": comment}, nil)
	}
	return nil
}

func (j *Jira) CodeWhoami(ctx context.Context) (string, error) {
	if c, ok := j.code.(Claimer); ok {
		return c.Whoami(ctx)
	}
	return "", fmt.Errorf("code host %s has no login lookup", j.code.Name())
}
func (j *Jira) Whoami(ctx context.Context) (string, error) {
	var me jiraUser
	err := j.do(ctx, "GET", "/rest/api/2/myself", nil, &me)
	return me.id(), err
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
func (j *Jira) EditComment(ctx context.Context, kind, key string, id int64, body string) error {
	if kind == "pr" {
		if c, ok := j.code.(Claimer); ok {
			return c.EditComment(ctx, kind, key, id, body)
		}
		return nil
	}
	return j.do(ctx, "PUT", fmt.Sprintf("/rest/api/2/issue/%s/comment/%d", key, id), map[string]string{"body": body}, nil)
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
			StartAt, Total int
			Comments       []struct {
				ID, Body, Created string
				Author            jiraUser
			}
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
		if start += len(res.Comments); len(res.Comments) == 0 || start >= res.Total {
			return out, nil
		}
	}
}
