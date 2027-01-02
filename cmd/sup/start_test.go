package main

import (
	"testing"

	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/state"
)

func TestCoordPaneBack(t *testing.T) {
	old := state.CoordRecord{Name: "tm-coord", Pane: "w1:p1", Terminal: "a"}
	for _, c := range []struct {
		name string
		old  state.CoordRecord
		pane herdr.Pane
		want bool
	}{
		{"same terminal", old, herdr.Pane{TerminalID: "a"}, true},
		{"after a herdr restart", old, herdr.Pane{TerminalID: "b", Label: "tm-coord"}, true},
		{"somebody else's", old, herdr.Pane{TerminalID: "b", Label: "notes"}, false},
		{"no label", state.CoordRecord{Terminal: "a"}, herdr.Pane{TerminalID: "b"}, false},
		{"no terminal told", old, herdr.Pane{Label: "tm-coord"}, false},
	} {
		if got := coordPaneBack(c.old, c.pane); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
