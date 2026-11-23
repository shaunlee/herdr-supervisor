package gitwt

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// ChangedLines reports the new-side line ranges of one file between two
// commits, and refuses when the first is not an ancestor of the second.
func TestChangedLines(t *testing.T) {
	m := newRepo(t)
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(m.Root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lines := func(n int, tag func(i int) string) string {
		var b strings.Builder
		for i := 1; i <= n; i++ {
			b.WriteString(tag(i) + "\n")
		}
		return b.String()
	}
	write("f.go", lines(20, func(i int) string { return "l" + string(rune('a'+i)) }))
	write("g.go", "g\n")
	run(t, m.Root, "add", ".")
	run(t, m.Root, "commit", "-qm", "base")
	from := run(t, m.Root, "rev-parse", "HEAD")
	// change line 5, insert two lines after 10, delete line 15 (old numbering)
	write("f.go", lines(20, func(i int) string {
		switch i {
		case 5:
			return "CHANGED"
		case 10:
			return "l" + string(rune('a'+i)) + "\nNEW1\nNEW2"
		case 15:
			return "\x00drop"
		}
		return "l" + string(rune('a'+i))
	}))
	b, _ := os.ReadFile(filepath.Join(m.Root, "f.go"))
	write("f.go", strings.Replace(string(b), "\x00drop\n", "", 1))
	run(t, m.Root, "commit", "-qam", "change")
	to := run(t, m.Root, "rev-parse", "HEAD")

	got, err := m.ChangedLines(ctx, from, to, "f.go")
	if err != nil {
		t.Fatal(err)
	}
	// new side: 5 changed; 11-12 added; old 15 removed sits between new 16 and 17
	want := [][2]int{{5, 5}, {11, 12}, {16, 17}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("f.go changed = %v, want %v", got, want)
	}
	if got, err := m.ChangedLines(ctx, from, to, "g.go"); err != nil || len(got) != 0 {
		t.Fatalf("untouched g.go = %v, %v", got, err)
	}
	if _, err := m.ChangedLines(ctx, to, from, "f.go"); err == nil {
		t.Fatal("reversed commits (not an ancestor) not refused")
	}
	if _, err := m.ChangedLines(ctx, "0123456789abcdef0123456789abcdef01234567", to, "f.go"); err == nil {
		t.Fatal("unknown commit not refused")
	}
}

// A path is taken literally: "[x].go" is no glob that pulls in x.go.
func TestChangedLinesLiteralPath(t *testing.T) {
	m := newRepo(t)
	for _, n := range []string{"[x].go", "x.go"} {
		if err := os.WriteFile(filepath.Join(m.Root, n), []byte("1\n2\n3\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run(t, m.Root, "add", ".")
	run(t, m.Root, "commit", "-qm", "base")
	from := run(t, m.Root, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(m.Root, "x.go"), []byte("1\n2\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, m.Root, "commit", "-qam", "x only")
	to := run(t, m.Root, "rev-parse", "HEAD")
	if got, err := m.ChangedLines(ctx, from, to, "[x].go"); err != nil || len(got) != 0 {
		t.Fatalf("[x].go = %v, %v; want unchanged", got, err)
	}
	if got, _ := m.ChangedLines(ctx, from, to, "x.go"); !reflect.DeepEqual(got, [][2]int{{3, 3}}) {
		t.Fatalf("x.go = %v", got)
	}
}
