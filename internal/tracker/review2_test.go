package tracker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// A failing close leaves no comment, however often it is retried; the
// comment follows the close that works.
func TestJiraCloseCommentsOnlyOnceClosed(t *testing.T) {
	var mu sync.Mutex
	comments, done := 0, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/comment"):
			comments++
			fmt.Fprint(w, `{}`)
		case strings.HasSuffix(r.URL.Path, "/transitions") && r.Method == "GET":
			if done {
				fmt.Fprint(w, `{"transitions":[{"id":"31","to":{"statusCategory":{"key":"done"}}}]}`)
			} else {
				fmt.Fprint(w, `{"transitions":[{"id":"11","to":{"statusCategory":{"key":"indeterminate"}}}]}`)
			}
		case strings.HasSuffix(r.URL.Path, "/transitions"):
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("JIRA_URL", srv.URL)
	j, err := NewJira(JiraConfig{Project: "PROJ"}, &Gitea{r: runner{dir: t.TempDir(), bin: stubCLI(t, `[]`)}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := j.CloseIssue(ctx, "PROJ-1", "Resolved by PR #4."); err == nil {
			t.Fatal("closed without a done transition")
		}
	}
	mu.Lock()
	if comments != 0 {
		mu.Unlock()
		t.Fatalf("%d comment(s) from failed closes", comments)
	}
	done = true
	mu.Unlock()
	if err := j.CloseIssue(ctx, "PROJ-1", "Resolved by PR #4."); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if comments != 1 {
		t.Fatalf("%d comment(s) after the close", comments)
	}
}

// failingCloseCLI: a CLI whose `issue close` fails and that logs every call.
func failingCloseCLI(t *testing.T) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "log")
	sh := "#!/bin/sh\necho \"$@\" >> \"" + log + "\"\ncase \"$*\" in *\"issue close\"*) echo 'no permission' >&2; exit 1;; esac\ncat >/dev/null\n"
	bin = filepath.Join(dir, "cli")
	os.WriteFile(bin, []byte(sh), 0o755)
	return bin, log
}

func TestCLICloseCommentsOnlyOnceClosed(t *testing.T) {
	for name, mk := range map[string]func(bin string) Tracker{
		"github": func(bin string) Tracker { return &GitHub{r: runner{dir: t.TempDir(), bin: bin}} },
		"gitea":  func(bin string) Tracker { return &Gitea{r: runner{dir: t.TempDir(), bin: bin}} },
		"gitlab": func(bin string) Tracker { return &GitLab{r: runner{dir: t.TempDir(), bin: bin}} },
	} {
		t.Run(name, func(t *testing.T) {
			bin, log := failingCloseCLI(t)
			tr := mk(bin)
			for i := 0; i < 3; i++ {
				if err := tr.CloseIssue(context.Background(), "7", "Resolved by PR #4."); err == nil {
					t.Fatal("close reported done")
				}
			}
			b, _ := os.ReadFile(log)
			if strings.Contains(string(b), "comment") || strings.Contains(string(b), "note") || strings.Contains(string(b), "Resolved") {
				t.Fatalf("a comment went out for a close that failed:\n%s", b)
			}
		})
	}
}

// A Gitea server whose MAX_RESPONSE_ITEMS is below 50 sends short pages
// that are not the last: they are read to the empty page.
func TestGiteaCommentsShortPages(t *testing.T) {
	gh := func(from, n int) string {
		var xs []string
		for i := from; i < from+n; i++ {
			xs = append(xs, fmt.Sprintf(`{"id":%d,"body":"c%d","user":{"login":"u"},"created_at":"2026-01-01T00:00:00Z"}`, i, i))
		}
		return "[" + strings.Join(xs, ",") + "]"
	}
	g := &Gitea{r: runner{dir: t.TempDir(), bin: pagedCLI(t, map[int]string{1: gh(1, 30), 2: gh(31, 30), 3: gh(61, 5)})}}
	cs, err := g.Comments(context.Background(), "issue", "4")
	if err != nil || len(cs) != 65 || cs[64].ID != 65 {
		t.Fatalf("%d comments, %v", len(cs), err)
	}
}

// GitHub paging by hand that fails says why (not only the --slurp error).
func TestGitHubCommentsPagingError(t *testing.T) {
	dir := t.TempDir()
	sh := "#!/bin/sh\ncase \"$*\" in *--slurp*) echo 'unknown flag: --slurp' >&2; exit 1;; *) echo 'HTTP 502 bad gateway' >&2; exit 1;; esac\n"
	bin := filepath.Join(dir, "cli")
	os.WriteFile(bin, []byte(sh), 0o755)
	g := &GitHub{r: runner{dir: t.TempDir(), bin: bin}, repo: "o/r"}
	_, err := g.Comments(context.Background(), "issue", "4")
	if err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("the paging error is hidden: %v", err)
	}
}
