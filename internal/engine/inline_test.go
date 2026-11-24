package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/shaun/supervisor/internal/state"
	"github.com/shaun/supervisor/internal/tracker"
)

// inlineTracker adds tracker.ReviewCommenter to fakeTracker.
type inlineTracker struct {
	*fakeTracker
	cs     []tracker.ReviewComment
	err    error
	posted []string // Comment calls: "kind/key: body"
}

func (t *inlineTracker) Comment(_ context.Context, kind, key, body string) error {
	t.posted = append(t.posted, kind+"/"+key+": "+body)
	return nil
}

func (t *inlineTracker) ReviewComments(context.Context, int) ([]tracker.ReviewComment, error) {
	return t.cs, t.err
}

func (t *inlineTracker) post(id int64, path string, line int) {
	t.cs = append(t.cs, tracker.ReviewComment{ID: id, Path: path, Line: line, Author: "shaun"})
}

func (t *inlineTracker) say(id int64, path string, line int, body string) {
	t.cs = append(t.cs, tracker.ReviewComment{ID: id, Path: path, Line: line, Author: "shaun", Body: body})
}

func TestFindingsMustBeInline(t *testing.T) {
	x := newHarness(t, nil)
	it2 := &inlineTracker{fakeTracker: x.tr}
	it2.post(5, "old.go", 1) // before the review starts
	x.e.Tracker = it2
	it := toReview(t, x)
	if it.ReviewMark != 5 {
		t.Fatalf("round 1 mark = %d, want 5", it.ReviewMark)
	}
	report := func(text string) error {
		_, err := x.e.Report(context.Background(), "tm-rev-1", EvFindings, 10, text)
		return err
	}
	// finding only in the body: no citation
	err := report("P1x1\n1. [P1] a.go:3, nil deref, check err")
	if err == nil || !strings.Contains(err.Error(), "no `comment:<id>`") || !strings.Contains(err.Error(), "outside the diff") {
		t.Fatalf("uncited finding: %v", err)
	}
	// cites an id that is not an inline comment on the PR
	if err := report("P1x1\n1. [P1] a.go:3, nil deref (comment:99)"); err == nil || !strings.Contains(err.Error(), "99") {
		t.Fatalf("unknown id: %v", err)
	}
	// cites a thread from before this round with nothing new in it
	if err := report("P1x1\n1. [P1] old.go:1, x (comment:5)"); err == nil || !strings.Contains(err.Error(), "nothing new") {
		t.Fatalf("stale thread: %v", err)
	}
	if it.Rounds != 0 || it.Phase != state.PhaseReviewing {
		t.Fatalf("rejected reports changed the item: %+v", it)
	}
	// only the second of two findings is inline: still rejected, names finding 1
	it2.post(7, "a.go", 3)
	err = report("P1x1 P2x1\n1. [P1] b.go:1, y\n2. [P2] a.go:3, z (comment:7)")
	if err == nil || !strings.Contains(err.Error(), "finding 1") || strings.Contains(err.Error(), "finding 2") {
		t.Fatalf("partial inline: %v", err)
	}
	// all inline: accepted; "thread #N" is also a valid citation form (one
	// thread per finding, G10)
	it2.post(6, "a.go", 4)
	if err := report("P1x1 P2x1\n1. [P1] a.go:3, z (comment:7)\n2. [P2] a.go:4, w thread #6"); err != nil {
		t.Fatal(err)
	}
	// round 2: the push takes a new mark; the old thread needs a reply this round
	x.report(t, "tm-dev-1", EvPushed, 10, "fixed")
	if it.ReviewMark != 7 {
		t.Fatalf("round 2 mark = %d, want 7", it.ReviewMark)
	}
	if err := report("P1x1\n1. [P1] a.go:3, still wrong (comment:7)"); err == nil {
		t.Fatal("unfixed finding without a reply this round accepted")
	}
	it2.post(8, "a.go", 3) // reply in thread 7
	if err := report("P1x1\n1. [P1] a.go:3, still wrong (comment:7)"); err != nil {
		t.Fatal(err)
	}
	if it.Rounds != 2 {
		t.Fatalf("rounds %d", it.Rounds)
	}
}

func TestInlineCheckSkipped(t *testing.T) {
	// trackers without inline listing are not checked
	x := newHarness(t, nil)
	it := toReview(t, x)
	if it.ReviewMark != -1 {
		t.Fatalf("mark without ReviewCommenter = %d", it.ReviewMark)
	}
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:3, bad")

	// a listing error accepts the report rather than blocking the loop
	y := newHarness(t, nil)
	y.e.Tracker = &inlineTracker{fakeTracker: y.tr, err: errors.New("api down")}
	toReview(t, y)
	y.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:3, bad")

	// an unknown mark (-1) treats every cited inline comment as this round's
	z := newHarness(t, nil)
	zt := &inlineTracker{fakeTracker: z.tr}
	zt.post(3, "a.go", 1)
	zi := toReview(t, z)
	z.e.Tracker = zt
	if zi.ReviewMark != -1 {
		t.Fatalf("mark %d", zi.ReviewMark)
	}
	z.report(t, "tm-rev-1", EvFindings, 10, "P1x1\n1. [P1] a.go:1, bad (comment:3)")
}

func TestFindingBlocks(t *testing.T) {
	b := findingBlocks("1. [P1] a.go:1 x\n   more about it comment:4\n2. [P2] b.go:2 y (comment:5)")
	if len(b) != 2 || !strings.Contains(b[0], "comment:4") || strings.Contains(b[0], "comment:5") {
		t.Fatalf("blocks %q", b)
	}
}

// A reviewer respawned mid-round keeps the round's mark: inline comments its
// predecessor posted still count. A push starts a new round and moves it.
func TestInlineMarkSurvivesRespawn(t *testing.T) {
	x := newHarness(t, nil)
	tr := &inlineTracker{fakeTracker: x.tr}
	x.e.Tracker = tr
	it := toReview(t, x)
	if it.ReviewMark != 0 || !it.ReviewMarked {
		t.Fatalf("mark %d marked %v", it.ReviewMark, it.ReviewMarked)
	}
	tr.post(4, "a.go", 1) // the first reviewer posts, then its agent is lost
	x.e.mu.Lock()
	delete(x.e.St.Agents, it.Reviewer)
	it.Reviewer = ""
	x.e.mu.Unlock()
	x.reconcile()
	if it.Reviewer == "" {
		t.Fatal("no reviewer respawned")
	}
	if it.ReviewMark != 0 {
		t.Fatalf("respawn moved the mark to %d", it.ReviewMark)
	}
	x.report(t, it.Reviewer, EvFindings, 10, "P1x1\n1. [P1] a.go:1, bad (comment:4)")
	x.report(t, "tm-dev-1", EvPushed, 10, "fixed")
	if it.ReviewMark != 4 {
		t.Fatalf("push did not start a new round: mark %d", it.ReviewMark)
	}
	// prose like "comment 4" is not a citation
	if _, err := x.e.Report(context.Background(), it.Reviewer, EvFindings, 10, "P1x1\n1. [P1] a.go:1, see comment 4"); err == nil || !strings.Contains(err.Error(), "no `comment:<id>`") {
		t.Fatalf("prose citation: %v", err)
	}
}

// With reply links (GitHub), two threads on the same line are told apart: a
// reply in one does not refresh the other.
func TestInlineThreadsByReplyLink(t *testing.T) {
	x := newHarness(t, nil)
	tr := &inlineTracker{fakeTracker: x.tr}
	tr.cs = []tracker.ReviewComment{
		{ID: 1, Path: "a.go", Line: 3, Thread: 1},
		{ID: 2, Path: "a.go", Line: 3, Thread: 2},
	}
	x.e.Tracker = tr
	it := toReview(t, x)
	it.ReviewMark = 2 // both threads are from an earlier round
	tr.cs = append(tr.cs, tracker.ReviewComment{ID: 3, Path: "a.go", Line: 3, Thread: 1})
	_, err := x.e.Report(context.Background(), "tm-rev-1", EvFindings, 10, "P1x2\n1. [P1] a.go:3, x (comment:1)\n2. [P1] a.go:3, y (comment:2)")
	if err == nil || !strings.Contains(err.Error(), "finding 2") || strings.Contains(err.Error(), "finding 1 ") {
		t.Fatalf("reply in thread 1 refreshed thread 2: %v", err)
	}
	tr.cs = append(tr.cs, tracker.ReviewComment{ID: 4, Path: "a.go", Line: 3, Thread: 2})
	x.report(t, "tm-rev-1", EvFindings, 10, "P1x2\n1. [P1] a.go:3, x (comment:1)\n2. [P1] a.go:3, y (comment:2)")
}

// Without reply links (Gitea) a comment posted this round backs one finding:
// an earlier comment on the same line does not make it count twice.
func TestInlineCommentBacksOneFinding(t *testing.T) {
	setup := func(t *testing.T) (*harness, *inlineTracker) {
		x := newHarness(t, nil)
		tr := &inlineTracker{fakeTracker: x.tr}
		tr.say(1, "a.go", 3, "[P1] earlier round")
		tr.say(2, "a.go", 5, "[P1] earlier round")
		x.e.Tracker = tr
		toReview(t, x)
		return x, tr
	}
	t.Run("counted twice", func(t *testing.T) {
		x, tr := setup(t)
		tr.say(3, "a.go", 3, "[P1] new")
		tr.say(4, "a.go", 5, "[P1] new")
		err := findings(x, "P1x4\n1. [P1] a.go:3, a (comment:3)\n2. [P1] a.go:5, b (comment:4)\n3. [P1] a.go:3, c (comment:1)\n4. [P1] a.go:5, d (comment:2)")
		if err == nil {
			t.Fatal("two comments this round backed four findings")
		}
		mustContainAll(t, err.Error(), "finding 3", "finding 4", "back finding 1 already")
		if strings.Contains(err.Error(), "finding 1 (") || strings.Contains(err.Error(), "finding 2 (") {
			t.Fatalf("flagged a backed finding:\n%v", err)
		}
		if err := findings(x, "P1x2\n1. [P1] a.go:3, a (comment:3)\n2. [P1] a.go:5, b (comment:4)"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a reply and a new finding on one line", func(t *testing.T) {
		x, tr := setup(t)
		tr.say(3, "a.go", 3, "still not fixed")
		tr.say(4, "a.go", 3, "[P1] another bug here")
		if err := findings(x, "P1x2\n1. [P1] a.go:3, unfixed (comment:1)\n2. [P1] a.go:3, new (comment:4)"); err != nil {
			t.Fatal(err)
		}
	})
}

// The level of a finding is the one its inline comment states (or, for a
// reply without one, the thread's first comment): the tally counts what the
// coder sees on the PR.
func TestInlineLevelMustMatch(t *testing.T) {
	x := newHarness(t, nil)
	tr := &inlineTracker{fakeTracker: x.tr}
	tr.say(1, "a.go", 3, "**[P1]** earlier round")
	x.e.Tracker = tr
	toReview(t, x)
	tr.say(2, "a.go", 7, "[P2] missing test")
	tr.say(3, "a.go", 9, "this looks wrong")
	tr.say(4, "a.go", 3, "still not fixed")
	err := findings(x, "P1x3\n1. [P1] a.go:7, missing test (comment:2)\n2. [P1] a.go:9, wrong (comment:3)\n3. [P1] a.go:3, unfixed (comment:4)")
	if err == nil {
		t.Fatal("levels that disagree with the inline comments accepted")
	}
	mustContainAll(t, err.Error(), "finding 1", "comment 2 says [P2]", "finding 2", "comment 3 does not start with its level")
	if strings.Contains(err.Error(), "finding 3") {
		t.Fatalf("a reply in a [P1] thread flagged:\n%v", err)
	}
	if err := findings(x, "P1x1 P2x1\n1. [P2] a.go:7, missing test (comment:2)\n2. [P1] a.go:3, unfixed (comment:4)"); err != nil {
		t.Fatal(err)
	}
}

// The count on the PR is the supervisor's, posted once it accepted the
// report: a rejected report posts nothing, so no wrong number stays there.
func TestTallyPostedOnPR(t *testing.T) {
	x := newHarness(t, nil)
	tr := &inlineTracker{fakeTracker: x.tr}
	x.e.Tracker = tr
	toReview(t, x)
	tr.say(1, "a.go", 3, "[P1] nil deref")
	tr.say(2, "a.go", 7, "[P2] missing test")
	if err := findings(x, "P1x2\n1. [P1] a.go:3, a (comment:1)\n2. [P1] a.go:7, b (comment:2)"); err == nil {
		t.Fatal("level mismatch accepted")
	}
	if len(tr.posted) != 0 {
		t.Fatalf("a rejected report posted: %q", tr.posted)
	}
	if err := findings(x, "P1x1 P2x1\n1. [P1] a.go:3, a (comment:1)\n2. [P2] a.go:7, b (comment:2)"); err != nil {
		t.Fatal(err)
	}
	if len(tr.posted) != 1 || !strings.HasPrefix(tr.posted[0], "pr/10: ") {
		t.Fatalf("posted %q", tr.posted)
	}
	mustContainAll(t, tr.posted[0], "Review round 1: P1x1 P2x1", "comment 1", "comment 2")
}

// A re-review may change an unfixed finding's level: the reply posted this
// round says the new one, and it is what counts, though the finding cites
// the thread's first comment.
func TestInlineReplyChangesLevel(t *testing.T) {
	x := newHarness(t, nil)
	tr := &inlineTracker{fakeTracker: x.tr}
	tr.say(1, "a.go", 3, "[P2] earlier round")
	x.e.Tracker = tr
	toReview(t, x)
	tr.say(2, "a.go", 3, "[P1] still broken, and it loses data")
	if err := findings(x, "P1x1\n1. [P1] a.go:3, still broken (comment:1)"); err != nil {
		t.Fatal(err)
	}
}

// One comment id cited by two findings is refused outright.
func TestInlineSameCommentTwice(t *testing.T) {
	x := newHarness(t, nil)
	tr := &inlineTracker{fakeTracker: x.tr}
	tr.say(1, "a.go", 3, "[P1] earlier round")
	x.e.Tracker = tr
	toReview(t, x)
	tr.say(3, "a.go", 3, "[P1] new")
	tr.say(4, "a.go", 3, "[P1] new too")
	err := findings(x, "P1x2\n1. [P1] a.go:3, a (comment:1)\n2. [P1] a.go:3, b (comment:1)")
	if err == nil {
		t.Fatal("one comment cited by two findings accepted")
	}
	mustContainAll(t, err.Error(), "finding 2", "comment 1 is cited by finding 1 already")
}

// Which comment backs which finding does not depend on the order the
// comments were posted in: the same comments, posted either way, give the
// same result.
func TestInlineBackingOrderFree(t *testing.T) {
	for _, order := range [][2]string{{"[P1] another bug here", "still not fixed"}, {"still not fixed", "[P1] another bug here"}} {
		x := newHarness(t, nil)
		tr := &inlineTracker{fakeTracker: x.tr}
		tr.say(1, "a.go", 3, "[P2] earlier round")
		x.e.Tracker = tr
		toReview(t, x)
		tr.say(3, "a.go", 3, order[0])
		tr.say(4, "a.go", 3, order[1])
		bug := int64(3)
		if order[0] == "still not fixed" {
			bug = 4
		}
		report := fmt.Sprintf("P1x1 P2x1\n1. [P2] a.go:3, unfixed (comment:1)\n2. [P1] a.go:3, new (comment:%d)", bug)
		if err := findings(x, report); err != nil {
			t.Fatalf("posted %q: %v", order, err)
		}
	}
}

// Two findings borrowing from one Gitea line cannot be told apart from the
// replies there: their levels come from the comments they cite.
func TestInlineTwoBorrowersUseCitedLevels(t *testing.T) {
	x := newHarness(t, nil)
	tr := &inlineTracker{fakeTracker: x.tr}
	tr.say(1, "a.go", 3, "[P2] earlier round")
	tr.say(2, "a.go", 3, "[P3] earlier round too")
	x.e.Tracker = tr
	toReview(t, x)
	tr.say(3, "a.go", 3, "[P1] still broken")
	tr.say(4, "a.go", 3, "still there")
	if err := findings(x, "P2x1 P3x1\n1. [P2] a.go:3, a (comment:1)\n2. [P3] a.go:3, b (comment:2)"); err != nil {
		t.Fatal(err)
	}
}

// A comment posted this round but left out of the report is borrowed by the
// finding of an earlier thread on that line; the refusal says to list it.
func TestInlineUnreportedCommentNamed(t *testing.T) {
	x := newHarness(t, nil)
	tr := &inlineTracker{fakeTracker: x.tr}
	tr.say(1, "a.go", 3, "[P2] earlier round")
	x.e.Tracker = tr
	toReview(t, x)
	tr.say(2, "a.go", 3, "[P1] new bug")
	err := findings(x, "P2x1\n1. [P2] a.go:3, unfixed (comment:1)")
	if err == nil {
		t.Fatal("accepted with comment 2 left out")
	}
	mustContain(t, err.Error(), "If comment 2 (posted this round on a.go:3) is a finding of its own, list it in the report too, and reply in this finding's thread")
	if err := findings(x, "P1x1 P2x1\n1. [P2] a.go:3, unfixed (comment:1)\n2. [P1] a.go:3, new (comment:2)"); err == nil {
		t.Fatal("comment 1 has no reply this round, yet accepted")
	}
}

// The hint names a borrowed comment only when its level was the one that
// disagreed: not with two borrowers (their own comments decide), nor when no
// level is stated at all.
func TestInlineUnreportedHintOnlyWhenItsLevel(t *testing.T) {
	t.Run("two borrowers", func(t *testing.T) {
		x := newHarness(t, nil)
		tr := &inlineTracker{fakeTracker: x.tr}
		tr.say(1, "a.go", 3, "[P2] earlier round")
		tr.say(2, "a.go", 3, "[P3] earlier round too")
		x.e.Tracker = tr
		toReview(t, x)
		tr.say(3, "a.go", 3, "[P1] still broken")
		tr.say(4, "a.go", 3, "still there")
		err := findings(x, "P1x1 P3x1\n1. [P1] a.go:3, a (comment:1)\n2. [P3] a.go:3, b (comment:2)")
		if err == nil || strings.Contains(err.Error(), "list it in the report too") {
			t.Fatalf("want a refusal without the hint: %v", err)
		}
	})
	t.Run("no level", func(t *testing.T) {
		x := newHarness(t, nil)
		tr := &inlineTracker{fakeTracker: x.tr}
		tr.say(1, "a.go", 3, "earlier round")
		x.e.Tracker = tr
		toReview(t, x)
		tr.say(2, "a.go", 3, "still there")
		err := findings(x, "P2x1\n1. [P2] a.go:3, a (comment:1)")
		if err == nil || !strings.Contains(err.Error(), "does not start with its level") || strings.Contains(err.Error(), "list it in the report too") {
			t.Fatalf("want a missing-level refusal without the hint: %v", err)
		}
	})
}
