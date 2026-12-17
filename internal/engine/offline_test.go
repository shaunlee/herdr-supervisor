package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

func countMsgs(e *Engine, kind string) int {
	n := 0
	for _, m := range e.St.Messages {
		if m.Kind == kind {
			n++
		}
	}
	return n
}

// Offline: hours away touch neither the tracker nor the agents; online
// re-checks, tells the cut-off agent to continue once, and nothing fires for
// the time spent away.
func TestOfflineQuietThenOnline(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it == nil || it.Worker != "tm-dev-1" {
		t.Fatalf("setup: %+v", it)
	}
	ctx := context.Background()
	mustContain(t, x.e.GoOffline(), "offline")
	if !x.e.Status().OfflineSince.Equal(x.c.now()) || !x.e.TeamInfo().Offline {
		t.Fatal("offline not shown in status / registry")
	}
	x.e.mu.Lock()
	x.e.msg(state.MsgFYI, "supervisor", "", "something for the coordinator", true) // queued meanwhile
	x.e.mu.Unlock()
	x.tr.issues["2"] = &tracker.Issue{Key: "2", State: "open"}
	lists, reads, edits := x.tr.lists, ct.reads, ct.edits
	devPrompts, coordPrompts := len(x.h.prompts["tm-dev-1"]), len(x.h.prompts["tm-coord"])
	stalled := countMsgs(x.e, state.MsgStalled)
	for i := 0; i < 40; i++ { // 10h, the dev agent idle the whole time
		x.c.add(15 * time.Minute)
		x.poll()
		x.reconcile()
	}
	if x.tr.lists != lists || ct.reads != reads || ct.edits != edits {
		t.Fatalf("network used offline: lists %d→%d, comment reads %d→%d, edits %d→%d", lists, x.tr.lists, reads, ct.reads, edits, ct.edits)
	}
	if n := len(x.h.prompts["tm-dev-1"]); n != devPrompts {
		t.Fatalf("agent prodded offline: %q", x.h.prompts["tm-dev-1"][devPrompts:])
	}
	if n := len(x.h.prompts["tm-coord"]); n != coordPrompts {
		t.Fatal("coordinator got deliveries offline")
	}
	if countMsgs(x.e, state.MsgStalled) != stalled || x.e.St.Agents["tm-dev-2"] != nil {
		t.Fatal("stall alerts or dispatch offline")
	}

	out, err := x.e.GoOnline(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, out, "1 agent(s) told to continue")
	mustContain(t, out, "offline for 10h0m")
	got := x.h.prompts["tm-dev-1"][devPrompts:]
	if len(got) != 1 || !strings.Contains(got[0], "The network is back") {
		t.Fatalf("resume prompt: %q", got)
	}
	if x.tr.lists == lists || ct.reads == reads {
		t.Fatal("online did not re-check the tracker / ownership")
	}
	// nothing fires for the 10h away
	x.poll()
	x.reconcile()
	if n := len(x.h.prompts["tm-dev-1"]); n != devPrompts+1 || countMsgs(x.e, state.MsgStalled) != stalled {
		t.Fatalf("watchdogs fired right after online: prompts %q", x.h.prompts["tm-dev-1"][devPrompts:])
	}
	x.c.add(10 * time.Second) // the coordinator's screen must stay still before a delivery
	x.poll()
	if len(x.h.prompts["tm-coord"]) == coordPrompts {
		t.Fatal("held question not delivered after online")
	}
	if x.e.St.Agents["tm-dev-2"] == nil {
		t.Fatal("dispatch did not resume")
	}
}

// Online refuses while the tracker is still unreachable (stays quiet), unless forced.
func TestOnlineNeedsTracker(t *testing.T) {
	x := newHarness(t, nil)
	x.e.GoOffline()
	x.tr.listErr = errors.New("dial tcp: no route to host")
	if _, err := x.e.GoOnline(context.Background(), false); err == nil || !strings.Contains(err.Error(), "still offline") {
		t.Fatalf("online with the tracker down: %v", err)
	}
	if !x.e.IsOffline() || x.e.resuming {
		t.Fatal("left offline mode on a failed online")
	}
	out, err := x.e.GoOnline(context.Background(), true)
	if err != nil || x.e.IsOffline() {
		t.Fatalf("forced online: %v", err)
	}
	mustContain(t, out, "still not reachable")
}

// An item another supervisor took over while this one was away: its agent is
// released, not told to continue.
func TestOnlineTakeoverReleasesInsteadOfPrompting(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if it.Worker != "tm-dev-1" {
		t.Fatalf("setup: %+v", it)
	}
	x.h.setStatus("tm-dev-1", "idle")
	x.poll()
	x.e.GoOffline()
	x.c.add(3 * time.Hour)
	tk := tracker.Claim{Instance: "other", Host: "mac-b", Team: "tm", Agent: "tm-dev-7", Role: "coder", Session: "s7", State: "active", Supersedes: x.e.St.Instance}
	ct.add("issue", "1", "shaun", tracker.FormatClaim(tk))
	before := len(x.h.prompts["tm-dev-1"])
	out, err := x.e.GoOnline(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, out, "0 agent(s) told to continue")
	if x.e.St.Agents["tm-dev-1"] != nil || it.Foreign == nil {
		t.Fatalf("taken-over item kept its worker: foreign %+v", it.Foreign)
	}
	for _, p := range x.h.prompts["tm-dev-1"][before:] {
		if strings.Contains(p, "network is back") {
			t.Fatal("worker of a taken-over item told to continue")
		}
	}
}

// The offline flag holds across a daemon restart: the first reconcile stays quiet.
func TestOfflinePersistsAndRestarts(t *testing.T) {
	x := newHarness(t, nil)
	x.e.GoOffline()
	x.e.GoOffline() // idempotent
	if !x.e.St.Offline {
		t.Fatal("not offline")
	}
	lists := x.tr.lists
	x.e.Reconcile(context.Background()) // what a restarted daemon runs first
	if x.tr.lists != lists {
		t.Fatal("tracker read by the first reconcile of an offline team")
	}
	if out, _ := x.e.GoOnline(context.Background(), false); !strings.Contains(out, "online") {
		t.Fatal(out)
	}
	if out, _ := x.e.GoOnline(context.Background(), false); !strings.Contains(out, "not offline") {
		t.Fatal(out)
	}
}

// Owner unreadable at online (claims read fails, or forced with the tracker
// down): the agent is not told to continue, and the result says so.
func TestOnlineUnverifiedOwnerNotPrompted(t *testing.T) {
	for _, force := range []bool{false, true} {
		x := newHarness(t, nil)
		ct := withClaims(x)
		x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
		x.reconcile()
		if x.e.St.Items["issue-1"].Worker != "tm-dev-1" {
			t.Fatal("setup")
		}
		x.h.setStatus("tm-dev-1", "idle") // stopped: the network went away
		x.poll()
		x.e.GoOffline()
		x.c.add(time.Hour)
		ct.readErr = errors.New("comments: timeout")
		if force {
			x.tr.listErr = errors.New("no route to host")
		}
		before := len(x.h.prompts["tm-dev-1"])
		out, err := x.e.GoOnline(context.Background(), force)
		if err != nil {
			t.Fatal(err)
		}
		mustContain(t, out, "1 agent(s) were NOT told to continue")
		mustContain(t, out, "0 agent(s) told to continue")
		if n := len(x.h.prompts["tm-dev-1"]); n != before {
			t.Fatalf("force=%v: unverified item's agent prompted: %q", force, x.h.prompts["tm-dev-1"][before:])
		}
	}
}

// While `sup online` runs its own checks, the run loop's are held back (so it
// cannot take them and leave online with nothing verified).
func TestRunLoopChecksWaitForOnline(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	x.e.mu.Lock()
	x.e.resuming = true
	for _, it := range x.e.St.Items {
		it.OwnerChecked, it.LastBeat = time.Time{}, time.Time{}
	}
	x.e.mu.Unlock()
	reads, edits := ct.reads, ct.edits
	x.e.ClaimChecks(context.Background())
	x.e.Heartbeats(context.Background())
	if ct.reads != reads || ct.edits != edits {
		t.Fatal("run-loop claim checks / heartbeats ran during online")
	}
}
