package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

func TestTally(t *testing.T) {
	ok := []struct{ in, want string }{
		{"P1x2 P2x1\n1. [P1] a.go:3, nil deref, check err\n2. [P1] b.go:9, race, lock\n3. [P2] c.go:1, no test, add one\nids: 11 12 13", "P1x2 P2x1"},
		{"- P0: secret logged\n- **P3** typo in name", "P0x1 P3x1"}, // no tally line: computed
		{"1) (P2) x\n2) P2 y", "P2x2"},
	}
	for _, c := range ok {
		got, err := Tally(c.in)
		if err != nil || got != c.want {
			t.Errorf("%q: got %q %v, want %q", c.in, got, err, c.want)
		}
	}
	if _, err := Tally("1. a.go:3 nil deref\n2. b.go race"); err == nil {
		t.Error("findings without levels accepted")
	}
	if _, err := Tally("P1x3\n1. [P1] a\n2. [P2] b"); err == nil || !strings.Contains(err.Error(), `"P1x1 P2x1"`) {
		t.Errorf("wrong tally accepted: %v", err)
	}
	if _, err := Tally("See HTTP2 and P10x\nreplaced P1 with P2 in text"); err == nil {
		t.Error("prose mentioning P1 counted as a finding")
	}
}

func TestFindingsCarryTally(t *testing.T) {
	x := newHarness(t, nil)
	it := toReview(t, x)
	if _, err := x.e.Report(context.Background(), "tm-rev-1", EvFindings, 10, "1. a.go:1 bad"); err == nil {
		t.Fatal("unlabeled findings accepted")
	}
	if it.Rounds != 0 || it.Phase != state.PhaseReviewing {
		t.Fatalf("rejected report changed the item: %+v", it)
	}
	out := x.report(t, "tm-rev-1", EvFindings, 10, "P1x1 P2x1\n1. [P1] a.go:1 bad\n2. [P2] b.go:2 meh")
	if !strings.Contains(out, "P1x1 P2x1") || it.Tally != "P1x1 P2x1" {
		t.Fatalf("reply %q tally %q", out, it.Tally)
	}
	mustContain(t, x.h.lastPrompt("tm-dev-1"), "(P1x1 P2x1)")
	found := false
	for _, m := range x.e.St.Messages {
		if strings.Contains(m.Text, "Review round 1 on PR #10: P1x1 P2x1") {
			found = true
		}
	}
	if !found {
		t.Fatal("coordinator not told the tally")
	}
}

func TestSplitScopeAndRefs(t *testing.T) {
	in, out := SplitScope("P1x1\n1. [P1] a.go:1 bad\n\n## Out of scope:\n- #45 old leak in cache.go\n- [P2] #46 flaky test\n")
	if !strings.Contains(in, "[P1] a.go") || strings.Contains(in, "#45") || !strings.Contains(out, "#46") {
		t.Fatalf("split: in=%q out=%q", in, out)
	}
	if got, _ := Tally("P1x1\n1. [P1] a.go:1 bad\nOut of scope:\n- [P2] #46 flaky"); got != "P1x1" {
		t.Fatalf("out-of-scope findings must not count: %q", got)
	}
	if r := IssueRefs(out, false); strings.Join(r, ",") != "45,46" {
		t.Fatalf("refs %v", r)
	}
	if r := IssueRefs("see http://h/o/r/issues/7 and UTF-8, PROJ-3", false); strings.Join(r, ",") != "7" {
		t.Fatalf("non-jira refs %v", r)
	}
	if r := IssueRefs("- PROJ-3 x\n- PROJ-4 y", true); strings.Join(r, ",") != "PROJ-3,PROJ-4" {
		t.Fatalf("jira refs %v", r)
	}
}

func TestOutOfScopeFollowUps(t *testing.T) {
	x := newHarness(t, nil)
	it := toReview(t, x)
	report := func(ev, text string) error {
		_, err := x.e.Report(context.Background(), "tm-rev-1", ev, 10, text)
		return err
	}
	base := "P1x1\n1. [P1] a.go:1 bad\nOut of scope:\n"
	// follow-up issue that does not exist
	if err := report(EvFindings, base+"- #45 old leak"); err == nil || !strings.Contains(err.Error(), "45") {
		t.Fatalf("missing follow-up accepted: %v", err)
	}
	// the item's own issue is not a follow-up
	if err := report(EvFindings, base+"- #1 same issue"); err == nil {
		t.Fatal("own issue accepted as follow-up")
	}
	// section without any issue
	if err := report(EvFindings, base+"- some old leak"); err == nil {
		t.Fatal("out-of-scope finding without an issue accepted")
	}
	// everything out of scope: merge instead
	if err := report(EvFindings, "Out of scope:\n- [P2] #45 old leak"); err == nil || !strings.Contains(err.Error(), "merge") {
		t.Fatalf("all-out-of-scope findings: %v", err)
	}
	if it.Rounds != 0 {
		t.Fatalf("rejected reports changed the item: %+v", it)
	}
	x.tr.issues["45"] = &tracker.Issue{Key: "45", State: "open", Title: "old leak"}
	if err := report(EvFindings, base+"- #45 old leak"); err != nil {
		t.Fatal(err)
	}
	if it.Tally != "P1x1" {
		t.Fatalf("tally %q", it.Tally)
	}
	noted := func(s string) bool {
		for _, m := range x.e.St.Messages {
			if strings.Contains(m.Text, s) {
				return true
			}
		}
		return false
	}
	if !noted("follow-up issue(s): #45") {
		t.Fatal("coordinator not told about the follow-up")
	}
	// merged with a follow-up list is verified too
	x.report(t, "tm-dev-1", EvPushed, 10, "fixed")
	x.tr.prs[10].State = "merged"
	x.tr.issues["46"] = &tracker.Issue{Key: "46", State: "closed"}
	if err := report(EvMerged, "merged\nOut of scope:\n- #46 x"); err == nil {
		t.Fatal("closed follow-up accepted on merge")
	}
	x.tr.issues["46"].State = "open"
	if err := report(EvMerged, "merged\nOut of scope:\n- #46 x"); err != nil {
		t.Fatal(err)
	}
	if it.Phase != state.PhaseCleanup || !noted("follow-up issue(s): #46") {
		t.Fatalf("merge with follow-ups: %+v", it)
	}
}
