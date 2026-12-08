package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// pagedCLI is a stub CLI that prints page N's JSON for an argument
// containing "page=N" ("[]" when there is no such page).
func pagedCLI(t *testing.T, pages map[int]string) string {
	t.Helper()
	dir := t.TempDir()
	for n, out := range pages {
		os.WriteFile(filepath.Join(dir, fmt.Sprintf("p%d", n)), []byte(out), 0o644)
	}
	sh := `#!/bin/sh
for a in "$@"; do
  case "$a" in *page=*) n=$(echo "$a" | sed -E 's/.*[?&]page=([0-9]+).*/\1/');; esac
done
f="` + dir + `/p$n"
if [ -f "$f" ]; then cat "$f"; else echo '[]'; fi
`
	p := filepath.Join(dir, "cli")
	os.WriteFile(p, []byte(sh), 0o755)
	return p
}

func notes(from, n int) string {
	var xs []string
	for i := from; i < from+n; i++ {
		xs = append(xs, fmt.Sprintf(`{"id":%d,"body":"c%d","author":{"username":"u"},"created_at":"2026-01-01T00:00:00Z"}`, i, i))
	}
	return "[" + strings.Join(xs, ",") + "]"
}

// F33: comment lists are read to the end; a list that cannot be read
// completely is an error, never a silently short answer.
func TestF33CommentsPaged(t *testing.T) {
	gl := &GitLab{r: runner{dir: t.TempDir(), bin: pagedCLI(t, map[int]string{1: notes(1, 100), 2: notes(101, 3)})}}
	cs, err := gl.Comments(context.Background(), "issue", "4")
	if err != nil || len(cs) != 103 || cs[102].ID != 103 {
		t.Fatalf("gitlab: %d comments, %v", len(cs), err)
	}
	full := map[int]string{}
	for i := 1; i <= maxCommentPages+1; i++ {
		full[i] = notes(i*100, 100)
	}
	gl = &GitLab{r: runner{dir: t.TempDir(), bin: pagedCLI(t, full)}}
	if _, err := gl.Comments(context.Background(), "issue", "4"); !errors.Is(err, ErrTruncated) {
		t.Fatalf("endless pages: %v", err)
	}
}

func TestF33F34Jira(t *testing.T) {
	var commentCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/comment"):
			commentCalls++
			var start int
			fmt.Sscan(r.URL.Query().Get("startAt"), &start)
			var cs []map[string]any
			n := 100
			if start != 0 {
				n = 20
			}
			for i := 0; i < n; i++ {
				cs = append(cs, map[string]any{"id": fmt.Sprint(i), "body": "x", "author": map[string]string{"accountId": "acc-1"}})
			}
			json.NewEncoder(w).Encode(map[string]any{"startAt": start, "total": 120, "comments": cs})
		case strings.Contains(r.URL.Path, "/issue/PROJ-7"):
			if !strings.Contains(r.URL.Query().Get("fields"), "assignee") {
				t.Errorf("issue fields not requested: %s", r.URL.RawQuery)
			}
			fmt.Fprint(w, `{"key":"PROJ-7","fields":{"summary":"s","labels":[],"status":{"statusCategory":{"key":"new"}},
				"reporter":{"accountId":"acc-rep"},"assignee":{"accountId":"acc-asg"},"updated":"2026-03-04T05:06:07.000+0000"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("JIRA_URL", srv.URL)
	code := &Gitea{r: runner{dir: t.TempDir(), bin: stubCLI(t, `{"login":"shaun"}`)}}
	j, err := NewJira(JiraConfig{Project: "PROJ"}, code)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := j.Comments(context.Background(), "issue", "PROJ-7")
	if err != nil || len(cs) != 120 || commentCalls != 2 {
		t.Fatalf("jira comments: %d in %d calls, %v", len(cs), commentCalls, err)
	}
	is, err := j.GetIssue(context.Background(), "PROJ-7")
	if err != nil || is.Author != "acc-rep" || len(is.Assignees) != 1 || is.Assignees[0] != "acc-asg" || is.Updated.IsZero() {
		t.Fatalf("jira issue fields: %+v %v", is, err)
	}
	if l, err := j.CodeWhoami(context.Background()); err != nil || l != "shaun" {
		t.Fatalf("code host login: %q %v", l, err)
	}
}

// F34: GitLab issues carry assignees and the update time.
func TestF34GitLabIssueFields(t *testing.T) {
	var x glIssue
	if err := json.Unmarshal([]byte(`{"iid":3,"title":"t","state":"opened","author":{"username":"a"},
		"assignees":[{"username":"bob"}],"updated_at":"2026-03-04T05:06:07Z"}`), &x); err != nil {
		t.Fatal(err)
	}
	is := x.issue()
	if len(is.Assignees) != 1 || is.Assignees[0] != "bob" || is.Updated.IsZero() || is.State != "open" {
		t.Fatalf("%+v", is)
	}
}

// A comment's author is its Jira Cloud accountId only: on Jira Server (name,
// no accountId) claim comments stay authorless, as before.
func TestJiraCommentAuthorIsTheAccountID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"startAt":0,"total":2,"comments":[
			{"id":"1","body":"x","author":{"accountId":"acc-1","name":"cloud"}},
			{"id":"2","body":"y","author":{"name":"server-user"}}]}`)
	}))
	defer srv.Close()
	t.Setenv("JIRA_URL", srv.URL)
	j, err := NewJira(JiraConfig{Project: "PROJ"}, &Gitea{r: runner{dir: t.TempDir(), bin: stubCLI(t, `{}`)}})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := j.Comments(context.Background(), "issue", "PROJ-7")
	if err != nil || len(cs) != 2 {
		t.Fatalf("comments: %+v %v", cs, err)
	}
	if cs[0].Author != "acc-1" || cs[1].Author != "" {
		t.Fatalf("authors %q %q, want acc-1 and none", cs[0].Author, cs[1].Author)
	}
}

// The review how-to shows paths, JSON and flags as code, as agents copy them.
func TestInlineHelpShowsCodeAsCode(t *testing.T) {
	for host, want := range map[string][]string{
		"gitea":  {"`/tmp/<you>-review.json`", "`new_position`", "`--request-changes`"},
		"github": {"`/tmp/<you>-review.json`", "`REQUEST_CHANGES`"},
	} {
		for _, w := range want {
			if !strings.Contains(Inline(host).Post, w) {
				t.Errorf("%s: %s not shown as code", host, w)
			}
		}
	}
}
