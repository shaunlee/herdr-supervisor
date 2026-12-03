package tracker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 27 (round 6): acceptance counts every open issue of the Jira project, not
// only what jira_jql lets through. PROJ-1 (the team's, labelled) is closed;
// PROJ-2 (no label) is still open.
func TestJiraWholeScopeIgnoresJQLFilter(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/search/jql"):
			q := r.URL.Query().Get("jql")
			queries = append(queries, q)
			if strings.Contains(q, "labels") { // the team's filter: nothing open
				fmt.Fprint(w, `{"issues":[]}`)
				return
			}
			if strings.Contains(q, `"PROJ"`) && strings.Contains(q, "statusCategory != Done") {
				fmt.Fprint(w, `{"issues":[{"key":"PROJ-2","fields":{"summary":"other","labels":[],"status":{"statusCategory":{"key":"new"}}}}]}`)
				return
			}
			fmt.Fprint(w, `{"issues":[]}`)
		case strings.Contains(r.URL.Path, "/issue/PROJ-1"):
			fmt.Fprint(w, `{"key":"PROJ-1","fields":{"summary":"s","labels":["team"],"status":{"statusCategory":{"key":"done"}}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("JIRA_URL", srv.URL)
	code := &Gitea{r: runner{dir: t.TempDir(), bin: stubCLI(t, `[]`)}}
	ctx := context.Background()
	jql := "project = PROJ AND labels = team AND statusCategory != Done ORDER BY created ASC"

	// only jira_jql: the projects are not guessed, not even from issues seen
	// (another project's open issue may never pass the filter)
	j, err := NewJira(JiraConfig{JQL: jql}, code)
	if err != nil {
		t.Fatal(err)
	}
	if list, err := j.ListOpenIssues(ctx); err != nil || len(list) != 0 {
		t.Fatalf("setup: the team's list should be empty: %v %v", list, err)
	}
	if _, err := j.GetIssue(ctx, "PROJ-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := j.OpenIssues(ctx); err == nil {
		t.Fatal("counted without tracker.jira_project")
	}

	// several projects: all of them
	j, err = NewJira(JiraConfig{Project: "OTHER, PROJ", JQL: jql}, code)
	if err != nil {
		t.Fatal(err)
	}
	queries = nil
	if n, err := j.OpenIssues(ctx); err != nil || n != 1 || !strings.Contains(queries[0], `project in ("OTHER", "PROJ")`) {
		t.Fatalf("multi-project scope: %d %v %q", n, err, queries)
	}

	// jira_project set: that project, whatever the JQL filters
	j, err = NewJira(JiraConfig{Project: "PROJ", JQL: jql}, code)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := j.OpenIssues(ctx); err != nil || n != 1 {
		t.Fatalf("project scope: %d %v", n, err)
	}
	queries = nil
	if _, err := j.OpenInMilestone(ctx, "v1"); err != nil {
		t.Fatal(err)
	}
	if len(queries) != 1 || strings.Contains(queries[0], "labels") || !strings.Contains(queries[0], `fixVersion = "v1"`) {
		t.Fatalf("milestone count narrowed by jira_jql: %q", queries)
	}
}

// Screenshots go where a human sees them on any device; where no way to
// upload is tested, the agent lists paths and does not guess.
func TestImages(t *testing.T) {
	for name, want := range map[string]string{
		"gitea":       "`gt issue attachment upload <N> <file> --json url`",
		"github":      "sup-shots/issue-5",
		"gitlab":      "list each image's absolute path",
		"jira+gitea":  "list each image's absolute path",
		"jira+github": "list each image's absolute path",
		"none":        "list each image's absolute path",
	} {
		if got := Images(name, "issue-5"); !strings.Contains(got, want) {
			t.Errorf("%s: %q lacks %q", name, got, want)
		}
	}
	if !strings.Contains(Images("gitea", "issue-5"), "`![<caption>](<url>)`") {
		t.Error("gitea images not shown inline")
	}
	// the images branch gets a worktree at a set place, freed for the next
	// designer: one left behind keeps the branch checked out
	gh := Images("github", "issue-5")
	for _, want := range []string{"`git worktree add \"$SUP_SCRATCH/shots-wt\" sup-shots/issue-5`", "`git worktree prune`", "then `git worktree remove \"$SUP_SCRATCH/shots-wt\"`"} {
		if !strings.Contains(gh, want) {
			t.Errorf("github images lack %q", want)
		}
	}
}
