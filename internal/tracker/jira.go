package tracker

import (
	"bytes"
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

// JiraConfig: issues come from Jira; PRs from a git code host.
// Credentials come from env: JIRA_URL, JIRA_EMAIL, JIRA_API_TOKEN.
// NOTE: untested against a live Jira instance.
type JiraConfig struct {
	Project  string
	JQL      string
	CodeHost string
}

type Jira struct {
	base, email, token, jql string
	projects                []string // tracker.jira_project (comma-separated keys); none with only jira_jql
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
	return &Jira{base: base, email: os.Getenv("JIRA_EMAIL"), token: os.Getenv("JIRA_API_TOKEN"), jql: jql, projects: projects, code: code,
		hc: &http.Client{Timeout: 30 * time.Second}}, nil
}

func (j *Jira) Name() string     { return "jira+" + j.code.Name() }
func (j *Jira) IssueCmd() string { return "jira issue (or the Jira REST API)" }
func (j *Jira) PRCmd() string    { return j.code.PRCmd() }

func (j *Jira) do(ctx context.Context, method, path string, body any, out any) error {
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
	Name      string `json:"name"` // Jira Server / Data Center
}

func (u *jiraUser) id() string {
	if u == nil {
		return ""
	}
	if u.AccountID != "" {
		return u.AccountID
	}
	return u.Name
}

type jiraIssue struct {
	Key    string `json:"key"`
	Fields struct {
		Summary  string    `json:"summary"`
		Labels   []string  `json:"labels"`
		Reporter *jiraUser `json:"reporter"`
		Assignee *jiraUser `json:"assignee"`
		Updated  string    `json:"updated"`
		// fix versions are Jira's milestones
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

// jiraFields are the issue fields dispatch needs (author and assignee
// filters, claim staleness by update time).
const jiraFields = "summary,labels,status,reporter,assignee,updated,fixVersions"

func projectClause(ps []string) string {
	if len(ps) == 1 {
		return "project = " + strconv.Quote(ps[0])
	}
	q := make([]string, len(ps))
	for i, p := range ps {
		q[i] = strconv.Quote(p)
	}
	return "project in (" + strings.Join(q, ", ") + ")"
}

// wholeScope is JQL for every issue of the team's project(s), whatever
// jira_jql filters (labels, components, assignees...): what acceptance
// counts. Only tracker.jira_project says which projects those are; jira_jql
// alone is not guessed from (an open issue it never returned would be missed).
func (j *Jira) wholeScope() (string, error) {
	if len(j.projects) == 0 {
		return "", fmt.Errorf("jira: tracker.jira_project is not set, so the projects whose issues must all be closed are unknown; set it (comma-separated for several)")
	}
	return projectClause(j.projects), nil
}

// OpenIssues counts the open issues of the whole project (see wholeScope).
func (j *Jira) OpenIssues(ctx context.Context) (int, error) {
	scope, err := j.wholeScope()
	if err != nil {
		return 0, err
	}
	return j.count(ctx, scope+" AND statusCategory != Done")
}

func (j *Jira) count(ctx context.Context, jql string) (int, error) {
	q := url.Values{"jql": {jql}, "fields": {"summary"}, "maxResults": {"1"}}
	var res struct {
		Issues []jiraIssue `json:"issues"`
	}
	if err := j.do(ctx, "GET", "/rest/api/3/search/jql?"+q.Encode(), nil, &res); err != nil {
		return 0, err
	}
	return len(res.Issues), nil
}

func (j *Jira) conv(x jiraIssue) Issue {
	st := "open"
	if x.Fields.Status.StatusCategory.Key == "done" {
		st = "closed"
	}
	is := Issue{Key: x.Key, Title: x.Fields.Summary, URL: j.base + "/browse/" + x.Key, State: st, Labels: x.Fields.Labels,
		Author: x.Fields.Reporter.id()}
	if a := x.Fields.Assignee.id(); a != "" {
		is.Assignees = []string{a}
	}
	is.Updated, _ = time.Parse("2006-01-02T15:04:05.000-0700", x.Fields.Updated)
	if len(x.Fields.FixVersions) > 0 {
		is.Milestone = x.Fields.FixVersions[0].Name
	}
	return is
}

// OpenInMilestone counts the open issues with this fix version in the whole
// project (see wholeScope): jira_jql's filters do not narrow acceptance.
func (j *Jira) OpenInMilestone(ctx context.Context, title string) (int, error) {
	scope, err := j.wholeScope()
	if err != nil {
		return 0, err
	}
	return j.count(ctx, fmt.Sprintf("%s AND fixVersion = %s AND statusCategory != Done", scope, strconv.Quote(title)))
}

func (j *Jira) ListOpenIssues(ctx context.Context) ([]Issue, error) {
	var out []Issue
	token := ""
	for page := 0; page < 20; page++ {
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
		if res.NextPageToken == "" {
			break
		}
		token = res.NextPageToken
	}
	return out, nil
}

func (j *Jira) GetIssue(ctx context.Context, key string) (Issue, error) {
	var x jiraIssue
	err := j.do(ctx, "GET", "/rest/api/2/issue/"+url.PathEscape(key)+"?fields="+jiraFields, nil, &x)
	return j.conv(x), err
}

func (j *Jira) CloseIssue(ctx context.Context, key, comment string) error {
	if err := j.transitionDone(ctx, key); err != nil {
		return err
	}
	// only once it is done: a transition that keeps failing is retried, and
	// must not leave one more comment each time
	if comment != "" {
		_ = j.do(ctx, "POST", "/rest/api/2/issue/"+url.PathEscape(key)+"/comment", map[string]string{"body": comment}, nil)
	}
	return nil
}

// transitionDone moves issue key to a status of the "done" category.
func (j *Jira) transitionDone(ctx context.Context, key string) error {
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
	for _, t := range tr.Transitions {
		if t.To.StatusCategory.Key == "done" {
			return j.do(ctx, "POST", "/rest/api/2/issue/"+url.PathEscape(key)+"/transitions",
				map[string]any{"transition": map[string]string{"id": t.ID}}, nil)
		}
	}
	return fmt.Errorf("jira %s: no transition to a done status", key)
}

func (j *Jira) ListOpenPRs(ctx context.Context) ([]PR, error) { return j.code.ListOpenPRs(ctx) }
func (j *Jira) GetPR(ctx context.Context, n int) (PR, error)  { return j.code.GetPR(ctx, n) }
