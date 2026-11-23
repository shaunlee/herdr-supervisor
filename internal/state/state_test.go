package state

import (
	"os"
	"path/filepath"
	"testing"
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
