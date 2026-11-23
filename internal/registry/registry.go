// Package registry is the machine-wide list of running sup daemons. Each
// daemon rewrites its own entry every few seconds; `sup ls` and the
// machine-wide admission gate read all entries.
package registry

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"
)

// Team is one daemon's published status.
type Team struct {
	Team        string         `json:"team"`
	Repo        string         `json:"repo"`
	Socket      string         `json:"socket"`
	PID         int            `json:"pid"`
	Updated     time.Time      `json:"updated"`
	Priority    int            `json:"priority"`
	Agents      int            `json:"agents"`  // supervisor-managed agents alive or starting
	Pending     int            `json:"pending"` // agents the workflow needs but could not start yet
	Items       map[string]int `json:"items"`   // open items by phase
	NeedsReply  int            `json:"needs_reply"`
	Escalated   int            `json:"escalated"`
	Coordinator string         `json:"coordinator"`
	CoordStatus string         `json:"coord_status"`
	Tracker     string         `json:"tracker"`
	TrackerOK   bool           `json:"tracker_ok"`
	Paused      bool           `json:"paused"`
	Offline     bool           `json:"offline,omitempty"`
	GateReason  string         `json:"gate_reason,omitempty"`
	Instance    string         `json:"instance"`
	Host        string         `json:"host"`
	Working     []string       `json:"working,omitempty"` // item ids with a live agent

	Alive bool `json:"-"` // set by List
}

// Stale is how long an entry stays trusted without an update.
const Stale = 30 * time.Second

func Dir() string {
	d := os.Getenv("SUP_STATE_DIR")
	if d == "" {
		home, _ := os.UserHomeDir()
		d = filepath.Join(home, ".local", "state", "sup")
	}
	return filepath.Join(d, "teams")
}

func file(repo string) string {
	h := sha1.Sum([]byte(repo))
	return filepath.Join(Dir(), hex.EncodeToString(h[:6])+".json")
}

// Write publishes (atomically replaces) this daemon's entry.
func Write(t Team) error {
	if err := os.MkdirAll(Dir(), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	p := file(t.Repo)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// Remove deletes the entry for repo.
func Remove(repo string) { _ = os.Remove(file(repo)) }

// RemoveOwn deletes the entry for repo only if it belongs to pid (shutdown):
// it never removes another live daemon's entry.
func RemoveOwn(repo string, pid int) {
	b, err := os.ReadFile(file(repo))
	if err != nil {
		return
	}
	var t Team
	if json.Unmarshal(b, &t) == nil && t.PID != pid && pidAlive(t.PID) {
		return
	}
	_ = os.Remove(file(repo))
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

// List returns all entries. Entries whose process is gone are deleted.
// Alive means the process exists and the entry was updated recently.
func List(now time.Time) ([]Team, error) {
	files, err := filepath.Glob(filepath.Join(Dir(), "*.json"))
	if err != nil {
		return nil, err
	}
	var out []Team
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var t Team
		if json.Unmarshal(b, &t) != nil {
			_ = os.Remove(f)
			continue
		}
		if !pidAlive(t.PID) {
			_ = os.Remove(f) // daemon died without cleaning up
			continue
		}
		t.Alive = now.Sub(t.Updated) <= Stale
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Priority != out[j].Priority {
			return out[i].Priority > out[j].Priority
		}
		return out[i].Team < out[j].Team
	})
	return out, nil
}

// Peers summarizes other live teams for the admission gate.
type Peers struct {
	Running       map[string]int // repo -> managed agents
	Updated       map[string]time.Time
	HigherPending int    // agents waiting in teams with a higher priority
	HigherTeams   string // their names, for messages
}

func Summarize(teams []Team, selfRepo string, selfPriority int) Peers {
	p := Peers{Running: map[string]int{}, Updated: map[string]time.Time{}}
	for _, t := range teams {
		if !t.Alive {
			continue
		}
		p.Running[t.Repo] = t.Agents
		p.Updated[t.Repo] = t.Updated
		// a paused or offline team dispatches nothing: its waiting work
		// reserves nothing (its running agents still count above)
		if t.Repo != selfRepo && t.Priority > selfPriority && t.Pending > 0 && !t.Paused && !t.Offline {
			p.HigherPending += t.Pending
			if p.HigherTeams != "" {
				p.HigherTeams += ", "
			}
			p.HigherTeams += t.Team
		}
	}
	return p
}
