package main

import (
	"testing"

	"github.com/shaun/supervisor/internal/engine"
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
