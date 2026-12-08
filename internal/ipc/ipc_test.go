package ipc

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// #4: the per-repo daemon lock is exclusive, also across processes.
func TestLockExclusive(t *testing.T) {
	if os.Getenv("SUP_LOCK_CHILD") != "" {
		_, err := Lock(os.Getenv("SUP_LOCK_CHILD"))
		if errors.Is(err, ErrLocked) {
			os.Exit(3)
		}
		os.Exit(0)
	}
	dir, err := os.MkdirTemp("/tmp", "suplk") // short path: unix socket limits
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "x.sock")
	f, err := Lock(sock)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=TestLockExclusive")
	cmd.Env = append(os.Environ(), "SUP_LOCK_CHILD="+sock)
	if err := cmd.Run(); err == nil {
		t.Fatal("second process got the lock")
	} else if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 3 {
		t.Fatalf("child: %v", err)
	}
	f.Close()
	cmd = exec.Command(os.Args[0], "-test.run=TestLockExclusive")
	cmd.Env = append(os.Environ(), "SUP_LOCK_CHILD="+sock)
	if err := cmd.Run(); err != nil {
		t.Fatalf("lock not released: %v", err)
	}
}

// F26: the lock survives a re-exec: the new image adopts the inherited fd
// (still locked by this process), and a second daemon stays out meanwhile.
func TestF26LockHandoff(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "d.sock")
	f, err := Lock(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	kv, err := KeepAcrossExec(f)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(LockEnv, strings.TrimPrefix(kv, LockEnv+"="))
	g, err := Lock(sock) // what the new image does after exec
	if err != nil {
		t.Fatalf("inherited lock not adopted: %v", err)
	}
	if g.Fd() != f.Fd() {
		t.Fatalf("adopted fd %d, want %d", g.Fd(), f.Fd())
	}
	if os.Getenv(LockEnv) != "" {
		t.Fatal("lock fd leaked to children's environment")
	}
	// a different process (fresh open) still cannot take it
	if _, err := Lock(sock); !errors.Is(err, ErrLocked) {
		t.Fatalf("second daemon got the lock: %v", err)
	}
	// a bogus fd is ignored, not adopted
	t.Setenv(LockEnv, "1")
	if _, err := Lock(sock); !errors.Is(err, ErrLocked) {
		t.Fatalf("bogus inherited fd: %v", err)
	}
}

// What cannot be encoded is not sent (an empty line would leave the peer
// waiting for the request until the deadline).
func TestWriteJSONLineFailsOnWhatItCannotEncode(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	got := make(chan int, 1)
	go func() {
		buf := make([]byte, 64)
		n, _ := b.Read(buf)
		got <- n
	}()
	if err := writeJSONLine(a, map[string]any{"bad": make(chan int)}); err == nil {
		t.Fatal("no error for a value that cannot be encoded")
	}
	a.Close()
	if n := <-got; n != 0 {
		t.Fatalf("%d byte(s) sent for a value that cannot be encoded", n)
	}
}
