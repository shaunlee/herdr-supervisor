package engine

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/state"
)

// A message the coordinator should get but that cannot go out leaves a
// trace: the reason in `sup status`, and one log line once it lasts.
func TestDeliveryHoldIsVisible(t *testing.T) {
	x := newHarness(t, nil)
	var buf bytes.Buffer
	x.e.Log = log.New(&buf, "", 0)
	x.h.setStatus("tm-coord", "working")
	x.e.mu.Lock()
	x.e.msg(state.MsgQuestion, "tm-dev-1", "", "which db?", true)
	x.e.mu.Unlock()
	x.poll()
	if s := x.e.Status(); !strings.Contains(s.DeliveryHold, `status is "working"`) || s.DeliveryHoldSince == nil {
		t.Fatalf("hold not in status: %q", s.DeliveryHold)
	}
	if strings.Contains(buf.String(), "delivery held") {
		t.Fatalf("a short hold was logged:\n%s", buf.String())
	}
	x.c.add(3 * time.Minute)
	x.poll()
	x.c.add(time.Minute)
	x.poll()
	if n := strings.Count(buf.String(), "coordinator delivery held"); n != 1 {
		t.Fatalf("hold logged %d times, want once:\n%s", n, buf.String())
	}
	// the coordinator disappears: a new reason is logged too
	x.h.mu.Lock()
	delete(x.h.agents, "tm-coord")
	x.h.mu.Unlock()
	x.poll()
	if s := x.e.Status(); !strings.Contains(s.DeliveryHold, "not found in herdr") {
		t.Fatalf("missing coordinator not in status: %q", s.DeliveryHold)
	}
	if !strings.Contains(buf.String(), `"tm-coord" not found in herdr`) {
		t.Fatalf("missing coordinator not logged:\n%s", buf.String())
	}
	// back and idle: delivered, the hold clears and the resumption is logged
	x.h.mu.Lock()
	x.h.agents["tm-coord"] = &herdr.Agent{Name: "tm-coord", Status: "idle", PaneID: "w1:p0"}
	x.h.mu.Unlock()
	for i := 0; i < 6 && x.h.promptCount("tm-coord") == 0; i++ {
		x.c.add(10 * time.Second)
		x.poll()
	}
	if x.h.promptCount("tm-coord") == 0 {
		t.Fatalf("not delivered once the coordinator was back; hold %q", x.e.Status().DeliveryHold)
	}
	if s := x.e.Status(); s.DeliveryHold != "" {
		t.Fatalf("hold not cleared after delivery: %q", s.DeliveryHold)
	}
	if !strings.Contains(buf.String(), "coordinator delivery resumed") {
		t.Fatalf("resumption not logged:\n%s", buf.String())
	}
}

// herdr lists the coordinator idle but refuses prompts to its name: the
// name is re-bound to the agent in its pane (same terminal) and the digest
// goes out; in a pane that now holds another terminal it is not.
func TestCoordinatorNameReboundWhenPromptRefused(t *testing.T) {
	for _, tc := range []struct {
		name, term string
		rebound    bool
	}{{"same terminal", "term-c", true}, {"pane reused", "term-other", false}} {
		t.Run(tc.name, func(t *testing.T) {
			x := newHarness(t, nil)
			var buf bytes.Buffer
			x.e.Log = log.New(&buf, "", 0)
			x.h.mu.Lock()
			x.h.agents["tm-coord"].TerminalID = "term-c"
			if x.h.panes == nil {
				x.h.panes = map[string]herdr.Pane{}
			}
			x.h.panes["w1:p0"] = herdr.Pane{PaneID: "w1:p0", TerminalID: tc.term}
			if x.h.notReady == nil {
				x.h.notReady = map[string]int{}
			}
			x.h.notReady["tm-coord"] = 1 // "not an active named agent"
			x.h.mu.Unlock()
			x.e.mu.Lock()
			x.e.msg(state.MsgQuestion, "tm-dev-1", "", "which db?", true)
			x.e.mu.Unlock()
			for i := 0; i < 6 && x.h.promptCount("tm-coord") == 0; i++ {
				x.c.add(10 * time.Second)
				x.poll()
			}
			got := x.h.promptCount("tm-coord") > 0 && strings.Contains(buf.String(), "re-bound")
			if got != tc.rebound {
				t.Fatalf("rebound=%v, want %v; prompts %d\n%s", got, tc.rebound, x.h.promptCount("tm-coord"), buf.String())
			}
			if !tc.rebound && !strings.Contains(buf.String(), "not re-binding") {
				t.Fatalf("refusal not logged:\n%s", buf.String())
			}
		})
	}
}
