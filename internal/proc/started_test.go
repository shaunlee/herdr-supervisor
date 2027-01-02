package proc

import (
	"os"
	"testing"
)

func TestStarted(t *testing.T) {
	a, err := Started(os.Getpid())
	if err != nil || a == "" {
		t.Fatalf("%q, %v", a, err)
	}
	if b, _ := Started(os.Getpid()); b != a {
		t.Fatalf("not stable: %q then %q", a, b)
	}
	if b, err := Started(os.Getppid()); err != nil || b == "" {
		t.Fatalf("parent: %q, %v", b, err)
	}
	if s, err := Started(1 << 30); err == nil {
		t.Fatalf("no such process, but %q", s)
	}
}

func TestStartTicks(t *testing.T) {
	stat := "42 (a) b (c) S 1 42 42 0 -1 4194560 1 2 3 4 5 6 7 8 20 0 1 0 98765 1000 200"
	if got, err := startTicks(stat, "boot"); err != nil || got != "boot 98765" {
		t.Fatalf("%q, %v", got, err)
	}
	if _, err := startTicks("42 (x) S 1", "boot"); err == nil {
		t.Fatal("short line accepted")
	}
}
