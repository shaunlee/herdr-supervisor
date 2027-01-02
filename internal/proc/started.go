package proc

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// Started returns when the process started, as text to compare: PIDs are
// reused, above all across a reboot, but never with the same start.
func Started(pid int) (string, error) {
	if stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		// Ticks since boot: unlike ps's clock time, they do not shift when the clock is set.
		boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		if err != nil {
			return "", err
		}
		return startTicks(string(stat), strings.TrimSpace(string(boot)))
	}
	cmd := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	out, err := cmd.Output()
	if s := strings.TrimSpace(string(out)); err == nil && s != "" {
		return s, nil
	}
	return "", fmt.Errorf("when process %d started cannot be read: %v", pid, err)
}

// startTicks reads field 22 of /proc/<pid>/stat. Field 2, the command, may
// itself hold spaces and parentheses.
func startTicks(stat, boot string) (string, error) {
	fields := strings.Fields(stat[strings.LastIndex(stat, ")")+1:])
	if len(fields) < 20 || boot == "" {
		return "", fmt.Errorf("unexpected /proc stat %q", stat)
	}
	return boot + " " + fields[19], nil
}
