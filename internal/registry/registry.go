// Package registry is the machine-wide list of running sup daemons.
package registry

import (
	"cmp"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

type Team struct {
	Team        string         `json:"team"`
	Repo        string         `json:"repo"`
	Socket      string         `json:"socket"`
	PID         int            `json:"pid"`
	Updated     time.Time      `json:"updated"`
	Priority    int            `json:"priority"`
	Agents      int            `json:"agents"`
	Pending     int            `json:"pending"`
	Items       map[string]int `json:"items"`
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
	Working     []string       `json:"working,omitempty"`
	Alive       bool           `json:"-"`
}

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

func Write(t Team) error {
	if err := os.MkdirAll(Dir(), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	p := file(t.Repo)
	if err := os.WriteFile(p+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(p+".tmp", p)
}

func Remove(repo string) { _ = os.Remove(file(repo)) }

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
		if json.Unmarshal(b, &t) != nil || !pidAlive(t.PID) {
			_ = os.Remove(f)
			continue
		}
		t.Alive = now.Sub(t.Updated) <= Stale
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b Team) int {
		if c := cmp.Compare(b.Priority, a.Priority); c != 0 {
			return c
		}
		return cmp.Compare(a.Team, b.Team)
	})
	return out, nil
}

type Peers struct {
	Running       map[string]int
	Updated       map[string]time.Time
	HigherPending int
	HigherTeams   string
}

func Summarize(teams []Team, selfRepo string, selfPriority int) Peers {
	p := Peers{Running: map[string]int{}, Updated: map[string]time.Time{}}
	var higher []string
	for _, t := range teams {
		if !t.Alive {
			continue
		}
		p.Running[t.Repo], p.Updated[t.Repo] = t.Agents, t.Updated
		if t.Repo != selfRepo && t.Priority > selfPriority && t.Pending > 0 && !t.Paused && !t.Offline {
			p.HigherPending += t.Pending
			higher = append(higher, t.Team)
		}
	}
	p.HigherTeams = strings.Join(higher, ", ")
	return p
}
