package engine

import (
	"bytes"
	"log"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

func roleCount(x *harness, role string) int {
	n := 0
	for _, a := range x.e.St.Agents {
		if a.Role == role {
			n++
		}
	}
	return n
}

func agentOf(t *testing.T, x *harness, role string) string {
	t.Helper()
	for name, a := range x.e.St.Agents {
		if a.Role == role {
			return name
		}
	}
	t.Fatalf("no %s running", role)
	return ""
}

// [roles.<role>] max_agents caps the role's agents, reviewers (always in
// flight) included; a full role takes no slot from the others, and 0 is no cap.
func TestRoleCapGatesEveryNeed(t *testing.T) {
	x := newHarness(t, func(c *config.Config) {
		c.Limits.MaxAgents = 10
		c.Roles["coder"] = config.RoleConf{MaxAgents: 2}
		c.Roles["reviewer"] = config.RoleConf{MaxAgents: 1}
		c.Roles["writer"] = config.RoleConf{MaxAgents: 0}
	})
	for _, k := range []string{"1", "2", "3"} {
		openIssue(x, k)
	}
	openIssue(x, "4", "docs")
	openIssue(x, "5", "docs")
	x.reconcile()
	if c, w := roleCount(x, "coder"), roleCount(x, "writer"); c != 2 || w != 2 {
		t.Fatalf("coders %d (cap 2), writers %d (no cap)", c, w)
	}
	waiting := ""
	for _, it := range x.e.St.SortedItems() {
		if it.Role == "coder" && it.Worker == "" {
			waiting = it.ID
		}
	}
	if waiting == "" {
		t.Fatal("every coder issue has a worker")
	}

	n := 10
	for _, it := range x.e.St.SortedItems() {
		if it.Role == "coder" && it.Worker != "" {
			x.tr.prs[n] = &tracker.PR{Number: n, State: "open", HeadRef: "sup/" + it.ID}
			x.report(t, it.Worker, EvPR, n, "")
			n++
		}
	}
	x.reconcile()
	if r := roleCount(x, "reviewer"); r != 1 {
		t.Fatalf("reviewers %d, cap 1", r)
	}
	rev := agentOf(t, x, "reviewer")
	reviewed := x.e.St.Items[x.e.St.Agents[rev].ItemID]
	x.tr.prs[reviewed.PR].State = "merged"
	x.report(t, rev, EvMerged, reviewed.PR, "lgtm")
	x.reconcile()
	if r := roleCount(x, "reviewer"); r != 1 {
		t.Fatalf("the other PR's review did not start once the reviewer left: %d", r)
	}
	if it := x.e.St.Items[waiting]; it.Worker != "" {
		t.Fatalf("%s started while both coders are still on their items", waiting)
	}
	x.report(t, reviewed.Worker, EvCleaned, 0, "")
	x.reconcile()
	if it := x.e.St.Items[waiting]; it.Worker == "" || roleCount(x, "coder") != 2 {
		t.Fatalf("%s not started once a coder left: %+v", waiting, it)
	}
}

// Dependencies are read for queued issues that may start: a role at its
// cap does not use up the free slots, so another role's issue behind it
// is read and starts.
func TestRoleCapDoesNotStarveDependencyReads(t *testing.T) {
	x := newHarness(t, func(c *config.Config) {
		c.Limits.MaxAgents = 2
		c.Roles["coder"] = config.RoleConf{MaxAgents: 1}
	})
	withDeps(x)
	openIssue(x, "1")
	openIssue(x, "2")
	openIssue(x, "3", "docs")
	for range 3 {
		x.reconcile()
	}
	if c := roleCount(x, "coder"); c != 1 {
		t.Fatalf("coders %d, cap 1", c)
	}
	if it := x.e.St.Items["issue-3"]; it.Worker == "" || it.Phase != state.PhaseWorking {
		t.Fatalf("writer issue starved behind the capped coder issues: %+v", it)
	}
}

// A PR waiting for a reviewer slot is in line, not stuck: no stall notice
// for it, and it is not published as waiting for a machine slot.
func TestRoleCapWaitIsNotStuck(t *testing.T) {
	x := newHarness(t, func(c *config.Config) {
		c.Roles["reviewer"] = config.RoleConf{MaxAgents: 1}
	})
	openIssue(x, "1")
	openIssue(x, "2")
	x.reconcile()
	n := 10
	for _, it := range x.e.St.SortedItems() {
		x.tr.prs[n] = &tracker.PR{Number: n, State: "open", HeadRef: "sup/" + it.ID}
		x.report(t, it.Worker, EvPR, n, "")
		n++
	}
	x.reconcile()
	if r := roleCount(x, "reviewer"); r != 1 {
		t.Fatalf("reviewers %d, cap 1", r)
	}
	if p := x.e.TeamInfo().Pending; p != 0 {
		t.Fatalf("pending %d: the second review waits for its role, not for a slot", p)
	}
	for _, a := range x.e.St.Agents {
		a.Status = "idle"
	}
	for range 4 {
		x.c.add(5 * time.Minute)
		x.reconcile()
	}
	for _, m := range x.e.St.Messages {
		if m.Kind == state.MsgStalled {
			t.Fatalf("waiting for the reviewer cap reported as stuck: %s", m.Text)
		}
	}
}

// Coder and reviewer both capped at 1: a coder gone mid-review frees its
// slot to the next issue, whose coder then waits for the only reviewer.
// That reviewer's findings need a coder again; it rejoins over the cap,
// or each waits for the other for good.
func TestRoleCapRejoinDoesNotDeadlock(t *testing.T) {
	x := newHarness(t, func(c *config.Config) {
		c.Roles["coder"] = config.RoleConf{MaxAgents: 1}
		c.Roles["reviewer"] = config.RoleConf{MaxAgents: 1}
	})
	openIssue(x, "1")
	openIssue(x, "2")
	x.reconcile()
	one := x.e.St.Items["issue-1"]
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, one.Worker, EvPR, 10, "")
	x.reconcile()
	rev := one.Reviewer
	if rev == "" {
		t.Fatal("no reviewer")
	}
	delete(x.h.agents, one.Worker) // its pane is gone
	x.poll()
	x.reconcile()
	two := x.e.St.Items["issue-2"]
	if one.Worker != "" || two.Worker == "" {
		t.Fatalf("coder slot not passed on: #1 %q #2 %q", one.Worker, two.Worker)
	}
	x.tr.prs[11] = &tracker.PR{Number: 11, State: "open", HeadRef: "sup/issue-2"}
	x.report(t, two.Worker, EvPR, 11, "")
	x.report(t, rev, EvFindings, 10, "1. [P2] missing test")
	x.reconcile()
	if one.Worker == "" {
		t.Fatalf("deadlock: #1's reviewer waits for a coder, the only coder waits for a reviewer: %+v", one)
	}
	if two.Reviewer != "" {
		t.Fatal("second reviewer over the cap")
	}
}

// A queued issue behind its role's cap, dependencies not read yet, waits
// quietly (no question to the coordinator) and starts once the role frees.
func TestRoleCapQueuedIssueStartsWhenRoleFrees(t *testing.T) {
	x := newHarness(t, func(c *config.Config) {
		c.Roles["coder"] = config.RoleConf{MaxAgents: 1}
	})
	withDeps(x)
	openIssue(x, "1")
	openIssue(x, "2")
	x.reconcile()
	one, two := x.e.St.Items["issue-1"], x.e.St.Items["issue-2"]
	if one.Worker == "" || two.Worker != "" {
		t.Fatalf("cap 1: #1 %q #2 %q", one.Worker, two.Worker)
	}
	for range 8 {
		x.c.add(15 * time.Minute)
		x.reconcile()
	}
	for _, m := range x.e.St.OpenMessages() {
		if m.NeedsReply && m.ItemID == two.ID {
			t.Fatalf("asked about an issue that waits for its role: %s", m.Text)
		}
	}
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, one.Worker, EvPR, 10, "")
	x.reconcile()
	x.tr.prs[10].State = "merged"
	x.report(t, one.Reviewer, EvMerged, 10, "lgtm")
	x.report(t, one.Worker, EvCleaned, 0, "")
	x.reconcile()
	if two.Worker == "" {
		t.Fatalf("#2 not started once the coder left: %+v", two)
	}
}

// Status shows each role's agents against its cap: capped roles even when
// idle, uncapped ones only while they have agents, and what waits for a cap.
func TestRoleCapStatus(t *testing.T) {
	x := newHarness(t, func(c *config.Config) {
		c.Roles["coder"] = config.RoleConf{MaxAgents: 1}
		c.Roles["reviewer"] = config.RoleConf{MaxAgents: 2}
		c.Roles["default"] = config.RoleConf{Model: "sonnet"}
	})
	openIssue(x, "1")
	openIssue(x, "2")
	openIssue(x, "3")
	openIssue(x, "4", "docs")
	x.reconcile()
	got := x.e.Status().Roles
	want := []RoleUse{{Role: "coder", Running: 1, Max: 1, Waiting: 2}, {Role: "reviewer", Max: 2}, {Role: "writer", Running: 1}}
	if !slices.Equal(got, want) {
		t.Fatalf("roles %+v, want %+v", got, want)
	}
}

// A need held back by max_agents or the machine takes no role slot: a
// later need of the same role that may start without a new-item slot
// still starts.
func TestBudgetSlotWaitTakesNoRoleSlot(t *testing.T) {
	x := newHarness(t, func(c *config.Config) {
		c.Limits.MaxAgents = 1
		c.Roles["coder"] = config.RoleConf{MaxAgents: 2}
	})
	x.e.St.Agents["tm-dev-1"] = &state.Agent{Name: "tm-dev-1", Role: "coder"}
	sample, _ := x.e.Sample()
	b := x.e.budget(sample)
	queued := need{it: &state.Item{ID: "a"}, role: "coder", slot: "worker"}
	replacement := need{it: &state.Item{ID: "b"}, role: "coder", slot: "worker", inFlight: true}
	if w := b.admit(queued); w != waitSlot {
		t.Fatalf("new item with max_agents full: %v", w)
	}
	if w := b.admit(replacement); w != startNow {
		t.Fatalf("replacement held by a role slot nothing took: %v", w)
	}
	if w := b.admit(replacement); w != waitRole {
		t.Fatalf("third coder over cap 2: %v", w)
	}
}

// With dependencies read, queued issues behind a full role are not read,
// and status still counts them as waiting for the role.
func TestRoleCapStatusCountsUnreadIssues(t *testing.T) {
	x := newHarness(t, func(c *config.Config) {
		c.Roles["coder"] = config.RoleConf{MaxAgents: 1}
	})
	dt := withDeps(x)
	openIssue(x, "1")
	openIssue(x, "2")
	openIssue(x, "3")
	x.reconcile()
	x.reconcile()
	got := x.e.Status().Roles
	if want := []RoleUse{{Role: "coder", Running: 1, Max: 1, Waiting: 2}}; !slices.Equal(got, want) {
		t.Fatalf("roles %+v, want %+v", got, want)
	}
	if dt.reads != 1 {
		t.Fatalf("%d dependency reads; only #1 could start", dt.reads)
	}
}

// checkDeps spends reads on the budget dispatch uses: a replacement takes
// its role's slot first, so a queued issue of that role is not read.
func TestCheckDepsCountsReplacements(t *testing.T) {
	x := newHarness(t, func(c *config.Config) {
		c.Limits.MaxAgents = 2
		c.Roles["coder"] = config.RoleConf{MaxAgents: 2}
	})
	withDeps(x)
	openIssue(x, "1")
	openIssue(x, "2")
	openIssue(x, "3")
	x.reconcile()
	two, three := x.e.St.Items["issue-2"], x.e.St.Items["issue-3"]
	delete(x.h.agents, two.Worker) // gone before its PR: replaced once its dependencies are read again
	x.poll()
	x.reconcile()
	if two.Worker == "" {
		t.Fatalf("not replaced: %+v", two)
	}
	if !three.DepsAt.IsZero() || three.Worker != "" {
		t.Fatalf("#3 read although the replacement took the last coder slot: %+v", three)
	}
}

// [roles.default] and [roles.coordinator] max_agents cap nothing: status
// does not list them as roles, and the config warns.
func TestRoleCapOnDefaultIsWarned(t *testing.T) {
	x := newHarness(t, func(c *config.Config) {
		c.Roles["default"] = config.RoleConf{MaxAgents: 1}
		c.Roles["coordinator"] = config.RoleConf{MaxAgents: 1}
	})
	openIssue(x, "1")
	x.reconcile()
	s := x.e.Status()
	if want := []RoleUse{{Role: "coder", Running: 1}}; !slices.Equal(s.Roles, want) {
		t.Fatalf("roles %+v, want %+v", s.Roles, want)
	}
	for _, k := range []string{"default", "coordinator"} {
		if !slices.ContainsFunc(s.ConfigWarn, func(w string) bool { return strings.HasPrefix(w, "[roles."+k+"] max_agents caps nothing") }) {
			t.Errorf("no warning for [roles.%s]: %q", k, s.ConfigWarn)
		}
	}
}

// A role at its cap is logged when what waits for it changes, not on
// every pass.
func TestRoleCapLoggedOnChange(t *testing.T) {
	x := newHarness(t, func(c *config.Config) {
		c.Roles["coder"] = config.RoleConf{MaxAgents: 1}
	})
	var buf bytes.Buffer
	x.e.Log = log.New(&buf, "", 0)
	openIssue(x, "1")
	openIssue(x, "2")
	for range 3 {
		x.reconcile()
	}
	openIssue(x, "3")
	x.reconcile()
	x.reconcile()
	lines := strings.Count(buf.String(), "coder need(s) waiting")
	if lines != 2 {
		t.Fatalf("%d log lines, want 2 (1 waiting, then 2):\n%s", lines, buf.String())
	}
}

// Queued issues whose dependencies are not read yet wait for that read,
// not for a slot: with max_agents full they are not logged on every pass.
func TestUnreadIssuesNotLoggedAsSlotWaits(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Limits.MaxAgents = 1 })
	withDeps(x)
	var buf bytes.Buffer
	x.e.Log = log.New(&buf, "", 0)
	openIssue(x, "1")
	openIssue(x, "2")
	openIssue(x, "3")
	for range 4 {
		x.reconcile()
	}
	if n := strings.Count(buf.String(), "need(s) waiting (max_agents"); n != 0 {
		t.Fatalf("%d slot-wait lines for issues whose dependencies were never read:\n%s", n, buf.String())
	}
}
