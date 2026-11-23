package tracker

import "testing"

func cm(id int64, c Claim) Comment {
	return Comment{ID: id, Author: "me", Body: "x\n" + FormatClaim(c)}
}

func TestOwnerRules(t *testing.T) {
	a := Claim{Instance: "A", Agent: "a-dev-1", Role: "coder", Session: "s1", State: "active"}
	b := Claim{Instance: "B", Agent: "b-dev-1", Role: "coder", Session: "s2", State: "active"}
	rev := Claim{Instance: "C", Agent: "c-rev-1", Role: "reviewer", State: "active"}

	// first active claim wins a race; reviewer claims don't count for issue ownership
	o, ok := Owner(ParseClaims([]Comment{cm(1, rev), cm(2, a), cm(3, b)}), WorkerRole)
	if !ok || o.Instance != "A" {
		t.Fatalf("race winner: %+v", o)
	}
	// A re-claims later (respawn): still the owner, latest session reported
	a2 := a
	a2.Session = "s3"
	o, _ = Owner(ParseClaims([]Comment{cm(2, a), cm(3, b), cm(4, a2)}), WorkerRole)
	if o.Instance != "A" || o.Session != "s3" {
		t.Fatalf("re-claim: %+v", o)
	}
	// A releases -> B owns
	rel := a
	rel.State = "released"
	o, _ = Owner(ParseClaims([]Comment{cm(2, a), cm(3, b), cm(5, rel)}), WorkerRole)
	if o.Instance != "B" {
		t.Fatalf("after release: %+v", o)
	}
	// takeover: B supersedes A
	tk := b
	tk.Supersedes = "A"
	o, _ = Owner(ParseClaims([]Comment{cm(2, a), cm(6, tk)}), WorkerRole)
	if o.Instance != "B" {
		t.Fatalf("takeover: %+v", o)
	}
	if _, ok := Owner(nil, WorkerRole); ok {
		t.Fatal("no claims, no owner")
	}
	// visible text: role, session, model only; the marker keeps the rest
	a.Model, a.Host, a.Team, a.CLI, a.Effort = "claude-opus-5-5", "mac-a", "teamx", "claude", "max"
	s := FormatClaim(a)
	i := indexOf(s, "<!--")
	human := s[:i]
	if !contains(human, "s1") || !contains(human, "claude-opus-5-5") || !contains(human, "coder") || !contains(human, "agent: `claude`") || !contains(human, "thinking: `max`") {
		t.Fatalf("visible part: %s", human)
	}
	for _, hidden := range []string{"mac-a", "teamx", "a-dev-1", "account"} {
		if contains(human, hidden) {
			t.Fatalf("visible part shows %q: %s", hidden, human)
		}
	}
	back := ParseClaims([]Comment{{ID: 9, Body: s}})
	if len(back) != 1 || back[0].Host != "mac-a" || back[0].Model != "claude-opus-5-5" || back[0].Agent != "a-dev-1" {
		t.Fatalf("marker round trip: %+v", back)
	}
	a.Model = ""
	if s := FormatClaim(a); !contains(s, "model: `default`") {
		t.Fatalf("unknown model: %s", s)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 || indexOf(s, sub) >= 0)
}
func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
