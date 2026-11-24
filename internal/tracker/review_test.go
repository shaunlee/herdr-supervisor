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
	out := `[[{"id":1,"path":"a.go","line":3,"user":{"login":"rev"},"body":"[P1] x"},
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
		{ID: 1, Path: "a.go", Line: 3, Author: "rev", Thread: 1, Body: "[P1] x"},
		{ID: 2, Path: "a.go", Line: 3, Author: "rev", Thread: 2},
		{ID: 5, Path: "a.go", Line: 3, Author: "dev", Thread: 1},
	}
	for i := range want {
		if cs[i] != want[i] {
			t.Errorf("comment %d: %+v, want %+v", i, cs[i], want[i])
		}
	}
}

// A comment on a removed line is marked Old: GitHub side LEFT, Gitea line 0
// with old_line set (the shape gt returned on a live Gitea PR).
func TestReviewCommentsOldSide(t *testing.T) {
	gh := `[[{"id":1,"path":"a.go","line":4,"side":"RIGHT","user":{"login":"rev"}},
	         {"id":2,"path":"a.go","line":9,"side":"LEFT","user":{"login":"rev"}}]]`
	g := &GitHub{r: runner{dir: t.TempDir(), bin: stubCLI(t, gh)}, repo: "o/r"}
	cs, err := g.ReviewComments(context.Background(), 7)
	if err != nil || len(cs) != 2 || cs[0].Old || !cs[1].Old {
		t.Fatalf("github: %+v %v", cs, err)
	}
	gt := `[{"id":11,"path":"f.txt","line":11,"old_line":0,"author":"rev","body":"[P2] y"},
	        {"id":12,"path":"f.txt","line":0,"old_line":15,"author":"rev"}]`
	ge := &Gitea{r: runner{dir: t.TempDir(), bin: stubCLI(t, gt)}}
	cs, err = ge.ReviewComments(context.Background(), 1)
	if err != nil || len(cs) != 2 || cs[0].Old || cs[0].Line != 11 || cs[0].Body != "[P2] y" || !cs[1].Old {
		t.Fatalf("gitea: %+v %v", cs, err)
	}
}

// Gitea's issue comment list ignores limit/page (28.4 sends the whole list
// for every page): reading stops at the first page with nothing new, instead
// of running to the page cap and failing. A server that does page still gets
// read to its empty page.
func TestGiteaCommentsUnpaged(t *testing.T) {
	all := `[{"id":1,"body":"a","user":{"login":"u"}},{"id":2,"body":"b","user":{"login":"u"}},{"id":3,"body":"c","user":{"login":"u"}}]`
	g := &Gitea{r: runner{dir: t.TempDir(), bin: stubCLI(t, all)}, repo: "o/r"}
	cs, err := g.Comments(context.Background(), "issue", "7")
	if err != nil || len(cs) != 3 {
		t.Fatalf("unpaged server: %d comments, %v", len(cs), err)
	}

	dir := t.TempDir()
	bin := filepath.Join(dir, "cli")
	sh := `#!/bin/sh
echo "$@" >> "` + dir + `/calls"
case "$*" in
*page=1*) echo '[{"id":1,"body":"a","user":{"login":"u"}},{"id":2,"body":"b","user":{"login":"u"}}]' ;;
*page=2*) echo '[{"id":3,"body":"c","user":{"login":"u"}}]' ;;
*) echo '[]' ;;
esac
`
	if err := os.WriteFile(bin, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	g = &Gitea{r: runner{dir: t.TempDir(), bin: bin}, repo: "o/r"}
	cs, err = g.Comments(context.Background(), "issue", "7")
	if err != nil || len(cs) != 3 || cs[2].ID != 3 {
		t.Fatalf("paging server: %+v, %v", cs, err)
	}
}
