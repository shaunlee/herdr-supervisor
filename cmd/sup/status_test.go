package main

import (
	"context"
	"testing"

	"github.com/shaun/supervisor/internal/engine"
	"github.com/shaun/supervisor/internal/herdr"
)

func TestRoleUseLine(t *testing.T) {
	got := roleUseLine([]engine.RoleUse{{Role: "coder", Running: 2, Max: 2, Waiting: 1}, {Role: "reviewer", Running: 0, Max: 2}, {Role: "writer", Running: 1}})
	if want := "coder 2/2 (1 waiting) · reviewer 0/2 · writer 1 (no cap)"; got != want {
		t.Fatalf("%q, want %q", got, want)
	}
	if roleUseLine(nil) != "" {
		t.Fatal("no roles: no line")
	}
}

// A recorded coordinator is running only when herdr's agent carries its
// name: an old record holding a pane id resolves to whatever runs there now.
func TestRunningAgentNeedsTheName(t *testing.T) {
	get := func(_ context.Context, target string) (herdr.Agent, error) {
		return herdr.Agent{Name: "other-dev-1", PaneID: "w1:p2", Status: "idle"}, nil
	}
	if _, ok := runningAgent(context.Background(), get, "w1:p2"); ok {
		t.Fatal("a pane id was taken for the coordinator")
	}
	if _, ok := runningAgent(context.Background(), get, "other-dev-1"); !ok {
		t.Fatal("the agent of that name was not found")
	}
}
