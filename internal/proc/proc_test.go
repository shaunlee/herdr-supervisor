package proc

import (
	"os"
	"os/exec"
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

func TestTreeCPUAccuracy(t *testing.T) {
	d0, err := TreeCPU(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	end := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(end) {
	}
	d1, err := TreeCPU(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	delta := d1 - d0
	t.Logf("TreeCPU delta=%v (d0=%v, d1=%v)", delta, d0, d1)
	// Burning 200ms wall time on 1 core should produce ~150-350ms CPU time (never 10x off).
	if delta < 50*time.Millisecond || delta > 2*time.Second {
		t.Fatalf("TreeCPU delta=%v out of plausible range for 200ms burn", delta)
	}
}
