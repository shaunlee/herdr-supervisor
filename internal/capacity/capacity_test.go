package capacity

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/registry"
)

func TestDecide(t *testing.T) {
	s := Sample{NCPU: 10, Load1: 2, LoadRatio: .2, MemTotalMB: 10000, MemAvailMB: 6000, MemUsed: .4}
	l := Limits{MaxAgents: 6, MaxLoad: .8, MaxMem: .9, AgentMemMB: 1000}
	if d := Decide(s, l, 2); d.Slots != 4 {
		t.Fatalf("max_agents bound: %+v", d)
	}
	l.MaxAgents = 100
	if d := Decide(s, l, 0); d.Slots != 5 { // (9000-4000)/1000
		t.Fatalf("memory bound: %+v", d)
	}
	s.Load1, s.LoadRatio = 9, .9
	if d := Decide(s, l, 0); d.Slots != 0 {
		t.Fatalf("cpu over limit must block: %+v", d)
	}
}

// Two daemons (two Gate values) share one reservation file: launches by one
// are charged against the other until the window expires.
func TestGateSharedAcrossDaemons(t *testing.T) {
	path := filepath.Join(t.TempDir(), "capacity.json")
	now := time.Unix(1_800_000_000, 0)
	sample := func() (Sample, error) { // fixed: room for exactly 2 more agents
		return Sample{NCPU: 16, Load1: 1, LoadRatio: 1.0 / 16, MemTotalMB: 10000, MemAvailMB: 2400, MemUsed: .76}, nil
	}
	mk := func() *Gate {
		g := NewGate(path, Limits{MaxLoad: .85, MaxMem: .9, AgentMemMB: 700})
		g.Sample, g.Now = sample, func() time.Time { return now }
		return g
	}
	repoA, repoB := mk(), mk()
	if ok, why, _ := repoA.Admit(); !ok {
		t.Fatalf("first launch refused: %s", why)
	}
	if ok, why, _ := repoB.Admit(); !ok {
		t.Fatalf("second launch refused: %s", why)
	}
	ok, why, _ := repoA.Admit()
	if ok {
		t.Fatal("third launch admitted although two recent launches already use the headroom")
	}
	t.Log("refused:", why)
	now = now.Add(2 * time.Minute) // reservations expire; real usage is in the sample now
	if ok, _, _ := repoB.Admit(); !ok {
		t.Fatal("not admitted after the window")
	}
}

func TestGateTotalCapAndPriority(t *testing.T) {
	path := filepath.Join(t.TempDir(), "capacity.json")
	now := time.Unix(1_800_000_000, 0)
	roomy := func() (Sample, error) {
		return Sample{NCPU: 32, Load1: 1, LoadRatio: 1.0 / 32, MemTotalMB: 64000, MemAvailMB: 50000, MemUsed: .22}, nil
	}
	peers := registry.Peers{Running: map[string]int{"/a": 3, "/b": 1}, Updated: map[string]time.Time{"/a": now.Add(-time.Second), "/b": now.Add(-time.Second)}}
	g := NewGate(path, Limits{MaxLoad: .85, MaxMem: .9, AgentMemMB: 700})
	g.Sample, g.Now, g.Repo, g.MaxTotal = roomy, func() time.Time { return now }, "/b", 5
	g.Peers = func() registry.Peers { return peers }
	if ok, why, _ := g.Admit(); !ok { // 4 running + this = 5
		t.Fatalf("refused below total cap: %s", why)
	}
	ok, why, _ := g.Admit() // the reservation above is not yet in /b's registry entry
	if ok {
		t.Fatal("admitted beyond max_agents_total")
	}
	t.Log(why)

	// priority: /b (prio 0) yields while a higher-priority team waits and slots are scarce
	path2 := filepath.Join(t.TempDir(), "capacity.json")
	tight := func() (Sample, error) { // room for exactly 1 agent
		return Sample{NCPU: 32, Load1: 1, LoadRatio: 1.0 / 32, MemTotalMB: 10000, MemAvailMB: 1700, MemUsed: .83}, nil
	}
	g2 := NewGate(path2, Limits{MaxLoad: .85, MaxMem: .9, AgentMemMB: 700})
	g2.Sample, g2.Now, g2.Repo = tight, func() time.Time { return now }, "/b"
	g2.Peers = func() registry.Peers { return registry.Peers{HigherPending: 1, HigherTeams: "main-repo"} }
	if ok, why, _ := g2.Admit(); ok {
		t.Fatal("low-priority team took the last slot from a waiting higher-priority team")
	} else if !strings.Contains(why, "main-repo") {
		t.Fatalf("reason: %s", why)
	}
	g2.Peers = func() registry.Peers { return registry.Peers{} }
	if ok, _, _ := g2.Admit(); !ok {
		t.Fatal("no competition: should admit")
	}
}

// #8: a registry entry updated later within the same second as a launch, but
// before the launch, must not hide that launch.
func TestGateSubSecondReservations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "capacity.json")
	sec := time.Unix(1_800_000_000, 0)
	now := sec.Add(700 * time.Millisecond)
	roomy := func() (Sample, error) {
		return Sample{NCPU: 32, Load1: 1, LoadRatio: 1.0 / 32, MemTotalMB: 64000, MemAvailMB: 50000, MemUsed: .22}, nil
	}
	g := NewGate(path, Limits{MaxLoad: .85, MaxMem: .9, AgentMemMB: 700})
	g.Sample, g.Now, g.Repo, g.MaxTotal = roomy, func() time.Time { return now }, "/b", 1
	// /b published at .5s (0 agents): before the launch below
	g.Peers = func() registry.Peers {
		return registry.Peers{Running: map[string]int{"/b": 0}, Updated: map[string]time.Time{"/b": sec.Add(500 * time.Millisecond)}}
	}
	if ok, why, _ := g.Admit(); !ok {
		t.Fatalf("first admit refused: %s", why)
	}
	if ok, _, _ := g.Admit(); ok {
		t.Fatal("max_agents_total=1 exceeded within one second")
	}
	if n := RecentLaunches(path, time.Minute, now); n != 1 {
		t.Fatalf("recent launches %d", n)
	}
	// legacy files stored whole seconds
	os.WriteFile(path, []byte(`{"spawns":[{"t":1800000000,"repo":"/b"}]}`), 0o600)
	if n := RecentLaunches(path, time.Minute, now); n != 1 {
		t.Fatalf("legacy reservation not read: %d", n)
	}
}

// P2-7: files written by this version stay readable by older daemons, which
// read "t" as unix seconds.
func TestGateFileReadableByOlderVersions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "capacity.json")
	now := time.Unix(1_800_000_000, 700_000_000)
	g := NewGate(path, Limits{MaxLoad: .9, MaxMem: .95, AgentMemMB: 1})
	g.Sample = func() (Sample, error) {
		return Sample{NCPU: 32, Load1: 1, LoadRatio: 1.0 / 32, MemTotalMB: 64000, MemAvailMB: 50000, MemUsed: .22}, nil
	}
	g.Now = func() time.Time { return now }
	if ok, why, _ := g.Admit(); !ok {
		t.Fatal(why)
	}
	b, _ := os.ReadFile(path)
	var old struct {
		Spawns []struct {
			T int64 `json:"t"`
		} `json:"spawns"`
	}
	if err := json.Unmarshal(b, &old); err != nil || len(old.Spawns) != 1 {
		t.Fatalf("%s %v", b, err)
	}
	if got := time.Unix(old.Spawns[0].T, 0); got.Sub(now) > time.Second || now.Sub(got) > time.Second {
		t.Fatalf("an older daemon reads the reservation as %s (file %s)", got, b)
	}
}

func TestNow(t *testing.T) {
	s, err := Now()
	if err != nil {
		t.Fatal(err)
	}
	if s.NCPU <= 0 || s.MemTotalMB <= 0 || s.MemAvailMB < 0 || s.MemAvailMB > s.MemTotalMB {
		t.Fatalf("invalid sample: %+v", s)
	}
	t.Logf("Now() = %+v", s)
}
