package proc

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestParseCPU(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"0:01.50": 1500 * time.Millisecond, "12:03.00": 12*time.Minute + 3*time.Second,
		"1:02:03": time.Hour + 2*time.Minute + 3*time.Second, "2-01:00:00": 49 * time.Hour,
	} {
		if got := parseCPU(in); got != want {
			t.Errorf("parseCPU(%q)=%v want %v", in, got, want)
		}
	}
}

// Burns CPU until ps shows it: BSD ps reports fractions of a second, GNU ps
// (Linux) whole seconds only, so a fixed short burn reads as 0 there.
func TestTreeCPUSelf(t *testing.T) {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		end := time.Now().Add(200 * time.Millisecond)
		for time.Now().Before(end) { // burn some CPU
		}
		d, err := TreeCPU(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		if d > 0 {
			return
		}
	}
	t.Fatal("TreeCPU stayed 0 after 5s of CPU")
}

func TestHasChildren(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 5 & wait")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	ok := false
	for i := 0; i < 20 && !ok; i++ {
		ok, _ = HasChildren(cmd.Process.Pid)
		if !ok {
			time.Sleep(50 * time.Millisecond)
		}
	}
	if !ok {
		t.Fatal("child of sh not seen")
	}
	if ok, _ := HasChildren(999999); ok {
		t.Fatal("nonexistent pid has children")
	}
}

// The CPU of what runs under the root counts: a pane shell itself stays
// idle while the agent and its builds and tests under it work.
func TestTreeCPUCountsDescendants(t *testing.T) {
	// sh -> subshell -> yes: the busy process is a grandchild of the root
	cmd := exec.Command("sh", "-c", "(yes >/dev/null; :) & wait")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	}()
	start := time.Now()
	for time.Since(start) < 10*time.Second {
		d, err := TreeCPU(cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		if d >= 100*time.Millisecond {
			// one busy process cannot use more CPU than the time it ran
			if limit := time.Since(start) + time.Second; d > limit {
				t.Fatalf("TreeCPU=%v after %v of wall time", d, time.Since(start))
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the busy grandchild's CPU was not counted")
}

// TreeCPU's time is the CPU time the kernel accounts the process (the
// units are converted right): measured on the test process itself.
func TestTreeCPUMatchesRusage(t *testing.T) {
	cpu := func() time.Duration {
		var ru syscall.Rusage
		if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
			t.Fatal(err)
		}
		return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
	}
	end := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(end) { // burn some CPU
	}
	lo := cpu()
	got, err := TreeCPU(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	hi := cpu()
	if got < lo*8/10 || got > hi*12/10+50*time.Millisecond {
		t.Fatalf("TreeCPU=%v, the kernel accounts %v..%v", got, lo, hi)
	}
}
