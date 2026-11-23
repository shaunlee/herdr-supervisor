// Package capacity samples host CPU/memory and decides how many more agents fit.
package capacity

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

type Sample struct {
	NCPU       int     `json:"ncpu"`
	Load1      float64 `json:"load1"`
	LoadRatio  float64 `json:"load_ratio"` // load1 / ncpu
	MemTotalMB int     `json:"mem_total_mb"`
	MemAvailMB int     `json:"mem_avail_mb"`
	MemUsed    float64 `json:"mem_used"` // 0..1
}

type Limits struct {
	MaxAgents  int
	MaxLoad    float64
	MaxMem     float64
	AgentMemMB int
}

type Decision struct {
	Slots  int    `json:"slots"`  // how many new agents may start now
	Reason string `json:"reason"` // the binding constraint
	Sample Sample `json:"sample"`
}

// Sampler is swappable in tests.
type Sampler func() (Sample, error)

// Decide computes free slots given the current number of running agents.
// Running agents are never killed; this only gates new spawns.
func Decide(s Sample, l Limits, running int) Decision {
	d := Decision{Sample: s}
	slots := l.MaxAgents - running
	d.Reason = fmt.Sprintf("max_agents=%d", l.MaxAgents)
	if l.MaxLoad > 0 && s.NCPU > 0 && s.LoadRatio >= l.MaxLoad {
		return Decision{Slots: 0, Reason: fmt.Sprintf("cpu load %.2f >= %.2f", s.LoadRatio, l.MaxLoad), Sample: s}
	}
	if l.MaxMem > 0 && s.MemTotalMB > 0 {
		if s.MemUsed >= l.MaxMem {
			return Decision{Slots: 0, Reason: fmt.Sprintf("memory %.0f%% >= %.0f%%", s.MemUsed*100, l.MaxMem*100), Sample: s}
		}
		if l.AgentMemMB > 0 {
			// headroom until MaxMem, in agent-sized chunks
			headMB := int(float64(s.MemTotalMB)*l.MaxMem) - (s.MemTotalMB - s.MemAvailMB)
			byMem := headMB / l.AgentMemMB
			if byMem < slots {
				slots = byMem
				d.Reason = fmt.Sprintf("memory headroom %dMB / %dMB per agent", headMB, l.AgentMemMB)
			}
		}
	}
	if l.MaxLoad > 0 && s.NCPU > 0 {
		// assume each new agent adds ~0.5 load while working
		byCPU := int((l.MaxLoad*float64(s.NCPU) - s.Load1) / 0.5)
		if byCPU < slots {
			slots = byCPU
			d.Reason = fmt.Sprintf("cpu headroom load %.1f / %d cpus", s.Load1, s.NCPU)
		}
	}
	if slots < 0 {
		slots = 0
	}
	d.Slots = slots
	return d
}

// Now samples the host.
func Now() (Sample, error) {
	s := Sample{NCPU: runtime.NumCPU()}
	var err error
	switch runtime.GOOS {
	case "darwin":
		err = darwin(&s)
	case "linux":
		err = linux(&s)
	default:
		return s, nil
	}
	if s.NCPU > 0 {
		s.LoadRatio = s.Load1 / float64(s.NCPU)
	}
	if s.MemTotalMB > 0 {
		s.MemUsed = 1 - float64(s.MemAvailMB)/float64(s.MemTotalMB)
	}
	return s, err
}

func sysctl(name string) (string, error) {
	out, err := exec.Command("sysctl", "-n", name).Output()
	return strings.TrimSpace(string(out)), err
}

var vmStatRe = regexp.MustCompile(`^(.+?):\s+(\d+)\.?$`)

func darwin(s *Sample) error {
	if v, err := sysctl("vm.loadavg"); err == nil { // "{ 1.23 1.45 1.67 }"
		f := strings.Fields(strings.Trim(v, "{} "))
		if len(f) > 0 {
			s.Load1, _ = strconv.ParseFloat(f[0], 64)
		}
	}
	if v, err := sysctl("hw.memsize"); err == nil {
		b, _ := strconv.ParseInt(v, 10, 64)
		s.MemTotalMB = int(b >> 20)
	}
	out, err := exec.Command("vm_stat").Output()
	if err != nil {
		return err
	}
	pageSize := int64(16384)
	pages := map[string]int64{}
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		line := sc.Text()
		if strings.Contains(line, "page size of") {
			for _, f := range strings.Fields(line) {
				if n, err := strconv.ParseInt(f, 10, 64); err == nil {
					pageSize = n
				}
			}
			continue
		}
		if m := vmStatRe.FindStringSubmatch(line); m != nil {
			n, _ := strconv.ParseInt(m[2], 10, 64)
			pages[m[1]] = n
		}
	}
	// "available" ≈ free + inactive + speculative + purgeable (file-backed reclaimable)
	avail := pages["Pages free"] + pages["Pages inactive"] + pages["Pages speculative"] + pages["Pages purgeable"]
	s.MemAvailMB = int(avail * pageSize >> 20)
	if s.MemAvailMB > s.MemTotalMB {
		s.MemAvailMB = s.MemTotalMB
	}
	return nil
}

func linux(s *Sample) error {
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		f := strings.Fields(string(b))
		if len(f) > 0 {
			s.Load1, _ = strconv.ParseFloat(f[0], 64)
		}
	}
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		kb, _ := strconv.Atoi(f[1])
		switch f[0] {
		case "MemTotal:":
			s.MemTotalMB = kb / 1024
		case "MemAvailable:":
			s.MemAvailMB = kb / 1024
		}
	}
	return nil
}
