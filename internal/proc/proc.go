// Package proc measures CPU time consumed by a process tree (local only).
package proc

import (
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// TreeCPU returns the total CPU time of root and all its descendants.
func TreeCPU(root int) (time.Duration, error) {
	out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,time=").Output()
	if err != nil {
		return 0, err
	}
	children := map[int][]int{}
	cpu := map[int]time.Duration{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		pid, _ := strconv.Atoi(f[0])
		ppid, _ := strconv.Atoi(f[1])
		children[ppid] = append(children[ppid], pid)
		cpu[pid] = parseCPU(f[2])
	}
	var total time.Duration
	seen := map[int]bool{}
	stack := []int{root}
	for len(stack) > 0 {
		p := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[p] {
			continue
		}
		seen[p] = true
		total += cpu[p]
		stack = append(stack, children[p]...)
	}
	return total, nil
}

// HasChildren reports whether pid has any child process (local only). An
// agent typed into a pane's shell runs as the shell's child; no child means
// it exited (or never started).
func HasChildren(pid int) (bool, error) {
	out, err := exec.Command("ps", "-A", "-o", "ppid=").Output()
	if err != nil {
		return false, err
	}
	want := strconv.Itoa(pid)
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == want {
			return true, nil
		}
	}
	return false, nil
}

// parseCPU parses ps TIME: [[dd-]hh:]mm:ss[.ff]
func parseCPU(s string) time.Duration {
	days := 0
	if i := strings.Index(s, "-"); i >= 0 {
		days, _ = strconv.Atoi(s[:i])
		s = s[i+1:]
	}
	parts := strings.Split(s, ":")
	var secs float64
	for _, p := range parts {
		v, _ := strconv.ParseFloat(p, 64)
		secs = secs*60 + v
	}
	return time.Duration((float64(days)*86400 + secs) * float64(time.Second))
}
