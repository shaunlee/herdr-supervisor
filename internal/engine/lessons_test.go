package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

func factKinds(b *state.Book, item string) map[string]int {
	out := map[string]int{}
	for _, f := range b.Facts {
		if f.Item == item {
			out[f.Kind] = f.Count
		}
	}
	return out
}

// A clean item leaves no facts; trouble on one leaves one per kind, counted.
func TestTroubleBecomesFacts(t *testing.T) {
	x := newHarness(t, noFullQA)
	ctx := context.Background()
	x.tr.issues["1"] = &tracker.Issue{Key: "1", Title: "clean", State: "open"}
	x.reconcile()
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, "tm-dev-1", EvPR, 10, "done")
	x.reconcile()
	x.report(t, "tm-rev-1", EvFindings, 10, "1. [P2] a nit")
	x.report(t, "tm-dev-1", EvPushed, 10, "fixed")
	x.tr.prs[10].State = "merged"
	x.report(t, "tm-rev-1", EvMerged, 10, "lgtm")
	x.report(t, "tm-dev-1", EvCleaned, 0, "nothing")
	if len(x.e.Book.Facts) != 0 {
		t.Fatalf("a clean item left facts: %+v", x.e.Book.Facts)
	}

	x.tr.issues["2"] = &tracker.Issue{Key: "2", Title: "rough", State: "open"}
	x.reconcile()
	dev := x.e.St.Items["issue-2"].Worker
	// the agent's mistake counts, twice as one fact
	for range 2 {
		if _, err := x.e.Report(ctx, dev, EvPR, 0, "no number"); err == nil {
			t.Fatal("pr without a number accepted")
		}
	}
	// the supervisor not being able to check is no fact
	x.e.GoOffline()
	if _, err := x.e.Report(ctx, dev, EvPR, 11, "offline"); err == nil {
		t.Fatal("accepted offline")
	}
	if _, err := x.e.GoOnline(ctx, true); err != nil {
		t.Fatal(err)
	}
	x.tr.prs[11] = &tracker.PR{Number: 11, State: "open", HeadRef: "sup/issue-2"}
	if _, err := x.e.Report(ctx, dev, EvPR, 11, "pr"); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	rev := x.e.St.Items["issue-2"].Reviewer
	for round := 1; round <= 3; round++ {
		x.report(t, rev, EvFindings, 11, "1. [P1] broken\n2. [P2] nit")
		x.report(t, dev, EvPushed, 11, "fixed")
		x.tr.prs[11].HeadSHA = strings.Repeat("a", round)
	}
	got := factKinds(x.e.Book, "issue-2")
	if got[state.FactRefused] != 2 || got[state.FactFindings] != 3 || got[state.FactLongReview] != 1 || len(got) != 3 {
		t.Fatalf("facts of issue-2: %v (%+v)", got, x.e.Book.Facts)
	}
	for _, f := range x.e.Book.Facts {
		if f.Kind == state.FactRefused && (f.Role != "coder" || strings.Contains(f.Text, "offline")) {
			t.Fatalf("refusal fact: %+v", f)
		}
	}
}

func seedFacts(x *harness, items ...string) {
	for _, it := range items {
		x.e.Book.Note(state.Fact{At: x.e.Now(), Item: it, Role: "coder", Kind: state.FactFindings, Text: "P1"})
	}
}

func retroQueued(x *harness) *state.Item {
	x.e.mu.Lock()
	defer x.e.mu.Unlock()
	return x.e.retroItem()
}

// A retro starts after trouble on three items, or on fewer after a week;
// never twice within a day, nor while the human has proposals to answer.
func TestRetroStartsWhenEnoughWentWrong(t *testing.T) {
	x := newHarness(t, noFullQA)
	seedFacts(x, "issue-1", "issue-2")
	x.reconcile()
	if retroQueued(x) != nil {
		t.Fatal("retro after two items")
	}
	seedFacts(x, "issue-3")
	x.reconcile()
	it := retroQueued(x)
	if it == nil || it.Role != retroRole || x.e.Book.Seen != 3 {
		t.Fatalf("no retro after three items: %+v seen=%d", it, x.e.Book.Seen)
	}
	mustContain(t, x.h.lastPrompt(it.Worker), "learn from what went wrong")
	facts, _ := x.e.retroFiles(it.Worker)
	b, err := os.ReadFile(facts)
	if err != nil || !strings.Contains(string(b), "NEW issue-3") {
		t.Fatalf("facts file: %v\n%s", err, b)
	}
	finishRetro(t, x, it)

	// one more item: not before a week has passed since that retro
	seedFacts(x, "issue-4")
	x.c.add(6 * 24 * time.Hour)
	x.reconcile()
	if retroQueued(x) != nil {
		t.Fatal("retro on one item within the week")
	}
	x.c.add(25 * time.Hour)
	x.e.Book.Proposals = []state.Proposal{{N: 1, Action: state.ProposeDrop}}
	x.reconcile()
	if retroQueued(x) != nil {
		t.Fatal("retro while proposals wait for the human")
	}
	x.e.Book.Proposals = nil
	x.reconcile()
	if retroQueued(x) == nil {
		t.Fatal("no retro a week later")
	}

	// three items within a day of the last retro wait for the day to pass
	finishRetro(t, x, retroQueued(x))
	seedFacts(x, "issue-5", "issue-6", "issue-7")
	x.reconcile()
	if retroQueued(x) != nil {
		t.Fatal("second retro within a day")
	}
	x.c.add(25 * time.Hour)
	x.reconcile()
	if retroQueued(x) == nil {
		t.Fatal("no retro a day later")
	}
}

var ctx0 = context.Background()

// finishRetro has the retro report that it proposes nothing.
func finishRetro(t *testing.T, x *harness, it *state.Item) {
	t.Helper()
	if it.Worker == "" {
		x.reconcile()
	}
	writeRetro(t, x, it.Worker, nil)
	if _, err := x.e.Report(ctx0, it.Worker, EvDone, 0, "nothing to learn"); err != nil {
		t.Fatal(err)
	}
	if it.Active() {
		t.Fatalf("retro still active: %+v", it)
	}
}

// A retro that ends without reporting (it gave up, was released, died
// again) leaves what it was shown for the next one; one that reports
// marks it seen.
func TestUnreportedRetroLeavesTheFacts(t *testing.T) {
	for _, c := range []struct {
		name string
		stop func(x *harness, it *state.Item)
	}{
		{"failed", func(x *harness, it *state.Item) { x.report(t, it.Worker, EvFailed, 0, "cannot read the PRs") }},
		{"released", func(x *harness, it *state.Item) {
			if _, err := x.e.Release(ctx0, it.Worker); err != nil {
				t.Fatal(err)
			}
		}},
		{"held", func(x *harness, it *state.Item) {
			if _, err := x.e.Hold(ctx0, it.ID, true, "not now"); err != nil {
				t.Fatal(err)
			}
		}},
		{"asked, then released", func(x *harness, it *state.Item) {
			if _, err := x.e.Ask(ctx0, it.Worker, "which repo?"); err != nil {
				t.Fatal(err)
			}
			out, err := x.e.Release(ctx0, it.Worker)
			if err != nil || strings.Contains(out, "unhold") {
				t.Fatalf("release: %q %v", out, err)
			}
		}},
		{"died twice", func(x *harness, it *state.Item) {
			delete(x.h.agents, it.Worker)
			x.poll()
			x.reconcile()
			if it.Worker == "" {
				t.Fatal("not respawned after the first death")
			}
			delete(x.h.agents, it.Worker)
			x.poll()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newHarness(t, noFullQA)
			it := startRetro(t, x)
			if len(x.e.Book.Fresh()) != 0 {
				t.Fatal("facts shown to the retro still fresh")
			}
			seedFacts(x, "issue-4") // came in while it ran
			x.reconcile()
			if len(x.e.Book.Fresh()) != 1 {
				t.Fatalf("fresh while the retro runs: %+v", x.e.Book.Fresh())
			}
			c.stop(x, it)
			x.reconcile()
			if it.Active() || len(x.e.St.Agents) != 0 {
				t.Fatalf("the retro did not end: %+v agents %v", it, x.e.St.Agents)
			}
			for _, m := range x.e.St.OpenMessages() {
				if m.ItemID == it.ID && m.NeedsReply {
					t.Fatalf("still waits for a reply: %+v", m)
				}
			}
			if n := len(x.e.Book.Fresh()); n != 6 || retroQueued(x) != nil {
				t.Fatalf("after an unreported retro: %d fresh, retro %+v", n, retroQueued(x))
			}
			x.c.add(25 * time.Hour)
			x.reconcile()
			it = retroQueued(x)
			if it == nil {
				t.Fatal("no retry a day later")
			}
			facts, _ := x.e.retroFiles(it.Worker)
			if b, _ := os.ReadFile(facts); !strings.Contains(string(b), "NEW issue-1") {
				t.Fatalf("the retry does not see the facts as new:\n%s", b)
			}
			finishRetro(t, x, it)
			x.reconcile()
			if len(x.e.Book.Fresh()) != 0 || x.e.Book.Unreported {
				t.Fatalf("after a reported retro: %+v unreported=%v", x.e.Book.Fresh(), x.e.Book.Unreported)
			}
		})
	}
}

// Removing a lesson withdraws the proposals that would change it.
func TestRemovingALessonWithdrawsItsProposals(t *testing.T) {
	x := newHarness(t, nil)
	x.e.Book.Lessons = []state.Lesson{{ID: "L1", Role: "coder", Text: "a"}, {ID: "L2", Role: "coder", Text: "b"}}
	x.e.Book.Proposals = []state.Proposal{
		{N: 1, Action: state.ProposeRewrite, Lesson: "L1", Role: "coder", Text: "a2", Why: "w"},
		{N: 2, Action: state.ProposeAdd, Role: "coder", Text: "c", Items: []string{"issue-1"}, Replaces: []string{"L1", "L2"}, Why: "w"},
	}
	x.reconcile() // asks the human
	out, err := x.e.Lessons("remove", []string{"L1"}, "")
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, out, "Proposal(s) 1 were about it")
	if m := x.e.lessonsMsg(); m == nil || strings.Contains(m.Text, "a2") {
		t.Fatalf("the question still lists the withdrawn proposal: %+v", m)
	}
	if len(x.e.Book.Proposals) != 1 || len(x.e.Book.Proposals[0].Replaces) != 1 {
		t.Fatalf("proposals after remove: %+v", x.e.Book.Proposals)
	}
	if _, err := x.e.Lessons("keep", []string{"2"}, ""); err != nil {
		t.Fatalf("the proposal left could not be kept: %v", err)
	}
	if m := x.e.lessonsMsg(); m != nil && m.Closed.IsZero() {
		t.Fatalf("the question stays open: %+v", m)
	}
}

// Reporting the registered PR again is no mistake: a message about the PR
// can cross the first report.
func TestRepeatedPRReportIsNoTrouble(t *testing.T) {
	x := newHarness(t, nil)
	openIssue(x, "1")
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, it.Worker, EvPR, 10, "opened")
	phase := it.Phase
	out := x.report(t, it.Worker, EvPR, 10, "opened")
	mustContain(t, out, "already registered")
	if it.Phase != phase || len(x.e.Book.Facts) != 0 {
		t.Fatalf("a repeated report changed things: phase %s facts %+v", it.Phase, x.e.Book.Facts)
	}
	if _, err := x.e.Report(ctx0, it.Worker, EvPR, 11, "another"); err == nil {
		t.Fatal("a second PR accepted while the first is under review")
	}
}

// A report of a PR without its number says how to give it.
func TestPRReportNamesTheFlag(t *testing.T) {
	x := newHarness(t, nil)
	openIssue(x, "1")
	x.reconcile()
	_, err := x.e.Report(ctx0, x.e.St.Items["issue-1"].Worker, EvPR, 0, "opened")
	if err == nil || !strings.Contains(err.Error(), "sup report pr --pr <number>") {
		t.Fatalf("refusal: %v", err)
	}
}

// The coordinator cannot start one, nor give an issue to the role.
func TestRetroIsTheSupervisorsOwn(t *testing.T) {
	x := newHarness(t, nil)
	if _, err := x.e.Spawn(ctx0, SpawnReq{Role: retroRole, Task: "x"}); err == nil {
		t.Fatal("sup spawn retro accepted")
	}
	if _, err := x.e.Assign("1", retroRole); err == nil {
		t.Fatal("sup assign retro accepted")
	}
}

type proposal map[string]any

func writeRetro(t *testing.T, x *harness, agent string, ps []proposal, probs ...string) {
	t.Helper()
	out := map[string]any{"proposals": ps}
	var sp []map[string]any
	for _, p := range probs {
		sp = append(sp, map[string]any{"text": p, "items": []string{"issue-1"}})
	}
	if sp != nil {
		out["sup_problems"] = sp
	}
	b, _ := json.Marshal(out)
	_, path := x.e.retroFiles(agent)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func startRetro(t *testing.T, x *harness) *state.Item {
	t.Helper()
	seedFacts(x, "issue-1", "issue-2", "issue-3")
	x.e.Book.Note(state.Fact{At: x.e.Now(), Item: "issue-9", Role: "reviewer", Kind: state.FactUnreviewed, Text: "merged at another head"})
	x.e.Book.Note(state.Fact{At: x.e.Now(), Item: "issue-8", Role: "coder", Kind: state.FactDied, Text: "exited"})
	x.reconcile()
	it := retroQueued(x)
	if it == nil || it.Worker == "" {
		t.Fatalf("retro not started: %+v", it)
	}
	return it
}

func TestRetroProposalsAreChecked(t *testing.T) {
	x := newHarness(t, noFullQA)
	it := startRetro(t, x)
	x.e.Book.Lessons = []state.Lesson{{ID: "L1", Role: "coder", Text: "old"}}
	x.e.Book.NextLesson = 2
	add := func(role, text string, items ...string) proposal {
		return proposal{"action": "add", "role": role, "lesson": text, "items": items, "why": "w"}
	}
	full := func() {
		x.e.Book.Lessons = nil
		for i := range state.MaxLessons {
			x.e.Book.Lessons = append(x.e.Book.Lessons, state.Lesson{ID: "L" + string(rune('a'+i)), Role: "coder", Text: "t"})
		}
	}
	for _, c := range []struct {
		name string
		ps   []proposal
		want string
		prep func()
	}{
		{"one item", []proposal{add("coder", "run make lint", "issue-1")}, "at least 2 different items", nil},
		{"different trouble", []proposal{add("coder", "run make lint", "issue-1", "issue-8")}, "at least 2 different items", nil},
		{"same item twice", []proposal{add("coder", "run make lint", "issue-1", "issue-1")}, "at least 2 different items", nil},
		{"unknown item", []proposal{add("coder", "run make lint", "issue-1", "issue-42")}, "issue-42 is not in the list", nil},
		{"unknown role", []proposal{add("wizard", "x", "issue-1", "issue-2")}, `role "wizard"`, nil},
		{"coordinator", []proposal{add("coordinator", "x", "issue-1", "issue-2")}, `role "coordinator"`, nil},
		{"two lines", []proposal{add("coder", "a\nb", "issue-1", "issue-2")}, "one line", nil},
		{"too long", []proposal{add("coder", strings.Repeat("x", maxLessonRunes+1), "issue-1", "issue-2")}, "longer than", nil},
		{"long why", []proposal{{"action": "add", "role": "coder", "lesson": "x", "items": []string{"issue-1", "issue-2"}, "why": strings.Repeat("w", maxWhyRunes+1)}}, "why is longer", nil},
		{"no why", []proposal{{"action": "add", "role": "coder", "lesson": "x", "items": []string{"issue-1", "issue-2"}}}, "why is empty", nil},
		{"unknown lesson", []proposal{{"action": "drop", "lesson_id": "L9", "why": "w"}}, "no lesson L9", nil},
		{"lesson twice", []proposal{{"action": "drop", "lesson_id": "L1", "why": "w"}, {"action": "rewrite", "lesson_id": "L1", "lesson": "x", "items": []string{"issue-1"}, "why": "w"}}, "already changes L1", nil},
		{"bad action", []proposal{{"action": "merge", "why": "w"}}, `action "merge"`, nil},
		{"unknown field", []proposal{{"action": "drop", "lesson_id": "L1", "why": "w", "severity": "high"}}, "not the JSON", nil},
		{"too many", []proposal{add("coder", "1", "issue-1", "issue-2"), add("coder", "2", "issue-1", "issue-2"), add("coder", "3", "issue-1", "issue-2"),
			add("coder", "4", "issue-1", "issue-2"), add("coder", "5", "issue-1", "issue-2"), add("coder", "6", "issue-1", "issue-2"), add("coder", "7", "issue-1", "issue-2")}, "at most 6", nil},
		{"full role", []proposal{add("coder", "x", "issue-1", "issue-2")}, "name the ones this merges or replaces", full},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.prep != nil {
				c.prep()
			}
			writeRetro(t, x, it.Worker, c.ps)
			_, err := x.e.Report(ctx0, it.Worker, EvDone, 0, "done")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
			if len(x.e.Book.Proposals) != 0 || it.Phase == state.PhaseDone {
				t.Fatal("a refused retro report changed something")
			}
		})
	}
	if n := len(factKinds(x.e.Book, it.ID)); n != 0 {
		t.Fatalf("the retro's own refusals became facts: %d", n)
	}

	// a full role takes a new lesson that replaces one; an unreviewed merge
	// needs only one item
	full()
	replace := add("coder", "run make lint before `sup report pr`", "issue-1", "issue-2")
	replace["replaces"] = []string{"La"}
	writeRetro(t, x, it.Worker, []proposal{replace, add("reviewer", "merge only the reviewed head", "issue-9")})
	if _, err := x.e.Report(ctx0, it.Worker, EvDone, 0, "two"); err != nil {
		t.Fatal(err)
	}
	ps := x.e.Book.Proposals
	if len(ps) != 2 || ps[0].Once || !ps[1].Once || it.Phase != state.PhaseDone {
		t.Fatalf("proposals %+v, phase %s", ps, it.Phase)
	}
}

// The proposals go to the human through the coordinator, who may only pass
// on the answer; agents of the role get what the human kept.
func TestLessonsWaitForTheHuman(t *testing.T) {
	x := newHarness(t, noFullQA)
	it := startRetro(t, x)
	x.e.Book.Lessons = []state.Lesson{{ID: "L1", Role: "reviewer", Text: "old reviewer lesson", Items: []string{"issue-1"}}}
	x.e.Book.NextLesson = 2
	writeRetro(t, x, it.Worker, []proposal{
		{"action": "add", "role": "coder", "lesson": "run make lint before opening the PR", "items": []string{"issue-1", "issue-2"}, "why": "lint failed in review twice"},
		{"action": "add", "role": "coder", "lesson": "something vague", "items": []string{"issue-2", "issue-3"}, "why": "w"},
		{"action": "drop", "lesson_id": "L1", "why": "the check is gone"},
	}, "the reviewer prompt names a command the tracker lacks")
	if _, err := x.e.Report(ctx0, it.Worker, EvDone, 0, "three proposals"); err != nil {
		t.Fatal(err)
	}
	ask := x.e.lessonsMsg()
	if ask == nil || !ask.NeedsReply {
		t.Fatal("the human is not asked")
	}
	mustContain(t, ask.Text, "1. new for coder: run make lint")
	mustContain(t, ask.Text, "3. drop L1 (reviewer): old reviewer lesson")
	mustContain(t, ask.Text, "One they say nothing about stays waiting")
	var probs bool
	for _, m := range x.e.St.Messages {
		probs = probs || strings.Contains(m.Text, "caused by sup itself") && strings.Contains(m.Text, "command the tracker lacks")
	}
	if !probs {
		t.Fatal("the problems in sup are not passed on")
	}
	if f := x.e.formatMsg(ask); strings.Contains(f, "sup answer") || !strings.Contains(f, "3. drop L1") {
		t.Fatalf("the question as the coordinator gets it:\n%s", f)
	}
	if _, err := x.e.Answer(ctx0, ask.ID, "keep all"); err == nil {
		t.Fatal("sup answer settled the human's question")
	}
	if _, err := x.e.Ack(ask.ID); err == nil {
		t.Fatal("sup ack settled the human's question")
	}
	// lost somehow: the next reconcile asks again
	ask.Closed = x.e.Now()
	x.reconcile()
	if x.e.lessonsMsg() == nil {
		t.Fatal("the question is not asked again")
	}
	if retroQueued(x) != nil {
		t.Fatal("a retro while the human has not answered")
	}

	if _, err := x.e.Lessons("keep", []string{"1", "3"}, "x"); err == nil {
		t.Fatal("-m with two proposals")
	}
	if _, err := x.e.Lessons("keep", []string{"7"}, ""); err == nil {
		t.Fatal("kept a proposal that does not exist")
	}
	out, err := x.e.Lessons("keep", []string{"1"}, "run `make lint` before `sup report pr`")
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, out, "Still waiting")
	if m := x.e.lessonsMsg(); m == nil || strings.Contains(m.Text, "1. new for coder") || !strings.Contains(m.Text, "2. new for coder: something vague") {
		t.Fatalf("the question after a partial answer: %+v", m)
	}
	if _, err := x.e.Lessons("keep", []string{"3"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := x.e.Lessons("reject", []string{"2"}, ""); err != nil {
		t.Fatal(err)
	}
	if x.e.lessonsMsg() != nil || len(x.e.Book.Proposals) != 0 {
		t.Fatal("the question stays open with nothing left")
	}
	if ls := x.e.Book.Lessons; len(ls) != 1 || ls[0].ID != "L2" || ls[0].Role != "coder" || ls[0].Text != "run `make lint` before `sup report pr`" {
		t.Fatalf("lessons %+v", ls)
	}

	// a coder gets it, a reviewer does not
	x.tr.issues["5"] = &tracker.Issue{Key: "5", Title: "next", State: "open"}
	x.reconcile()
	dev := x.e.St.Items["issue-5"].Worker
	mustContain(t, x.h.lastPrompt(dev), "Lessons from this repository's past work")
	mustContain(t, x.h.lastPrompt(dev), "run `make lint` before `sup report pr`")
	x.tr.prs[20] = &tracker.PR{Number: 20, State: "open", HeadRef: "sup/issue-5"}
	x.report(t, dev, EvPR, 20, "pr")
	x.reconcile()
	if p := x.h.lastPrompt(x.e.St.Items["issue-5"].Reviewer); strings.Contains(p, "make lint") {
		t.Fatalf("a reviewer got the coder's lesson:\n%s", p)
	}

	if _, err := x.e.Lessons("remove", []string{"L2"}, ""); err != nil {
		t.Fatal(err)
	}
	if len(x.e.Book.Lessons) != 0 {
		t.Fatal("lesson not removed")
	}
}

// Keeping is all or nothing, and never takes a role past the cap.
func TestKeepingStaysWithinTheCap(t *testing.T) {
	x := newHarness(t, nil)
	for i := range state.MaxLessons - 1 {
		x.e.Book.Lessons = append(x.e.Book.Lessons, state.Lesson{ID: "L" + string(rune('a'+i)), Role: "coder", Text: "t"})
	}
	x.e.Book.NextLesson = 100
	x.e.Book.Proposals = []state.Proposal{
		{N: 1, Action: state.ProposeAdd, Role: "coder", Text: "one", Items: []string{"issue-1"}, Why: "w"},
		{N: 2, Action: state.ProposeAdd, Role: "coder", Text: "two", Items: []string{"issue-2"}, Why: "w"},
	}
	if _, err := x.e.Lessons("keep", []string{"1", "2"}, ""); err == nil || !strings.Contains(err.Error(), "at most 8") {
		t.Fatalf("past the cap: %v", err)
	}
	if len(x.e.Book.Lessons) != state.MaxLessons-1 || len(x.e.Book.Proposals) != 2 {
		t.Fatal("a refused keep changed something")
	}
	if _, err := x.e.Lessons("keep", []string{"1"}, ""); err != nil {
		t.Fatal(err)
	}
	// removed since it was proposed
	x.e.Book.Proposals = append(x.e.Book.Proposals, state.Proposal{N: 3, Action: state.ProposeDrop, Lesson: "Lzz", Role: "coder", Why: "w"})
	if _, err := x.e.Lessons("keep", []string{"3"}, ""); err == nil || !strings.Contains(err.Error(), "is gone") {
		t.Fatalf("kept a drop of a lesson that is gone: %v", err)
	}
}

// Each source of trouble becomes a fact of the worker's role; what the
// supervisor could not check does not.
func TestEveryTroubleIsNoted(t *testing.T) {
	x := newHarness(t, noFullQA)
	x.tr.issues["1"] = &tracker.Issue{Key: "1", Title: "one", State: "open"}
	x.tr.issues["2"] = &tracker.Issue{Key: "2", Title: "two", State: "open"}
	x.reconcile()
	dev1, dev2 := x.e.St.Items["issue-1"].Worker, x.e.St.Items["issue-2"].Worker

	delete(x.h.agents, dev1) // exits
	x.poll()
	x.report(t, dev2, EvFailed, 0, "cannot build")
	if _, err := x.e.Hold(ctx0, "issue-2", true, "wait for the API"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.e.Escalate(ctx0, "issue-1", "needs a paid plan"); err != nil {
		t.Fatal(err)
	}
	if k := factKinds(x.e.Book, "issue-1"); k[state.FactDied] != 1 || k[state.FactEscalated] != 1 {
		t.Fatalf("issue-1 facts: %v", k)
	}
	if k := factKinds(x.e.Book, "issue-2"); k[state.FactGaveUp] != 1 || k[state.FactHeld] != 1 {
		t.Fatalf("issue-2 facts: %v", k)
	}

	// merged past the reviewed head: the one fact that counts once
	x.tr.issues["3"] = &tracker.Issue{Key: "3", Title: "three", State: "open"}
	x.reconcile()
	dev3 := x.e.St.Items["issue-3"].Worker
	x.tr.prs[30] = &tracker.PR{Number: 30, State: "open", HeadRef: "sup/issue-3", HeadSHA: "aaa"}
	x.report(t, dev3, EvPR, 30, "pr")
	x.reconcile()
	rev := x.e.St.Items["issue-3"].Reviewer
	x.e.St.Items["issue-3"].ReviewSHA = "aaa"
	x.tr.prs[30].State, x.tr.prs[30].HeadSHA = "merged", "bbb"
	x.report(t, rev, EvMerged, 30, "merged")
	if k := factKinds(x.e.Book, "issue-3"); k[state.FactUnreviewed] != 1 {
		t.Fatalf("issue-3 facts: %v", k)
	}

	// the supervisor unable to check: no fact
	before := len(x.e.Book.Facts)
	x.tr.issues["4"] = &tracker.Issue{Key: "4", Title: "four", State: "open"}
	x.reconcile()
	it4 := x.e.St.Items["issue-4"]
	dev4 := it4.Worker
	x.tr.prs[40] = &tracker.PR{Number: 40, State: "open", HeadRef: "sup/issue-4"}
	x.report(t, dev4, EvPR, 40, "pr")
	x.tr.prErr = map[int]error{40: errors.New("api: 502")}
	it4.Phase = state.PhaseFixing
	if _, err := x.e.Report(ctx0, dev4, EvPR, 41, "another"); err == nil {
		t.Fatal("a second PR accepted while the first could not be checked")
	}
	if _, err := x.e.Report(ctx0, dev4, EvPushed, 40, "pushed"); err == nil {
		t.Fatal("pushed accepted unverified")
	}
	x.tr.prErr = nil
	x.e.St.OwnerWait = map[string]bool{"issue-4": true}
	if _, err := x.e.Report(ctx0, dev4, EvPushed, 40, "pushed"); err == nil {
		t.Fatal("accepted while the owner is unconfirmed")
	}
	if len(x.e.Book.Facts) != before {
		t.Fatalf("the supervisor's own trouble became facts: %+v", x.e.Book.Facts[before:])
	}
}

// One recurrence on an old item does not make a week pass.
func TestRetroWeekCountsFromTheLastRetro(t *testing.T) {
	x := newHarness(t, noFullQA)
	seedFacts(x, "issue-1")
	x.c.add(8 * 24 * time.Hour)
	x.reconcile()
	it := retroQueued(x)
	if it == nil {
		t.Fatal("no first retro a week after the first trouble")
	}
	it.Phase = state.PhaseDone
	x.c.add(2 * 24 * time.Hour)
	seedFacts(x, "issue-1") // again on the same item, first seen long ago
	x.reconcile()
	if retroQueued(x) != nil {
		t.Fatal("retro two days after the last one, for one item")
	}
	x.c.add(5 * 24 * time.Hour)
	x.reconcile()
	if retroQueued(x) == nil {
		t.Fatal("no retro a week after the last one")
	}
}

// Nothing dispatches a retro when the human stopped automatic work.
func TestNoRetroWhenWorkIsStopped(t *testing.T) {
	x := newHarness(t, func(c *config.Config) { c.Policy.AutoDispatch = false })
	seedFacts(x, "issue-1", "issue-2", "issue-3")
	x.reconcile()
	if retroQueued(x) != nil {
		t.Fatal("retro with auto_dispatch off")
	}
	x.e.Cfg.Policy.AutoDispatch = true
	x.e.Pause(true)
	x.reconcile()
	if retroQueued(x) != nil {
		t.Fatal("retro while paused")
	}
	x.e.Pause(false)
	x.reconcile()
	if retroQueued(x) == nil {
		t.Fatal("no retro once work goes on")
	}
}

func lessonNotes(x *harness) (lessons, other int) {
	x.h.mu.Lock()
	defer x.h.mu.Unlock()
	for _, n := range x.h.notes {
		if strings.Contains(n, "lessons to keep?") {
			lessons++
		} else {
			other++
		}
	}
	return
}

// Proposals hold nothing up: the human is reminded once a day, and the
// coordinator is not prompted again and again.
func TestLessonsReminderIsDaily(t *testing.T) {
	x := newHarness(t, noFullQA)
	x.e.Book.Proposals = []state.Proposal{{N: 1, Action: state.ProposeAdd, Role: "coder", Text: "x", Items: []string{"issue-1", "issue-2"}, Why: "w"}}
	deliver := func() { // the coordinator's screen has to be still first
		x.poll()
		x.c.add(10 * time.Second)
		x.poll()
		x.c.add(5 * time.Second)
		x.poll()
	}
	x.reconcile()
	deliver()
	if n := x.h.promptCount("tm-coord"); n != 1 {
		t.Fatalf("coordinator prompted %d times", n)
	}
	for range 4 * 23 { // every 15 minutes, 23 hours
		x.c.add(15 * time.Minute)
		x.reconcile()
		deliver()
	}
	if l, o := lessonNotes(x); l != 1 || o != 0 {
		t.Fatalf("within a day: %d lessons toast(s), %d other(s): %v", l, o, x.h.notes)
	}
	if n := x.h.promptCount("tm-coord"); n != 1 {
		t.Fatalf("coordinator prompted %d times within a day", n)
	}
	x.c.add(time.Hour)
	x.reconcile()
	if l, _ := lessonNotes(x); l != 2 {
		t.Fatalf("a day later: %d lessons toasts", l)
	}
	// toasts fail: the coordinator gets the question again, to tell the human
	x.h.mu.Lock()
	x.h.notifyErr = errors.New("toasts off")
	x.h.mu.Unlock()
	x.c.add(24 * time.Hour)
	x.reconcile()
	deliver()
	if n := x.h.promptCount("tm-coord"); n != 2 {
		t.Fatalf("coordinator not told again when toasts fail: %d prompts", n)
	}
}

// Lessons survive a restart, and an agent of the role gets them.
func TestLessonsSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lessons.json")
	b := state.NewBook(path)
	b.Note(state.Fact{At: time.Now(), Item: "issue-1", Kind: state.FactDied})
	b.Lessons = []state.Lesson{{ID: "L7", Role: "reviewer", Text: "check the migration runs twice"}}
	if err := b.Save(); err != nil {
		t.Fatal(err)
	}
	// a file edited by hand with its counters behind
	raw, _ := os.ReadFile(path)
	raw = []byte(strings.Replace(strings.Replace(string(raw), `"next_fact": 2`, `"next_fact": 0`, 1), `"next_lesson": 1`, `"next_lesson": 0`, 1))
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := state.LoadBook(path)
	if err != nil {
		t.Fatal(err)
	}
	if b.NextFact != 2 || b.NextLesson != 8 || len(b.Fresh()) != 1 {
		t.Fatalf("counters after load: fact %d lesson %d fresh %d", b.NextFact, b.NextLesson, len(b.Fresh()))
	}
	// marked seen past its facts: what comes next is still fresh
	raw = []byte(strings.Replace(string(raw), `"next_fact": 0`, `"next_fact": 0, "seen": 5`, 1))
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err = state.LoadBook(path); err != nil {
		t.Fatal(err)
	}
	if b.Note(state.Fact{At: time.Now(), Item: "issue-2", Kind: state.FactDied}); len(b.Fresh()) != 1 {
		t.Fatalf("a new fact is not fresh: next %d seen %d", b.NextFact, b.Seen)
	}
	x := newHarness(t, noFullQA)
	x.e.Book = b
	x.tr.issues["1"] = &tracker.Issue{Key: "1", Title: "x", State: "open"}
	x.reconcile()
	it := x.e.St.Items["issue-1"]
	if p := x.h.lastPrompt(it.Worker); strings.Contains(p, "migration runs twice") {
		t.Fatalf("a coder got the reviewer's lesson:\n%s", p)
	}
	x.tr.prs[10] = &tracker.PR{Number: 10, State: "open", HeadRef: "sup/issue-1"}
	x.report(t, it.Worker, EvPR, 10, "pr")
	x.reconcile()
	mustContain(t, x.h.lastPrompt(it.Reviewer), "check the migration runs twice")
}

// A retro is no team work: it does not make the team announce again that
// everything is done.
func TestRetroKeepsTheTeamDone(t *testing.T) {
	x := newHarness(t, noFullQA)
	x.reconcile()
	seedFacts(x, "issue-1", "issue-2", "issue-3")
	x.reconcile()
	it := retroQueued(x)
	if it == nil || it.Worker == "" {
		t.Fatal("no retro")
	}
	x.reconcile()
	writeRetro(t, x, it.Worker, nil)
	if _, err := x.e.Report(ctx0, it.Worker, EvDone, 0, "nothing to learn"); err != nil {
		t.Fatal(err)
	}
	x.reconcile()
	n := 0
	for _, m := range x.e.St.Messages {
		if strings.Contains(m.Text, "All issues and PRs are closed") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("all-done announced %d times", n)
	}
}
