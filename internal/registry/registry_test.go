package registry

import (
	"os"
	"testing"
	"time"
)

func TestWriteListPrune(t *testing.T) {
	t.Setenv("SUP_STATE_DIR", t.TempDir())
	now := time.Now()
	live := Team{Team: "a", Repo: "/r/a", PID: os.Getpid(), Updated: now, Priority: 5, Agents: 2, Pending: 1}
	stale := Team{Team: "b", Repo: "/r/b", PID: os.Getpid(), Updated: now.Add(-time.Hour), Agents: 7}
	dead := Team{Team: "c", Repo: "/r/c", PID: 999999, Updated: now}
	for _, x := range []Team{live, stale, dead} {
		if err := Write(x); err != nil {
			t.Fatal(err)
		}
	}
	ts, err := List(now)
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 2 || ts[0].Team != "a" || !ts[0].Alive || ts[1].Alive {
		t.Fatalf("list: %+v", ts)
	}
	if _, err := os.Stat(file("/r/c")); !os.IsNotExist(err) {
		t.Fatal("dead daemon entry not pruned")
	}
	p := Summarize(ts, "/r/x", 0)
	if p.Running["/r/a"] != 2 || p.Running["/r/b"] != 0 || p.HigherPending != 1 || p.HigherTeams != "a" {
		t.Fatalf("summary: %+v", p)
	}
	if Summarize(ts, "/r/a", 5).HigherPending != 0 {
		t.Fatal("a team never yields to itself")
	}
	Remove("/r/a")
	Remove("/r/b")
	if ts, _ := List(now); len(ts) != 0 {
		t.Fatalf("remove: %+v", ts)
	}
}

// 23: an offline team's waiting work reserves no slot; its running agents
// still count.
func TestOfflineTeamReservesNothing(t *testing.T) {
	teams := []Team{{Team: "hi", Repo: "/hi", Priority: 9, Pending: 3, Agents: 2, Offline: true, Alive: true}}
	p := Summarize(teams, "/me", 1)
	if p.HigherPending != 0 || p.Running["/hi"] != 2 {
		t.Fatalf("offline team: %+v", p)
	}
	teams[0].Offline = false
	if p := Summarize(teams, "/me", 1); p.HigherPending != 3 {
		t.Fatalf("online team: %+v", p)
	}
}
