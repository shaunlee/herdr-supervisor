package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/shaun/supervisor/internal/state"
	"github.com/shaun/supervisor/internal/tracker"
)

// inlineTracker adds tracker.ReviewCommenter to fakeTracker.
type inlineTracker struct {
	*fakeTracker
	cs  []tracker.ReviewComment
	err error
}

func (t *inlineTracker) ReviewComments(context.Context, int) ([]tracker.ReviewComment, error) {
	return t.cs, t.err
}

func (t *inlineTracker) post(id int64, path string, line int) {
	t.cs = append(t.cs, tracker.ReviewComment{ID: id, Path: path, Line: line, Author: "shaun"})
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
