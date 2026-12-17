package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

// designIssue dispatches issue 5 (label UI) to the designer tm-des-1.
func designIssue(t *testing.T, x *harness) *state.Item {
	t.Helper()
	x.tr.issues["5"] = &tracker.Issue{Key: "5", Title: "Redo the login screen", State: "open", Labels: []string{"UI"}}
	x.reconcile()
	it := x.e.St.Items["issue-5"]
	if it == nil || it.Role != "designer" || it.Worker != "tm-des-1" {
		t.Fatalf("designer not dispatched: %+v", it)
	}
	return it
}

func pickAsks(x *harness, itemID string) []*state.Message {
	var out []*state.Message
	for _, m := range x.e.St.OpenMessages() {
		if m.ItemID == itemID && strings.HasPrefix(m.Text, pickAsk) {
			out = append(out, m)
		}
	}
	return out
}

func (x *harness) pick(t *testing.T, key, text string, again bool) string {
	t.Helper()
	out, err := x.e.Pick(context.Background(), key, text, again)
	if err != nil {
		t.Fatalf("pick %s: %v", key, err)
	}
	return out
}

// A designer posts options and goes; nothing more happens until the human's
// pick comes back through sup pick (not sup answer); then a new designer
// builds that direction and its reviewer checks the PR against it.
func TestDesignerOptionsWaitForTheHumansPick(t *testing.T) {
	x := newHarness(t, nil)
	it := designIssue(t, x)
	first := x.h.lastPrompt("tm-des-1")
	mustContain(t, first, "A human picks the design direction first. Do not implement anything or open a PR yet.")
	mustContain(t, first, "Save every image under "+x.e.Cfg.RunDir()+"/tm-des-1-shots/options/ (the before ones under "+x.e.Cfg.RunDir()+"/tm-des-1-shots/before/), and never delete or empty anything there.")
	// a prototype goes where the supervisor cleans up, not /tmp or a directory the designer must delete
	mustContain(t, first, "prototype built in a new directory of your scratch, `mktemp -d \"$SUP_SCRATCH/proto.XXXX\"`")
	// released right after the options, with no cleanup phase
	mustContain(t, first, "Stop the servers and browsers you started, by the PID or name you recorded (protocol rule 3): nobody cleans up after this run.")
	if strings.Contains(first, "outside your worktree)") {
		t.Fatal("the prototype's place is left open")
	}
	if strings.Contains(first, "When the PR is open, run `sup report pr") {
		t.Fatalf("the options round is told to open a PR:\n%s", first)
	}

	x.report(t, "tm-des-1", EvOptions, 0, "options: http://t/issues/5#c1 A calm B bold")
	if it.Phase != state.PhaseChoosing || it.Worker != "" || x.e.St.Agents["tm-des-1"] != nil {
		t.Fatalf("after options: phase %s worker %q agents %v", it.Phase, it.Worker, x.e.St.Agents)
	}
	asks := pickAsks(x, it.ID)
	if len(asks) != 1 || !asks[0].NeedsReply || !strings.Contains(asks[0].Text, "Never pick yourself") {
		t.Fatalf("pick not asked: %+v", asks)
	}
	if len(x.h.notes) == 0 || !strings.Contains(x.h.notes[len(x.h.notes)-1], "pick a design direction") {
		t.Fatalf("human not notified: %v", x.h.notes)
	}
	told := len(x.h.notes)
	x.reconcile()
	x.reconcile()
	if len(x.h.notes) != told {
		t.Fatalf("told again right away: %v", x.h.notes[told:])
	}
	if it.Worker != "" || it.Reviewer != "" || it.Phase != state.PhaseChoosing {
		t.Fatalf("moved without a pick: phase %s worker %q reviewer %q", it.Phase, it.Worker, it.Reviewer)
	}
	if _, err := x.e.Answer(context.Background(), asks[0].ID, "B"); err == nil || !strings.Contains(err.Error(), "sup pick") {
		t.Fatalf("answer settled the pick: %v", err)
	}

	x.pick(t, it.ID, "B, with the logo smaller", false)
	if len(pickAsks(x, it.ID)) != 0 || it.Direction != "B, with the logo smaller" {
		t.Fatalf("pick not recorded: %q asks %v", it.Direction, pickAsks(x, it.ID))
	}
	x.reconcile()
	if it.Worker != "tm-des-2" {
		t.Fatalf("no designer builds the pick: worker %q phase %s", it.Worker, it.Phase)
	}
	build := x.h.lastPrompt("tm-des-2")
	mustContain(t, build, "The human picked this design direction: B, with the logo smaller")
	mustContain(t, build, "When the PR is open, run `sup report pr")
	mustContain(t, build, "only made design options, so there is no progress to continue")
	if strings.Contains(build, "continue from there") {
		t.Fatalf("the build is told to continue the options round:\n%s", build)
	}
	if strings.Contains(build, "Do not implement anything") {
		t.Fatalf("the build is told to make options again:\n%s", build)
	}

	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-5"}
	x.report(t, "tm-des-2", EvPR, 10, "built B")
	x.reconcile()
	if it.Reviewer == "" {
		t.Fatalf("picked PR not reviewed: phase %s", it.Phase)
	}
	rp := x.h.lastPrompt(it.Reviewer)
	mustContain(t, rp, "The human picked this design direction: B, with the logo smaller")
	mustContain(t, rp, "Compare the PR's after screenshots with the picked one")
}

// --again before a PR: a new options round, told what the human wants.
func TestPickAgainMakesNewOptions(t *testing.T) {
	x := newHarness(t, nil)
	it := designIssue(t, x)
	x.report(t, "tm-des-1", EvOptions, 0, "A, B")
	x.pick(t, it.ID, "both too busy; try something plainer", true)
	x.reconcile()
	if it.Worker != "tm-des-2" || it.Direction != "" {
		t.Fatalf("worker %q direction %q", it.Worker, it.Direction)
	}
	p := x.h.lastPrompt("tm-des-2")
	mustContain(t, p, "Do not implement anything or open a PR yet")
	mustContain(t, p, "wants a new round: both too busy; try something plainer")
	x.report(t, "tm-des-2", EvOptions, 0, "C, D")
	if it.Phase != state.PhaseChoosing || len(pickAsks(x, it.ID)) != 1 {
		t.Fatalf("second round not asked: phase %s asks %d", it.Phase, len(pickAsks(x, it.ID)))
	}
}

// A designer that opens a PR without options, or a PR changed after --again,
// is not reviewed until the human picks it.
func TestPRWithoutPickWaitsForTheHuman(t *testing.T) {
	x := newHarness(t, nil)
	it := designIssue(t, x)
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-5", HeadSHA: "a1"}
	mustContain(t, x.report(t, "tm-des-1", EvPR, 10, "did it my way"), "A human picks the design direction before it is reviewed")
	if it.Phase != state.PhaseChoosing || it.PR != 10 || x.e.St.Agents["tm-des-1"] != nil {
		t.Fatalf("phase %s pr %d agents %v", it.Phase, it.PR, x.e.St.Agents)
	}
	x.reconcile()
	if it.Reviewer != "" {
		t.Fatal("reviewed before the human picked")
	}

	x.pick(t, it.ID, "the header is too big", true)
	if it.Phase != state.PhaseFixing {
		t.Fatalf("phase %s", it.Phase)
	}
	x.reconcile()
	if it.Worker == "" {
		t.Fatal("nobody changes the PR")
	}
	p := x.h.lastPrompt(it.Worker)
	mustContain(t, p, "wants changes:\nthe header is too big")
	mustContain(t, p, "show the new after screenshots in it as images")
	if _, err := x.e.Report(context.Background(), it.Worker, EvOptions, 0, "A B"); err == nil {
		t.Fatal("options accepted for an item that has a PR")
	}
	x.tr.prs[10].HeadSHA = "b2"
	mustContain(t, x.report(t, it.Worker, EvPushed, 10, "smaller header"), "The human looks at it again")
	x.reconcile()
	if it.Phase != state.PhaseChoosing || it.Reviewer != "" {
		t.Fatalf("changed PR reviewed before the human looked: phase %s reviewer %q", it.Phase, it.Reviewer)
	}

	x.pick(t, it.ID, "as it is now", false)
	x.reconcile()
	if it.Reviewer == "" || it.Phase != state.PhaseReviewing {
		t.Fatalf("picked PR not reviewed: phase %s reviewer %q", it.Phase, it.Reviewer)
	}
}

// A PR that waits for a reviewer with no pick (adopted, or opened before
// pick_direction applied) waits for the human instead.
func TestPRWaitingForReviewWaitsForPick(t *testing.T) {
	x := newHarness(t, nil)
	it := designIssue(t, x)
	x.e.mu.Lock()
	x.e.release(context.Background(), x.e.St.Agents["tm-des-1"], "test")
	it.PR, it.Phase = 10, state.PhasePROpen
	x.e.mu.Unlock()
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-5"}
	x.reconcile()
	if it.Phase != state.PhaseChoosing || it.Reviewer != "" || len(pickAsks(x, it.ID)) != 1 {
		t.Fatalf("phase %s reviewer %q asks %d", it.Phase, it.Reviewer, len(pickAsks(x, it.ID)))
	}
	mustContain(t, pickAsks(x, it.ID)[0].Text, "Its before/after screenshots are the option")
}

// A review that began before pick_direction applied to the item runs on:
// the worker's fixes go to that reviewer.
func TestReviewUnderWayRunsOn(t *testing.T) {
	off := false
	x := newHarness(t, func(c *config.Config) { c.Roles["designer"] = config.RoleConf{PickDirection: &off} })
	it := designIssue(t, x)
	if strings.Contains(x.h.lastPrompt("tm-des-1"), "A human picks the design direction") {
		t.Fatal("options asked with pick_direction off")
	}
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-5", HeadSHA: "a1"}
	x.report(t, "tm-des-1", EvPR, 10, "done")
	x.reconcile()
	rv := it.Reviewer
	if rv == "" {
		t.Fatal("not reviewed with pick_direction off")
	}
	x.report(t, rv, EvFindings, 10, "P1x1\n1. [P1] a.css:1 contrast")
	on := true
	x.e.Cfg.Roles["designer"] = config.RoleConf{PickDirection: &on}
	x.tr.prs[10].HeadSHA = "b2"
	x.report(t, "tm-des-1", EvPushed, 10, "contrast fixed")
	if it.Phase != state.PhaseReviewing || it.Reviewer != rv {
		t.Fatalf("review under way stopped: phase %s reviewer %q", it.Phase, it.Reviewer)
	}
}

// Picked before any options: the designer builds it straight away.
func TestPickBeforeOptions(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.AutoDispatch = false })
	x.tr.issues["5"] = &tracker.Issue{Key: "5", State: "open", Labels: []string{"UI"}}
	x.reconcile()
	it := x.e.St.Items["issue-5"]
	if it == nil || it.Worker != "" {
		t.Fatalf("setup: %+v", it)
	}
	x.pick(t, "5", "as the issue describes", false)
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "designer", Issue: "5"}); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	p := x.h.lastPrompt(it.Worker)
	mustContain(t, p, "The human gave this design direction (there were no options): as the issue describes")
	if strings.Contains(p, "The options are on the issue") {
		t.Fatalf("pointed at options that were never made:\n%s", p)
	}
	if strings.Contains(p, "Do not implement anything") {
		t.Fatalf("options asked after the pick:\n%s", p)
	}
	if _, err := x.e.Report(context.Background(), it.Worker, EvOptions, 0, "A B"); err == nil {
		t.Fatal("options accepted after the pick")
	}
}

func TestPickRefusals(t *testing.T) {
	x := newHarness(t, nil)
	it := designIssue(t, x)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	x.reconcile()
	for _, c := range []struct {
		key, text string
		again     bool
		want      string
	}{
		{"1", "A", false, "does not pick a direction"},
		{it.ID, "", false, "say what the human picked"},
		{it.ID, "plainer", true, "does not wait for a pick"},
		{"99", "A", false, "no item"},
	} {
		if _, err := x.e.Pick(context.Background(), c.key, c.text, c.again); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("pick %s %q again=%v: %v", c.key, c.text, c.again, err)
		}
	}
	if _, err := x.e.Report(context.Background(), "tm-dev-1", EvOptions, 0, "A B"); err == nil {
		t.Error("a coder reported options")
	}
}

// Waiting for the human is not "stuck" while the question is open; once it
// is closed without a pick, the coordinator is told to bring it to the human.
func TestChoosingIsNotStuck(t *testing.T) {
	x := newHarness(t, nil)
	it := designIssue(t, x)
	x.report(t, "tm-des-1", EvOptions, 0, "A B")
	for range 3 {
		x.c.add(x.e.Cfg.Timing.IdleGrace.Duration * 10)
		x.reconcile()
	}
	for _, m := range x.e.St.OpenMessages() {
		if m.Kind == state.MsgStalled {
			t.Fatalf("waiting for the human reported as stuck: %s", m.Text)
		}
	}
	ask := pickAsks(x, it.ID)[0]
	if !ask.Escalated {
		t.Fatal("the pick is not marked as the human's")
	}
	if _, err := x.e.Ack(ask.ID); err == nil {
		t.Fatal("ack settled the pick")
	}
	if _, err := x.e.Hold(context.Background(), it.ID, false, ""); err != nil || !ask.Closed.IsZero() {
		t.Fatalf("unhold settled the pick (err %v)", err)
	}
	reminded := false
	for _, n := range x.h.notes {
		reminded = reminded || strings.Contains(n, "escalation(s) waiting for you")
	}
	if !reminded {
		t.Fatalf("the human is not reminded of the pick: %v", x.h.notes)
	}
	ask.Closed = x.c.t // (closed some other way, e.g. by an older sup)
	for range 3 {
		x.c.add(x.e.Cfg.Timing.IdleGrace.Duration * 10)
		x.reconcile()
	}
	found := false
	for _, m := range x.e.St.OpenMessages() {
		found = found || m.Kind == state.MsgStalled && strings.Contains(m.Text, "waits for a human to pick its design direction")
	}
	if !found {
		t.Fatal("a pick nobody asks for any more is not brought up")
	}
}

// While it waits for the pick, sup spawn does not move it on, and needs()
// lists no reviewer for a PR without a pick whatever its phase says.
func TestNothingStartsWithoutPick(t *testing.T) {
	x := newHarness(t, nil)
	it := designIssue(t, x)
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-5"}
	x.report(t, "tm-des-1", EvPR, 10, "x")
	for _, r := range []SpawnReq{{Role: "designer", Issue: "5"}, {Role: "reviewer", PR: 10}, {Role: "designer", PR: 10}} {
		if _, err := x.e.Spawn(context.Background(), r); err == nil || !strings.Contains(err.Error(), "sup pick") {
			t.Errorf("spawn %+v: %v", r, err)
		}
	}
	x.e.mu.Lock()
	it.Phase = state.PhasePROpen
	for _, nd := range x.e.needs() {
		if nd.it == it {
			t.Errorf("need listed without a pick: %+v", nd)
		}
	}
	it.Phase = state.PhaseChoosing
	x.e.mu.Unlock()
	x.reconcile()
	for _, o := range x.e.lastOpen {
		if o.Key == "5" && o.Why != "waits for a human to pick its design direction" {
			t.Errorf("open issue 5: %+v", o)
		}
	}
}

// pick_direction where it cannot apply is warned about.
func TestPickDirectionWarnedWhereItDoesNothing(t *testing.T) {
	on := true
	x := newHarness(t, func(c *config.Config) {
		for _, r := range []string{"default", "researcher", "writer"} {
			c.Roles[r] = config.RoleConf{PickDirection: &on}
		}
	})
	w := strings.Join(x.e.Status().ConfigWarn, "\n")
	for _, r := range []string{"default", "researcher"} {
		mustContain(t, w, "[roles."+r+"] pick_direction does nothing")
	}
	if strings.Contains(w, "[roles.writer] pick_direction") {
		t.Fatalf("writer ships through a PR, yet warned:\n%s", w)
	}
}

// Days of waiting for the human keep the claim: our heartbeat says
// "choosing", and a claim that says so is not flagged as abandoned.
func TestChoosingKeepsTheClaim(t *testing.T) {
	x := newHarness(t, nil)
	ct := withClaims(x)
	it := designIssue(t, x)
	x.report(t, "tm-des-1", EvOptions, 0, "A B")
	for range 2 * 24 * 6 {
		x.c.add(10 * time.Minute)
		x.reconcile()
	}
	o, _ := tracker.Owner(ct.claims("issue", "5"), tracker.WorkerRole)
	if o.Status != "choosing" || o.State != "active" || !o.BeatAt.Equal(x.c.t.UTC().Truncate(time.Second)) || it.Phase != state.PhaseChoosing {
		t.Fatalf("claim after two days: %+v (phase %s)", o, it.Phase)
	}

	y := newHarness(t, nil)
	cy := withClaims(y)
	y.tr.issues["1"] = &tracker.Issue{Key: "1", State: "open"}
	remote := tracker.Claim{Instance: "remote", Host: "mac-b", Team: "tm", Agent: "tm-des-5", Role: "designer", Session: "s5", State: "active",
		Beat: y.c.t.UTC().Format(time.RFC3339), Status: "choosing"}
	cy.add("issue", "1", "shaun", tracker.FormatClaim(remote))
	id := cy.nextID
	y.reconcile()
	for range 60 {
		y.c.add(10 * time.Minute)
		remote.Beat = y.c.t.UTC().Format(time.RFC3339)
		cy.EditComment(context.Background(), "issue", "1", id, tracker.FormatClaim(remote))
		y.reconcile()
	}
	for _, m := range y.e.St.OpenMessages() {
		if m.ItemID == "issue-1" && m.Kind == state.MsgQuestion {
			t.Fatalf("a remote item waiting for its human was flagged: %s", m.Text)
		}
	}
}

// Keeping the current design means closing the issue (and its PR): the
// item ends and the pick is no longer asked for. A PR such an item leaves
// open is never reviewed and merged as an external PR.
func TestClosingTheIssueKeepsTheDesign(t *testing.T) {
	x := newHarness(t, nil)
	it := designIssue(t, x)
	x.report(t, "tm-des-1", EvOptions, 0, "A B")
	x.tr.issues["5"].State = "closed"
	x.reconcile()
	if it.Active() || len(pickAsks(x, it.ID)) != 0 {
		t.Fatalf("after the issue closed: phase %s asks %d", it.Phase, len(pickAsks(x, it.ID)))
	}

	y := newHarness(t, func(c *config.Config) { c.Policy.ReviewExternalPRs = true })
	jt := designIssue(t, y)
	y.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-5"}
	y.report(t, "tm-des-1", EvPR, 10, "x")
	mustContain(t, pickAsks(y, jt.ID)[0].Text, "To keep the current design, close the issue and PR #10.")
	y.tr.issues["5"].State = "closed"
	y.tr.prs[10].State = "closed"
	y.reconcile() // the closed PR holds the item
	y.reconcile() // the closed issue retires it
	if jt.Active() || len(pickAsks(y, jt.ID)) != 0 {
		t.Fatalf("after the issue and PR closed: phase %s asks %d", jt.Phase, len(pickAsks(y, jt.ID)))
	}

	// finished some other way while its unpicked PR is still open
	y.tr.prs[11] = &tracker.PR{Number: 11, State: "open", HeadRef: "sup/issue-7"}
	y.e.St.Items["issue-7"] = &state.Item{ID: "issue-7", Kind: state.KindIssue, Key: "7", Role: "designer", Phase: state.PhaseDone, PR: 11}
	for range 2 {
		y.reconcile()
	}
	for _, i := range y.e.St.Items {
		if i.PR == 11 && i.Active() {
			t.Fatalf("the unpicked PR is handled as %s (%s)", i.ID, i.Phase)
		}
	}
	asked := 0
	for _, m := range y.e.St.OpenMessages() {
		if strings.Contains(m.Text, "Open PR #11 (branch sup/issue-7) holds a design for issue-7 that no human picked") {
			asked++
		}
	}
	if asked != 1 {
		t.Fatalf("asked %d times to close the unpicked PR", asked)
	}
}

// An ad-hoc designer task has no issue to post options on: it is built and
// reviewed as before.
func TestDesignTaskPicksNoDirection(t *testing.T) {
	x := newHarness(t, nil)
	if _, err := x.e.Spawn(context.Background(), SpawnReq{Role: "designer", Task: "tidy the footer spacing"}); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	var it *state.Item
	for _, i := range x.e.St.Items {
		if i.Kind == state.KindTask {
			it = i
		}
	}
	if it == nil || it.Worker == "" {
		t.Fatalf("task not started: %+v", it)
	}
	if p := x.h.lastPrompt(it.Worker); strings.Contains(p, "A human picks the design direction") {
		t.Fatalf("a task is asked for options:\n%s", p)
	}
	if _, err := x.e.Pick(context.Background(), it.ID, "A", false); err == nil {
		t.Fatal("a task took a pick")
	}
}

// Where the human cannot be notified, the coordinator is told to tell them
// and keeps being reminded; a pick on a held item says nothing starts yet;
// a reopened issue asks for a new pick.
func TestPickWhenTheHumanIsHardToReach(t *testing.T) {
	x := newHarness(t, nil)
	x.h.notifyErr = errors.New("toasts off")
	it := designIssue(t, x)
	x.report(t, "tm-des-1", EvOptions, 0, "A B")
	ask := pickAsks(x, it.ID)[0]
	if ask.Escalated || !strings.Contains(ask.Text, "tell them in your chat now") {
		t.Fatalf("unreachable human, ask: escalated=%v %q", ask.Escalated, ask.Text)
	}

	if _, err := x.e.Hold(context.Background(), it.ID, true, "wait"); err != nil {
		t.Fatal(err)
	}
	mustContain(t, x.pick(t, it.ID, "A", false), "It is on hold, so nothing starts until `sup unhold issue-5`.")

	x.e.mu.Lock()
	it.Phase, it.Closed, it.Held = state.PhaseDone, x.c.t, false
	x.e.mu.Unlock()
	x.c.add(time.Hour)
	x.reconcile()
	if it.Direction != "" || it.OptionsAt != 0 {
		t.Fatalf("reopened issue keeps the old pick %q", it.Direction)
	}
	mustContain(t, x.h.lastPrompt(it.Worker), "A human picks the design direction first")
}

// design-fix: a queued issue whose fix is spelled out goes to a designer
// that builds it without options, and nothing calls that a human's pick (not
// on the tracker, not to the reviewer). A label put on once a worker makes
// options does not skip them, and agents filing issues are not offered it.
func TestDesignFixLabelSkipsThePick(t *testing.T) {
	x := newHarness(t, nil)
	x.tr.issues["8"] = &tracker.Issue{Key: "8", State: "open", Labels: []string{config.FixLabel}}
	x.reconcile()
	it := x.e.St.Items["issue-8"]
	if it == nil || it.Role != "designer" || it.Worker == "" || !it.SpelledOut {
		t.Fatalf("design-fix issue not given to a designer: %+v", it)
	}
	notHuman := func(who, p string) {
		t.Helper()
		for _, bad := range []string{"The human picked", "picked by the human", "given by the human", "The options are on the issue", "Do not implement anything", config.FixLabel} {
			if strings.Contains(p, bad) {
				t.Fatalf("%s told %q:\n%s", who, bad, p)
			}
		}
	}
	p := x.h.lastPrompt(it.Worker)
	mustContain(t, p, "The issue spells out the fix: build exactly what it describes")
	notHuman("designer", p)
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-8"}
	x.report(t, it.Worker, EvPR, 10, "fixed")
	x.reconcile()
	if it.Reviewer == "" {
		t.Fatalf("spelled-out fix not reviewed: phase %s", it.Phase)
	}
	rp := x.h.lastPrompt(it.Reviewer)
	mustContain(t, rp, "with what the issue describes")
	notHuman("reviewer", rp)

	y := newHarness(t, nil)
	jt := designIssue(t, y)
	y.tr.issues["5"].Labels = append(y.tr.issues["5"].Labels, config.FixLabel)
	y.reconcile()
	if jt.Direction != "" || jt.SpelledOut {
		t.Fatalf("a label put on during the options round skipped them: %q", jt.Direction)
	}

	if rl := x.e.Cfg.Policy.RoleLabels(func(string) bool { return true }); strings.Contains(rl, config.FixLabel) {
		t.Fatalf("design-fix offered to agents filing issues: %s", rl)
	}
}
