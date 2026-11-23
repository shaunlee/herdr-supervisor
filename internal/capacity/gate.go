package capacity

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/shaun/supervisor/internal/registry"
)

// Gate is the machine-wide admission check every sup daemon runs right
// before launching an agent. It serializes launches across daemons with a
// file lock, re-samples the host, and charges agents launched in the last
// Window (by any daemon) at their estimated cost, because a freshly started
// agent has not grown to its real CPU/memory footprint yet.
type Gate struct {
	Path   string // lock + reservation file, shared by all daemons
	Limits Limits // MaxAgents is ignored here: resources only
	Sample Sampler
	Window time.Duration
	Now    func() time.Time

	// Machine-wide coordination between teams (optional).
	Repo     string                // this team's repo (reservation owner)
	Priority int                   // this team's priority
	MaxTotal int                   // total managed agents across teams (0 = no cap)
	Peers    func() registry.Peers // live teams from the registry
}

type reservation struct {
	// T stays unix seconds: older sup versions read only this field. TN adds
	// sub-second precision for versions that know it.
	T    int64  `json:"t"`
	TN   int64  `json:"tn,omitempty"`
	Repo string `json:"repo"`
}

// at decodes T. Sub-second precision matters: a registry entry updated
// later within the same second must not hide a launch it does not count yet.
func (x reservation) at() time.Time {
	if x.TN != 0 {
		return time.Unix(0, x.TN)
	}
	if x.T > 1e12 { // written as nanoseconds by a short-lived development build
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

// Admit reports whether one more agent fits right now; if so it records a
// reservation so concurrent daemons see it.
func (g *Gate) Admit() (bool, string, error) {
	if err := os.MkdirAll(filepath.Dir(g.Path), 0o700); err != nil {
		return true, "", err
	}
	f, err := os.OpenFile(g.Path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return true, "", err // fail open: per-daemon checks still apply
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
	pending := len(r.Spawns)
	adj := s
	if g.Limits.AgentMemMB > 0 {
		adj.MemAvailMB -= pending * g.Limits.AgentMemMB
		if adj.MemAvailMB < 0 {
			adj.MemAvailMB = 0
		}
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
		// launches the owning team has not published in its registry entry yet
		for _, x := range r.Spawns {
			if up, ok := peers.Updated[x.Repo]; !ok || x.at().After(up) {
				total++
			}
		}
		if left := g.MaxTotal - total; left < slots {
			slots = left
			reason = fmt.Sprintf("%s=%d reached (%d running or starting)", totalCapReason, g.MaxTotal, total)
		}
	}
	if slots < 1 {
		return false, reason, nil
	}
	if peers.HigherPending > 0 && slots <= peers.HigherPending {
		return false, fmt.Sprintf("yielding to higher-priority team(s) %s waiting for %d agent(s); %d slot(s) free",
			peers.HigherTeams, peers.HigherPending, slots), nil
	}
	r.Spawns = append(r.Spawns, reservation{T: now.Unix(), TN: now.UnixNano(), Repo: g.Repo})
	b, _ := json.Marshal(r)
	if err := f.Truncate(0); err == nil {
		_, _ = f.WriteAt(b, 0)
	}
	return true, "", nil
}

const totalCapReason = "machine-wide max_agents_total"

// IsTotalCap reports whether an Admit refusal came from max_agents_total (a
// count) rather than CPU or memory. Only that one can deadlock a team whose
// waiting agents hold every slot.
func IsTotalCap(reason string) bool { return strings.HasPrefix(reason, totalCapReason) }

// RecentLaunches counts launches recorded in the gate file within window
// (read-only; for `sup ls`).
func RecentLaunches(path string, window time.Duration, now time.Time) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	var r reservations
	if json.Unmarshal(b, &r) != nil {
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
