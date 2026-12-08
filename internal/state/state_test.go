package state

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// F36: the state file is owner-only, also when an older 0644 file exists.
func TestF36StatePrivate(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sup", "state.json")
	os.MkdirAll(filepath.Dir(p), 0o755)
	os.WriteFile(p+".tmp", []byte("{}"), 0o644) // left by an older version
	s := New("t", p)
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Fatalf("state.json mode %v", st.Mode().Perm())
	}
}

func TestSaveSkipsUnchangedAndWritesChanges(t *testing.T) {
	dir := t.TempDir()
	sp := filepath.Join(dir, "state.json")
	s := New("t", sp)
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(sp, past, past); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(sp)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().Equal(past) {
		t.Fatalf("unchanged State.Save rewrote file: mtime=%v want=%v", fi.ModTime(), past)
	}
	s.Paused = true
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load("t", sp)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.Paused {
		t.Fatal("mutated State.Save did not persist Paused=true")
	}

	bp := filepath.Join(dir, "lessons.json")
	bk := NewBook(bp)
	if err := bk.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(bp, past, past); err != nil {
		t.Fatal(err)
	}
	if err := bk.Save(); err != nil {
		t.Fatal(err)
	}
	fi, err = os.Stat(bp)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().Equal(past) {
		t.Fatalf("unchanged Book.Save rewrote file: mtime=%v want=%v", fi.ModTime(), past)
	}
	bk.Note(Fact{At: time.Now(), Item: "issue-1", Kind: FactDied, Text: "crashed"})
	if err := bk.Save(); err != nil {
		t.Fatal(err)
	}
	loadedBook, err := LoadBook(bp)
	if err != nil {
		t.Fatal(err)
	}
	if len(loadedBook.Facts) != 1 {
		t.Fatalf("mutated Book.Save did not persist fact: %+v", loadedBook.Facts)
	}
}

// Something outside removed the state directory: the unchanged state is
// written again, and so is the next change (no stale "directory exists").
func TestSaveWritesAgainAfterTheFileWasRemoved(t *testing.T) {
	for _, kind := range []string{"state", "book"} {
		dir := filepath.Join(t.TempDir(), "sup")
		p := filepath.Join(dir, kind+".json")
		var save func() error
		var change func()
		if kind == "state" {
			s := New("t", p)
			save, change = s.Save, func() { s.Paused = true }
		} else {
			b := NewBook(p)
			save, change = b.Save, func() { b.Note(Fact{At: time.Now(), Item: "issue-1", Kind: FactDied, Text: "x"}) }
		}
		if err := save(); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		if err := save(); err != nil {
			t.Fatalf("%s: unchanged save after the removal: %v", kind, err)
		}
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s: unchanged content not written again after the removal: %v", kind, err)
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		change()
		if err := save(); err != nil {
			t.Fatalf("%s: save of a change after the removal: %v", kind, err)
		}
	}
}
