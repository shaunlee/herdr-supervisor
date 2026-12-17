package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/capacity"
	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

func idleMsgs(x *harness) (all, open []*state.Message) {
	for _, m := range x.e.St.Messages {
		if m.Kind == state.MsgIdle {
			all = append(all, m)
			if m.Closed.IsZero() {
				open = append(open, m)
			}
		}
	}
	return all, open
}

// spawnTask starts an ad-hoc task and returns its agent.
func spawnTask(t *testing.T, x *harness) string {
	t.Helper()
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "researcher", Task: "start the demo and keep it running"}); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	for n, a := range x.e.St.Agents {
		if a.ItemID == "task-1" {
			return n
		}
	}
	t.Fatal("no agent for task-1")
	return ""
}

// An IDLE is sent once for a set of reasons, like the QUESTION about undecided
// issues; acking it does not bring the same one back every remind interval.
func TestIdleOnlyWhenTheReasonsChange(t *testing.T) {
	x := newHarness(t, nil)
	if _, err := x.e.Release(context.Background(), spawnTask(t, x)); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		x.reconcile()
		for _, m := range x.e.St.OpenMessages() {
			if m.Kind == state.MsgIdle {
				x.e.Ack(m.ID)
			}
		}
		x.c.add(x.e.Cfg.Timing.Remind.Duration + time.Second)
	}
	if all, _ := idleMsgs(x); len(all) != 1 {
		t.Fatalf("%d IDLE messages for one unchanged set of reasons", len(all))
	}
	x.e.Pause(true)
	x.reconcile()
	if all, _ := idleMsgs(x); len(all) != 2 {
		t.Fatalf("reasons changed: %d IDLE", len(all))
	}
	x.e.Pause(false)
	x.reconcile()
	if all, _ := idleMsgs(x); len(all) != 2 {
		t.Fatalf("reasons changed back within the remind interval: %d IDLE", len(all))
	}
	x.e.Pause(true)
	x.reconcile()
	all, open := idleMsgs(x)
	if len(all) != 2 || len(open) != 1 || !strings.Contains(open[0].Text, "paused") {
		t.Fatalf("reasons changed: %d IDLE, open %v", len(all), open)
	}
	x.e.Pause(false)
	x.c.add(x.e.Cfg.Timing.Remind.Duration)
	x.reconcile()
	all, open = idleMsgs(x)
	if len(all) != 3 || len(open) != 1 || all[1].Resolution != "superseded" {
		t.Fatalf("pause lifted: %d IDLE, %d open, resolution %q", len(all), len(open), all[1].Resolution)
	}
	if _, err := x.e.Hold(context.Background(), "task-1", false, ""); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	if len(x.e.St.Agents) != 1 {
		t.Fatalf("unheld task: %d agents", len(x.e.St.Agents))
	}
	if _, open = idleMsgs(x); len(open) != 0 {
		t.Fatalf("a worker runs again, but the IDLE stays open: %s", open[0].Text)
	}
}

// A released task ends as it is: the resources its worker kept running on
// purpose stay, the coordinator is told, and no agent is sent to remove them.
func TestCloseEndsATaskAsItIs(t *testing.T) {
	x := newHarness(t, nil)
	ctx := context.Background()
	agent := spawnTask(t, x)
	rec := x.e.resourceRecord(agent)
	if err := os.MkdirAll(filepath.Dir(rec), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rec, []byte("- demo server, pid 4242\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := x.e.Close(ctx, "task-1", "result is in the report"); err == nil || !strings.Contains(err.Error(), "sup release "+agent) {
		t.Fatalf("closed with its worker still there: %v", err)
	}
	if _, err := x.e.Release(ctx, agent); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	x.reconcile()
	if _, open := idleMsgs(x); len(open) != 1 {
		t.Fatalf("held task: %d open IDLE", len(open))
	}
	if _, err := x.e.Close(ctx, "task-1", "result is in the report"); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	x.reconcile()
	it := x.e.St.Items["task-1"]
	if it.Phase != state.PhaseDone || it.Held || it.LeftoverSweep || len(x.e.St.Agents) != 0 {
		t.Fatalf("phase %s held %v sweep %v agents %d", it.Phase, it.Held, it.LeftoverSweep, len(x.e.St.Agents))
	}
	if !hasMsg(x, state.MsgFYI, "recorded resources that are still there") {
		t.Fatal("coordinator not told what stays")
	}
	if _, open := idleMsgs(x); len(open) != 0 {
		t.Fatalf("closed task still idles the team: %v", open[0].Text)
	}
	if _, err := x.e.Close(ctx, "task-1", ""); err == nil {
		t.Fatal("closed twice")
	}
	x.tr.issues["3"] = &tracker.Issue{Key: "3", State: "open"}
	x.reconcile()
	if _, err := x.e.Close(ctx, "issue-3", ""); err == nil || !strings.Contains(err.Error(), "tracker") {
		t.Fatalf("issue closed by sup close: %v", err)
	}
}

// A parking label leaves a held issue nobody works on alone, like one that
// never started: no IDLE for it, and it is listed with what is left alone.
func TestParkLabelOnAHeldIssue(t *testing.T) {
	x := newHarness(t, nil)
	ctx := context.Background()
	x.tr.issues["41"] = &tracker.Issue{Key: "41", State: "open"}
	x.reconcile()
	if _, err := x.e.Hold(ctx, "issue-41", true, "held by coordinator"); err != nil {
		t.Fatal(err)
	}
	x.tr.issues["41"].Labels = []string{"backlog"}
	x.reconcile()
	if _, open := idleMsgs(x); len(open) != 0 {
		t.Fatal("a worker is still on it, yet the team is idle")
	}
	if c := x.e.lastOpen[0].Class; c != openHeld {
		t.Fatalf("labelled while worked on: class %s", c)
	}
	if _, err := x.e.Release(ctx, "tm-dev-1"); err != nil {
		t.Fatal(err)
	}
	x.e.Wait()
	x.reconcile()
	if all, _ := idleMsgs(x); len(all) != 0 {
		t.Fatalf("parked issue idles the team: %s", all[0].Text)
	}
	if !hasMsg(x, state.MsgFYI, "#41 (label `backlog`, held)") {
		t.Fatal("parked issue not listed with what is left alone")
	}
	if it := x.e.St.Items["issue-41"]; !it.Active() || !it.Held {
		t.Fatal("parking changed the item")
	}
	x.tr.issues["41"].Labels = nil
	x.reconcile()
	if _, open := idleMsgs(x); len(open) != 1 {
		t.Fatal("label taken off, but the held issue is not reported")
	}
}

// Capacity that comes and goes changes the reasons on every turn; the IDLE
// still goes out at most once per remind interval.
func TestIdleWhileCapacityFlaps(t *testing.T) {
	x := newHarness(t, nil)
	if _, err := x.e.Release(context.Background(), spawnTask(t, x)); err != nil {
		t.Fatal(err)
	}
	free := x.e.Sample
	busy := func() (capacity.Sample, error) {
		return capacity.Sample{NCPU: 8, Load1: 40, LoadRatio: 5, MemTotalMB: 32000, MemAvailMB: 100, MemUsed: 0.99}, nil
	}
	for i := range 120 {
		x.e.Sample = free
		if i%2 == 1 {
			x.e.Sample = busy
		}
		x.reconcile()
		x.c.add(time.Minute)
	}
	if all, _ := idleMsgs(x); len(all) != 1 {
		t.Fatalf("%d IDLE messages in two hours while capacity came and went", len(all))
	}
}

// Dropping an acceptance round that reached qa_max_rounds, as its FAILED
// says, ends it: no new round starts until new issues arm acceptance again.
func TestCloseAQARoundOverTheLimit(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.QAFull, c.Policy.QAMaxRounds = true, 2 })
	x.e.mu.Lock()
	x.e.qaTrack(qaAll).Rounds = 2
	it := x.e.newQA(qaAll, "", false)
	x.e.mu.Unlock()
	if !it.Held || !hasMsg(x, state.MsgFailed, "sup close "+it.ID) {
		t.Fatalf("round over the limit: held %v", it.Held)
	}
	if _, err := x.e.Close(context.Background(), it.ID, "the human dropped it"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		x.reconcile()
		x.c.add(time.Hour)
	}
	for _, o := range x.e.St.Items {
		if o.QATarget != "" && o.ID != it.ID {
			t.Fatalf("a new round started: %s", o.ID)
		}
	}
	if it.Phase != state.PhaseDone {
		t.Fatalf("phase %s", it.Phase)
	}
}
