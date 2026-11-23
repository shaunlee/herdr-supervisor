package tracker

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// stubCLI writes an executable that prints out and records its args.
func stubCLI(t *testing.T, out string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "cli")
	if err := os.WriteFile(filepath.Join(dir, "out"), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	sh := "#!/bin/sh\necho \"$@\" > \"" + dir + "/args\"\ncat \"" + dir + "/out\"\n"
	if err := os.WriteFile(p, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestGitHubReviewCommentsThreads(t *testing.T) {
	// two pages (--slurp); a reply, and an outdated comment with only original_line
	out := `[[{"id":1,"path":"a.go","line":3,"user":{"login":"rev"}},
	          {"id":2,"path":"a.go","line":3,"user":{"login":"rev"}}],
	         [{"id":5,"path":"a.go","line":null,"original_line":3,"in_reply_to_id":1,"user":{"login":"dev"}}]]`
	g := &GitHub{r: runner{dir: t.TempDir(), bin: stubCLI(t, out)}, repo: "o/r"}
	cs, err := g.ReviewComments(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 3 {
		t.Fatalf("%+v", cs)
	}
	want := []ReviewComment{
		{ID: 1, Path: "a.go", Line: 3, Author: "rev", Thread: 1},
		{ID: 2, Path: "a.go", Line: 3, Author: "rev", Thread: 2},
		{ID: 5, Path: "a.go", Line: 3, Author: "dev", Thread: 1},
	}
	for i := range want {
		if cs[i] != want[i] {
			t.Errorf("comment %d: %+v, want %+v", i, cs[i], want[i])
		}
	}
}
