// Package capacity samples host CPU/memory and gates agent launches.
package capacity

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/shaun/supervisor/internal/registry"
)

type Sample struct {
	NCPU       int     `json:"ncpu"`
	Load1      float64 `json:"load1"`
	LoadRatio  float64 `json:"load_ratio"`
	MemTotalMB int     `json:"mem_total_mb"`
	MemAvailMB int     `json:"mem_avail_mb"`
	MemUsed    float64 `json:"mem_used"`
}

type Limits struct {
	MaxAgents, AgentMemMB int
	MaxLoad, MaxMem       float64
}

type Decision struct {
	Slots  int    `json:"slots"`
	Reason string `json:"reason"`
	Sample Sample `json:"sample"`
}

type Sampler func() (Sample, error)

func Decide(s Sample, l Limits, running int) Decision {
	slots, reason := l.MaxAgents-running, fmt.Sprintf("max_agents=%d", l.MaxAgents)
	if l.MaxLoad > 0 && s.NCPU > 0 && s.LoadRatio >= l.MaxLoad {
		return Decision{0, fmt.Sprintf("cpu load %.2f >= %.2f", s.LoadRatio, l.MaxLoad), s}
	}
	if l.MaxMem > 0 && s.MemTotalMB > 0 {
		if s.MemUsed >= l.MaxMem {
			return Decision{0, fmt.Sprintf("memory %.0f%% >= %.0f%%", s.MemUsed*100, l.MaxMem*100), s}
		}
		if l.AgentMemMB > 0 {
			headMB := int(float64(s.MemTotalMB)*l.MaxMem) - (s.MemTotalMB - s.MemAvailMB)
			if byMem := headMB / l.AgentMemMB; byMem < slots {
				slots, reason = byMem, fmt.Sprintf("memory headroom %dMB / %dMB per agent", headMB, l.AgentMemMB)
			}
		}
	}
	if l.MaxLoad > 0 && s.NCPU > 0 {
		if byCPU := int((l.MaxLoad*float64(s.NCPU) - s.Load1) / 0.5); byCPU < slots {
			slots, reason = byCPU, fmt.Sprintf("cpu headroom load %.1f / %d cpus", s.Load1, s.NCPU)
		}
	}
	return Decision{max(slots, 0), reason, s}
}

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

var vmStatRe = regexp.MustCompile(`^(.+?):\s+(\d+)\.?$`)

func darwin(s *Sample) error {
	if out, err := exec.Command("sysctl", "-n", "vm.loadavg").Output(); err == nil {
		if f := strings.Fields(strings.Trim(string(out), "{} \n")); len(f) > 0 {
			s.Load1, _ = strconv.ParseFloat(f[0], 64)
		}
	}
	if out, err := exec.Command("sysctl", "-n", "hw.memsize").Output(); err == nil {
		b, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		s.MemTotalMB = int(b >> 20)
	}
	out, err := exec.Command("vm_stat").Output()
	if err != nil {
		return err
	}
	pageSize, pages := int64(16384), map[string]int64{}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, "page size of") {
			for _, f := range strings.Fields(line) {
				if n, err := strconv.ParseInt(f, 10, 64); err == nil {
					pageSize = n
				}
			}
		} else if m := vmStatRe.FindStringSubmatch(line); m != nil {
			pages[m[1]], _ = strconv.ParseInt(m[2], 10, 64)
		}
	}
	avail := pages["Pages free"] + pages["Pages inactive"] + pages["Pages speculative"] + pages["Pages purgeable"]
	s.MemAvailMB = min(int(avail*pageSize>>20), s.MemTotalMB)
	return nil
}

func linux(s *Sample) error {
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		if f := strings.Fields(string(b)); len(f) > 0 {
			s.Load1, _ = strconv.ParseFloat(f[0], 64)
		}
	}
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) >= 2 {
			kb, _ := strconv.Atoi(f[1])
			switch f[0] {
			case "MemTotal:":
				s.MemTotalMB = kb / 1024
			case "MemAvailable:":
				s.MemAvailMB = kb / 1024
			}
		}
	}
	return nil
}

// ---- machine-wide admission gate ----

type Gate struct {
	Path               string
	Limits             Limits
	Sample             Sampler
	Window             time.Duration
	Now                func() time.Time
	Repo               string
	Priority, MaxTotal int
	Peers              func() registry.Peers
}

type reservation struct {
	T    int64  `json:"t"`
	TN   int64  `json:"tn,omitempty"`
	Repo string `json:"repo"`
}

func (x reservation) at() time.Time {
	if x.TN != 0 {
		return time.Unix(0, x.TN)
	}
	if x.T > 1e12 {
		return time.Unix(0, x.T)
	}
	return time.Unix(x.T, 0)
}

type reservations struct {
	Spawns []reservation `json:"spawns"`
}

func NewGate(path string, l Limits) *Gate {
	return &Gate{Path: path, Limits: l, Sample: Now, Window: 90 * time.Second, Now: time.Now}
}

func (g *Gate) Admit() (bool, string, error) {
	if err := os.MkdirAll(filepath.Dir(g.Path), 0o700); err != nil {
		return true, "", err
	}
	f, err := os.OpenFile(g.Path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return true, "", err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return true, "", err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	var r reservations
	if st, _ := f.Stat(); st != nil && st.Size() > 0 {
		b := make([]byte, st.Size())
		if _, err := f.ReadAt(b, 0); err == nil {
			_ = json.Unmarshal(b, &r)
		}
	}
	now := g.Now()
	var keep []reservation
	for _, x := range r.Spawns {
		if now.Sub(x.at()) < g.Window {
			keep = append(keep, x)
		}
	}
	r.Spawns = keep
	s, err := g.Sample()
	if err != nil {
		return true, "", err
	}
	pending, adj := len(r.Spawns), s
	if g.Limits.AgentMemMB > 0 {
		adj.MemAvailMB = max(adj.MemAvailMB-pending*g.Limits.AgentMemMB, 0)
		if adj.MemTotalMB > 0 {
			adj.MemUsed = 1 - float64(adj.MemAvailMB)/float64(adj.MemTotalMB)
		}
	}
	adj.Load1 += float64(pending) * 0.5
	if adj.NCPU > 0 {
		adj.LoadRatio = adj.Load1 / float64(adj.NCPU)
	}
	l := g.Limits
	l.MaxAgents = 1 << 20
	d := Decide(adj, l, 0)
	slots, reason := d.Slots, fmt.Sprintf("%s (incl. %d agent(s) launched in the last %s)", d.Reason, pending, g.Window)
	var peers registry.Peers
	if g.Peers != nil {
		peers = g.Peers()
	}
	if g.MaxTotal > 0 {
		total := 0
		for _, n := range peers.Running {
			total += n
		}
		for _, x := range r.Spawns {
			if up, ok := peers.Updated[x.Repo]; !ok || x.at().After(up) {
				total++
			}
		}
		if left := g.MaxTotal - total; left < slots {
			slots, reason = left, fmt.Sprintf("%s=%d reached (%d running or starting)", totalCapReason, g.MaxTotal, total)
		}
	}
	if slots < 1 {
		return false, reason, nil
	}
	if peers.HigherPending > 0 && slots <= peers.HigherPending {
		return false, fmt.Sprintf("yielding to higher-priority team(s) %s waiting for %d agent(s); %d slot(s) free", peers.HigherTeams, peers.HigherPending, slots), nil
	}
	r.Spawns = append(r.Spawns, reservation{T: now.Unix(), TN: now.UnixNano(), Repo: g.Repo})
	b, _ := json.Marshal(r)
	if f.Truncate(0) == nil {
		_, _ = f.WriteAt(b, 0)
	}
	return true, "", nil
}

const totalCapReason = "machine-wide max_agents_total"

func IsTotalCap(reason string) bool { return strings.HasPrefix(reason, totalCapReason) }

func RecentLaunches(path string, window time.Duration, now time.Time) int {
	b, err := os.ReadFile(path)
	var r reservations
	if err != nil || json.Unmarshal(b, &r) != nil {
		return 0
	}
	n := 0
	for _, x := range r.Spawns {
		if now.Sub(x.at()) < window {
			n++
		}
	}
	return n
}
