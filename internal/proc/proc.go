// Package proc measures CPU time consumed by a process tree (local only).
package proc

import (
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func TreeCPU(root int) (time.Duration, error) {
	out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,time=").Output()
	if err != nil {
		return 0, err
	}
	children, cpu := map[int][]int{}, map[int]time.Duration{}
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) >= 3 {
			pid, _ := strconv.Atoi(f[0])
			ppid, _ := strconv.Atoi(f[1])
			children[ppid] = append(children[ppid], pid)
			cpu[pid] = parseCPU(f[2])
		}
	}
	var total time.Duration
	seen, stack := map[int]bool{}, []int{root}
	for len(stack) > 0 {
		p := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if !seen[p] {
			seen[p] = true
			total += cpu[p]
			stack = append(stack, children[p]...)
		}
	}
	return total, nil
}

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

func parseCPU(s string) time.Duration {
	days := 0
	if d, rest, ok := strings.Cut(s, "-"); ok {
		days, _ = strconv.Atoi(d)
		s = rest
	}
	var secs float64
	for _, p := range strings.Split(s, ":") {
		v, _ := strconv.ParseFloat(p, 64)
		secs = secs*60 + v
	}
	return time.Duration((float64(days)*86400 + secs) * float64(time.Second))
}
