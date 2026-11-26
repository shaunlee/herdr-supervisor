package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shaun/supervisor/internal/capacity"
	"github.com/shaun/supervisor/internal/config"
	"github.com/shaun/supervisor/internal/state"
	"github.com/shaun/supervisor/internal/tracker"
)

// Every open issue either gets worked on, is closed, or is left alone on
// purpose. classifyOpen puts each one in a class; the ones nothing will
// start go to the coordinator as one question (see askUnhandled).
const (
	openWorking = "working"      // an item is under way: a worker, a PR, cleanup
	openQueued  = "queued"       // waits for a free slot
	openHeld    = "held"         // `sup hold`, or held by the workflow
	openDeps    = "dependencies" // waits for issues the team is getting to
	openParked  = "parked"       // a label says leave it (backlog, wontfix, sup:skip)
	openWaiting = "waiting"      // a label says it waits for something (blocked, question), or a dependency in another repository
	openNotOurs = "not ours"     // another author, assignee or supervisor
	openPending = "undecided"    // nothing will start it: the coordinator decides
)

const (
	depFresh      = 10 * time.Minute // a dependency read this recent lets the issue start
	depRecheck    = time.Hour        // a blocked issue is read again this often anyway
	depRecheckOut = 15 * time.Minute // ... when it waits for another repository
	// CLI calls for dependencies per reconcile, each up to the CLI timeout
	// under e.mu. A read is one call, plus one per dependency in another
	// repository (Gitea asks for its state) and per dependency missing from
	// the open list; the read that crosses the limit still finishes.
	depLookups    = 5
	depRecheckAsk = time.Minute      // ... when the coordinator was asked about it (a dependency may be gone)
	depFailAsk    = 3                // failed reads in a row before the coordinator is asked
	pendingGrace  = 10 * time.Minute // a just-filed issue may still get its labels
	depsRetry     = time.Hour        // dependencies that could not be read at all are tried again after this
	// Whether a failed read is the issue's problem or the tracker's is
	// asked by reading an issue that was read before (depControl). With
	// none to compare, this many different issues failing (or every issue
	// there is to read, when fewer) is the tracker's. Either way it must
	// last depsDownAfter (a short outage is not), with no read working in
	// between; then the team goes on without the dependencies it cannot read.
	depsDownIssues = 3
	depsDownAfter  = 2 * time.Minute
)

// OpenIssue is an open issue the team is not working on, and why.
type OpenIssue struct {
	Key   string `json:"key"`
	Title string `json:"title"`
	Class string `json:"class"`
	Why   string `json:"why"`
	// Detail adds what changes from one pass to the next (how long, the
	// last error); the question is sent again only when Why changes.
	Detail string    `json:"detail,omitempty"`
	Since  time.Time `json:"since"`
	Do     string    `json:"do,omitempty"` // undecided: what would get it moving
}

// depGated: the issue is dispatched only once its dependencies are read and
// closed. A coordinator's explicit request (sup spawn) goes ahead anyway.
func (e *Engine) depGated(it *state.Item) bool {
	_, ok := e.Tracker.(tracker.DepReader)
	return ok && it.Kind == state.KindIssue && !it.Priority
}

// depStage: the issue has no worker and no PR, so it may still wait for
// its dependencies: queued, or under way with its worker gone (a
// replacement waits too: a dependency marked later means "not yet").
func depStage(it *state.Item) bool {
	return it.Active() && it.Worker == "" && it.PR == 0 && (it.Phase == state.PhaseQueued || it.Phase == state.PhaseWorking)
}

// workerLeft: the dependencies are read again before the next worker, as
// one marked while a worker was on it means "not yet".
func workerLeft(it *state.Item) {
	it.Worker = ""
	if it.PR == 0 {
		it.DepsAt = time.Time{}
	}
}

// depWait: dispatch waits for the issue's dependencies (or their read).
func (e *Engine) depWait(it *state.Item) bool {
	return depStage(it) && e.depGated(it) && !e.depsClear(it)
}

// depsOn: dependencies can be read (see depsOff).
func (e *Engine) depsOn() bool {
	return e.depsOff.IsZero() || e.Now().Sub(e.depsOff) >= depsRetry
}

func (e *Engine) depsClear(it *state.Item) bool {
	if !e.depsOn() || !e.trackerOK {
		// what was read still holds; nothing new can be (only replacements
		// are dispatched while the tracker cannot be listed)
		return len(it.BlockedBy) == 0
	}
	return it.DepFails == 0 && len(it.BlockedBy) == 0 && !it.DepsAt.IsZero() && e.Now().Sub(it.DepsAt) < depFresh
}

// depsDown turns dependency reading off for depsRetry and tells the
// coordinator once a day.
func (e *Engine) depsDown(err error) {
	e.depsOff, e.depFailed = e.Now(), nil
	e.logf("dependencies cannot be read: %v (dispatching without the unread ones for %s)", err, depsRetry)
	e.notice("deps-unsupported", 24*time.Hour, state.MsgFYI, "", fmt.Sprintf(
		"Dependencies (\"blocked by\") cannot be read from the %s tracker: %v. Issues whose dependencies were not read before are dispatched without waiting for them; "+
			"issues already known to wait keep waiting. Tried again every hour. Check the CLI version, its login, and whether the repository has issue dependencies enabled.", e.Tracker.Name(), err), false)
}

// depReadFailed tells a failed read of one issue from a tracker that
// cannot read dependencies at all, and returns the CLI calls that took.
func (e *Engine) depReadFailed(ctx context.Context, dr tracker.DepReader, it *state.Item, err error) int {
	if e.depFailed == nil {
		e.depFailed, e.depFailedFrom = map[string]bool{}, e.Now()
	}
	e.depFailed[it.Key] = true
	calls, controls := 0, 0
	for c := e.depControl(it); c != nil && controls < 2; c = e.depControl(it) {
		calls++
		controls++
		if _, cerr := dr.BlockedBy(ctx, c.Key); cerr == nil {
			e.depFailed = nil // the tracker reads #c: the problem is this issue's
			return calls
		}
		if e.depBadControl == nil {
			e.depBadControl = map[string]bool{}
		}
		e.depBadControl[c.Key] = true // #c itself may be what is broken: try another
	}
	down := controls > 0 || len(e.depFailed) >= min(depsDownIssues, max(e.depReadable, 1))
	// after an hour off, the first failure is enough: the tracker was down already
	if down && (e.Now().Sub(e.depFailedFrom) >= depsDownAfter || !e.depsOff.IsZero()) {
		e.depsDown(err)
	}
	return calls
}

// depControl is the issue whose dependencies were read last without an
// error (open or done; the fields are kept in the state), other than it.
func (e *Engine) depControl(it *state.Item) *state.Item {
	var best *state.Item
	for _, c := range e.St.Items {
		if c.Kind == state.KindIssue && c.Key != it.Key && !e.depBadControl[c.Key] && !c.DepsAt.IsZero() && c.DepFails == 0 && (best == nil || c.DepsAt.After(best.DepsAt)) {
			best = c
		}
	}
	return best
}

// checkDeps reads the dependencies of the issues dispatch is about to
// start, in its order: replacements for a worker that is gone first (like
// dispatch, not limited by max_agents), then queued ones until it has
// enough that may start for the free slots; and again for blocked ones once
// a blocker left the open list (or after a while). anyOpen holds every open
// issue, in scope or not. Caller holds e.mu.
func (e *Engine) checkDeps(ctx context.Context, anyOpen map[string]bool, sample capacity.Sample) {
	dr, ok := e.Tracker.(tracker.DepReader)
	if !ok {
		return
	}
	if !e.depsOn() {
		e.dropClosedDeps(anyOpen)
		return
	}
	newItems := e.Cfg.Policy.AutoDispatch && !e.St.Paused // replacements go on regardless (see needs)
	l := e.Cfg.Limits
	slots := capacity.Decide(sample, capacity.Limits{MaxAgents: l.MaxAgents, MaxLoad: l.MaxLoad, MaxMem: l.MaxMem, AgentMemMB: l.AgentMemMB}, len(e.St.Agents)).Slots
	now := e.Now()
	asked := map[string]bool{}
	for _, o := range e.lastOpen {
		asked[o.Key] = o.Class == openPending
	}
	var replace, queued []*state.Item
	e.depReadable = 0
	for _, it := range e.St.SortedItems() {
		if depStage(it) && !it.Held && it.Foreign == nil && !e.St.OwnerWait[it.ID] && e.depGated(it) {
			if it.Phase == state.PhaseQueued {
				if !newItems {
					continue
				}
				queued = append(queued, it)
			} else {
				replace = append(replace, it)
			}
			if len(it.BlockedBy) == 0 || it.DepFails > 0 {
				e.depReadable++
			}
		}
	}
	free, lookups := 0, 0
	for _, it := range append(replace, queued...) {
		blocked := len(it.BlockedBy) > 0 && it.DepFails == 0
		newItem := it.Phase == state.PhaseQueued
		switch {
		case blocked && !e.depRecheckDue(it, anyOpen, asked[it.Key], now):
			continue
		case !blocked && newItem && free >= slots:
			continue
		case e.depsClear(it):
			if newItem {
				free++
			}
			continue
		case lookups >= depLookups:
			return
		}
		lookups += e.readDeps(ctx, dr, it, anyOpen)
		if !e.depsOn() {
			return
		}
		if e.depsClear(it) && newItem {
			free++
		}
	}
}

// dropClosedDeps: while dependencies cannot be read, what an issue waits
// for is let go once it left the open list (the only source left; the list
// limit may hide an open one). Dependencies in another repository stay.
func (e *Engine) dropClosedDeps(anyOpen map[string]bool) {
	for _, it := range e.St.Items {
		if !depStage(it) || len(it.BlockedBy) == 0 {
			continue
		}
		left := slices.DeleteFunc(slices.Clone(it.BlockedBy), func(ref string) bool {
			key, here := strings.CutPrefix(ref, "#")
			return here && !anyOpen[key]
		})
		if len(left) < len(it.BlockedBy) {
			e.logf("%s: %s no longer open (dependencies are not read now)", it.ID, strings.Join(slices.DeleteFunc(slices.Clone(it.BlockedBy), func(r string) bool { return slices.Contains(left, r) }), ", "))
			it.BlockedBy = left
		}
	}
}

func (e *Engine) depRecheckDue(it *state.Item, anyOpen map[string]bool, asked bool, now time.Time) bool {
	every := depRecheck
	if asked {
		every = depRecheckAsk
	}
	for _, ref := range it.BlockedBy {
		key, here := strings.CutPrefix(ref, "#")
		if here && !anyOpen[key] {
			return true // that one closed (or the list lags: the read confirms)
		}
		if !here && every > depRecheckOut {
			every = depRecheckOut
		}
	}
	return now.Sub(it.DepsAt) >= every
}

// readDeps reads an issue's dependencies and returns how many CLI calls
// that took.
func (e *Engine) readDeps(ctx context.Context, dr tracker.DepReader, it *state.Item, anyOpen map[string]bool) int {
	deps, err := dr.BlockedBy(ctx, it.Key)
	calls := 1
	if errors.Is(err, tracker.ErrDepsUnsupported) {
		e.depsDown(err) // no need to wait for more issues to fail
		return calls
	}
	var open []string
	for _, d := range deps {
		if err != nil {
			break
		}
		if !strings.HasPrefix(d.Ref, "#") {
			calls++ // its state was looked up
		} else if !anyOpen[d.Key] && d.State == "" {
			calls++ // GetIssue below
		}
		var isOpen bool
		isOpen, err = e.depOpen(ctx, d, anyOpen)
		if isOpen {
			open = append(open, d.Ref)
		}
	}
	it.DepsAt = e.Now()
	if err != nil {
		it.DepFails++
		it.DepErr = oneLine(err.Error(), 300)
		e.logf("%s: reading its dependencies failed (%d in a row): %v (not dispatched)", it.ID, it.DepFails, err)
		return calls + e.depReadFailed(ctx, dr, it, err)
	}
	e.depFailed, e.depsOff = nil, time.Time{}
	delete(e.depBadControl, it.Key)
	if was := strings.Join(it.BlockedBy, ", "); was != strings.Join(open, ", ") || it.DepFails > 0 {
		if len(open) > 0 {
			e.logf("%s waits for %s", it.ID, strings.Join(open, ", "))
		} else if was != "" {
			e.logf("%s: its dependencies are closed (%s)", it.ID, was)
		}
	}
	it.BlockedBy, it.DepFails, it.DepErr = open, 0, ""
	if it.Phase == state.PhaseWorking {
		for _, ref := range open {
			if !slices.Contains(it.WaitedFor, ref) {
				it.WaitedFor = append(it.WaitedFor, ref)
			}
		}
	}
	return calls
}

// depOpen: whether a dependency is still open. The open list says so for
// this repository; missing from it is not proof of closure (list limits).
func (e *Engine) depOpen(ctx context.Context, d tracker.Dep, anyOpen map[string]bool) (bool, error) {
	if d.Key != "" && anyOpen[d.Key] {
		return true, nil
	}
	if d.State != "" {
		return d.State == "open", nil
	}
	if d.Key == "" {
		return false, fmt.Errorf("dependency %s: state unknown", d.Ref)
	}
	is, err := e.Tracker.GetIssue(ctx, d.Key)
	if err != nil {
		return false, fmt.Errorf("dependency %s: %w", d.Ref, err)
	}
	return is.State == "open", nil
}

func (e *Engine) excludedBy(labels []string) string {
	for _, l := range labels {
		for _, x := range e.Cfg.Tracker.ExcludeLabels {
			if strings.EqualFold(l, x) {
				return x
			}
		}
	}
	return ""
}

// classifyOpen puts every open issue in a class (caller holds e.mu; issues
// is the open list the tracker just returned).
func (e *Engine) classifyOpen(issues []tracker.Issue) []OpenIssue {
	now := e.Now()
	asked := map[string]bool{} // items with a question waiting for the coordinator
	for _, m := range e.St.OpenMessages() {
		if m.NeedsReply && m.ItemID != "" && m.ID != e.St.UnhandledMsg {
			asked[m.ItemID] = true
		}
	}
	raw := map[string]OpenIssue{}
	var keys []string
	for _, is := range issues {
		o := OpenIssue{Key: is.Key, Title: is.Title}
		o.Class, o.Why, o.Detail = e.rawClass(is)
		raw[is.Key] = o
		keys = append(keys, is.Key)
	}
	slices.SortFunc(keys, keyOrder)
	seen := map[string]state.Seen{}
	var out []OpenIssue
	for _, k := range keys {
		o := raw[k]
		since := now
		if s, ok := e.St.Unhandled[k]; ok && s.Class == o.Class {
			since = s.Since
		}
		if o.Class != openWorking && o.Class != openQueued {
			seen[k] = state.Seen{Class: o.Class, Since: since}
		}
		o.Since = since
		switch o.Class {
		case openDeps:
			o = e.depChain(o, raw)
			if o.Class == openWaiting && now.Sub(since) >= e.waitLimit() {
				o.Class, o.Detail = openPending, " for "+age(now.Sub(since))
				o.Do = "make sure that issue gets done, or remove the dependency"
			}
		case openHeld:
			if it := e.St.Items["issue-"+k]; it != nil && !asked[it.ID] && now.Sub(since) >= e.Cfg.Timing.StaleClaim.Duration {
				o.Class, o.Detail = openPending, " for "+age(now.Sub(since))
				o.Do = fmt.Sprintf("`sup unhold %s`, or `sup release` its workers and close the issue", it.ID)
			}
		case openWaiting:
			if now.Sub(since) >= e.waitLimit() {
				o.Class, o.Detail = openPending, " for "+age(now.Sub(since))
				o.Do = "take the label off once it no longer waits"
			}
		case openPending:
			if inc := e.Cfg.Tracker.IncludeLabels; len(inc) > 0 && strings.HasPrefix(o.Why, "no label") {
				o.Do = fmt.Sprintf("label it `%s`", inc[0])
			}
			if it := e.St.Items["issue-"+k]; it != nil && it.BaseWhy != "" {
				o.Do = e.baseDo(it)
			} else if it != nil && it.DepFails > 0 {
				o.Do = fmt.Sprintf("`sup spawn %s --issue %s` starts it without waiting for its dependencies; or fix what the error says (the %s CLI and its login)", nextRole(it), k, e.Tracker.Name())
			}
		}
		out = append(out, o)
	}
	e.St.Unhandled = seen
	return out
}

func (e *Engine) waitLimit() time.Duration {
	if d := e.Cfg.Timing.WaitLabel.Duration; d > 0 {
		return d
	}
	return 7 * 24 * time.Hour
}

// rawClass is an issue's class from its own state alone.
func (e *Engine) rawClass(is tracker.Issue) (class, why, detail string) {
	if it := e.St.Items["issue-"+is.Key]; it != nil {
		switch {
		case !it.Active():
			return openWorking, "finishing", ""
		case it.Foreign != nil:
			return openNotOurs, fmt.Sprintf("claimed by another supervisor (%s on %s)", it.Foreign.Agent, it.Foreign.Host), ""
		case it.BaseWhy != "":
			return openPending, it.BaseWhy, ""
		case it.Held:
			return openHeld, "held: " + orElse(it.HeldWhy, "no reason given"), ""
		case !depStage(it):
			return openWorking, it.Phase, ""
		case e.depGated(it) && e.depsOn() && it.DepFails >= depFailAsk:
			return openPending, "its dependencies cannot be read", ": " + it.DepErr
		case e.depGated(it) && e.depsOn() && it.DepFails > 0:
			return openQueued, "its dependencies could not be read, tried again", fmt.Sprintf(" (%d): %s", it.DepFails, it.DepErr)
		case e.depGated(it) && len(it.BlockedBy) > 0:
			return openDeps, "waits for " + strings.Join(it.BlockedBy, ", "), ""
		}
		if it.Phase != state.PhaseQueued {
			return openQueued, "its worker is gone; a new one takes over", ""
		}
		return openQueued, "waits for a free slot", ""
	}
	if x := e.excludedBy(is.Labels); x != "" {
		if config.WaitLabel(x) {
			return openWaiting, fmt.Sprintf("label `%s`", x), ""
		}
		return openParked, fmt.Sprintf("label `%s`", x), ""
	}
	tc := e.Cfg.Tracker
	if len(tc.Authors) > 0 && !anyFold([]string{is.Author}, tc.Authors) {
		return openNotOurs, "opened by " + orElse(is.Author, "an unknown author"), ""
	}
	if busy, who := e.assignedElsewhere(is); busy {
		return openNotOurs, "assigned to " + who, ""
	}
	if len(tc.IncludeLabels) > 0 && !anyFold(is.Labels, tc.IncludeLabels) {
		return openPending, "no label " + backticked(tc.IncludeLabels) + ", so it is not dispatched", ""
	}
	return openQueued, "not picked up yet", ""
}

// keyOrder sorts issue keys by number ("9" before "10", "P-9" before "P-10").
func keyOrder(a, b string) int {
	na, nb := keyNum(a), keyNum(b)
	if c := strings.Compare(na.prefix, nb.prefix); c != 0 {
		return c
	}
	if na.n != nb.n {
		return na.n - nb.n
	}
	return strings.Compare(a, b)
}

type splitKey struct {
	prefix string
	n      int
}

func keyNum(k string) splitKey {
	i := len(k)
	for i > 0 && k[i-1] >= '0' && k[i-1] <= '9' {
		i--
	}
	n, _ := strconv.Atoi(k[i:])
	return splitKey{k[:i], n}
}

func orElse(s, alt string) string {
	if s == "" {
		return alt
	}
	return s
}

// depChain follows what an issue waits for: fine while every dependency is
// worked on, queued or waits in turn for such; undecided when one is left
// alone or the chain runs in a circle.
func (e *Engine) depChain(o OpenIssue, raw map[string]OpenIssue) OpenIssue {
	path := []string{"#" + o.Key}
	var walk func(key string) (OpenIssue, string)
	walk = func(key string) (OpenIssue, string) {
		it := e.St.Items["issue-"+key]
		if it == nil {
			return OpenIssue{}, ""
		}
		external := ""
		for _, ref := range it.BlockedBy {
			k, here := strings.CutPrefix(ref, "#")
			if !here {
				external = ref
				continue
			}
			b, open := raw[k]
			if !open {
				continue // closed since it was read: the next read lets it go
			}
			if slices.Contains(path, ref) {
				return OpenIssue{Class: openPending, Why: "dependency cycle: " + strings.Join(append(path, ref), " → ")}, ""
			}
			switch b.Class {
			case openWorking, openQueued, openHeld:
				continue
			case openDeps:
				path = append(path, ref)
				if bad, ext := walk(k); bad.Class != "" {
					return bad, ""
				} else if ext != "" {
					external = ext
				}
				path = path[:len(path)-1]
			default:
				return OpenIssue{Class: openPending, Why: fmt.Sprintf("waits for %s, which is %s (%s)", ref, b.Class, b.Why)}, ""
			}
		}
		return OpenIssue{}, external
	}
	bad, external := walk(o.Key)
	switch {
	case bad.Class != "":
		o.Class, o.Why = bad.Class, bad.Why
		o.Do = "decide about the issue it waits for, or remove the dependency"
	case external != "":
		o.Class, o.Why = openWaiting, "waits for "+external+" in another repository"
	}
	return o
}

func age(d time.Duration) string {
	if d >= 48*time.Hour {
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
	return d.Round(time.Minute).String()
}

// askUnhandled keeps one open question listing the issues nothing will
// start, sent again only when that list changes. Caller holds e.mu.
func (e *Engine) askUnhandled(open []OpenIssue) {
	now := e.Now()
	var list []OpenIssue
	for _, o := range open {
		if o.Class == openPending && now.Sub(o.Since) >= pendingGrace {
			list = append(list, o)
		}
	}
	sig := ""
	for _, o := range list {
		sig += o.Key + " " + o.Why + "\n"
	}
	if sig == e.St.UnhandledSig {
		return
	}
	if m := e.St.Message(e.St.UnhandledMsg); m != nil && m.Closed.IsZero() {
		m.Closed, m.Resolution = now, "superseded"
		if sig == "" {
			m.Resolution = "every issue it listed is handled"
		}
	}
	e.St.UnhandledSig, e.St.UnhandledMsg = sig, 0
	if sig == "" {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d open issue(s) are not worked on, and nothing will start them:\n", len(list))
	for _, o := range list {
		fmt.Fprintf(&b, "- #%s %q: %s%s.", o.Key, oneLine(o.Title, 80), o.Why, o.Detail)
		if o.Do != "" {
			fmt.Fprintf(&b, " To go on: %s.", o.Do)
		}
		b.WriteString("\n")
	}
	b.WriteString("Decide each one: get it going as above, or close it with a comment that says why")
	if p := e.Cfg.Tracker.ParkLabel(); p != "" {
		fmt.Fprintf(&b, ", or label it `%s` to leave it for later", p)
	}
	b.WriteString(".")
	if _, ok := e.Tracker.(tracker.DepReader); ok {
		how := "in the tracker"
		if d := tracker.Deps(e.Tracker.Name()); d != "" {
			how = "(" + d + ")"
		}
		fmt.Fprintf(&b, " One that has to wait for another issue: mark the dependency %s and still get it going now; it starts by itself once those are closed. Don't answer \"later, once X is done\": nothing brings you back to it.", how)
	}
	b.WriteString(" This question is replaced when the list changes.")
	e.St.UnhandledMsg = e.msg(state.MsgQuestion, "supervisor", "", b.String(), true).ID
}

// idleNotice tells the coordinator once that no work is left, and what is
// still open on purpose; again when that changes. done: nothing is worked
// on, queued, waiting for the team or undecided. Caller holds e.mu.
func (e *Engine) idleNotice(open []OpenIssue, done bool) {
	if !done {
		e.St.IdleSig, e.St.AllDoneNotice = "", false
		return
	}
	groups := map[string][]string{}
	sig := "closed"
	if len(open) > 0 {
		sig = ""
	}
	notOurs := 0
	for _, o := range open {
		if o.Class == openNotOurs {
			notOurs++ // other people's issues: how many, not which (sup status lists them)
			continue
		}
		groups[o.Class] = append(groups[o.Class], fmt.Sprintf("#%s (%s%s)", o.Key, o.Why, o.Detail))
		sig += o.Key + " " + o.Class + "\n"
	}
	if notOurs > 0 {
		groups[openNotOurs] = []string{fmt.Sprintf("%d issue(s), see `sup status`", notOurs)}
		sig += fmt.Sprintf("not ours %d\n", notOurs)
	}
	if e.St.IdleSig == "" && e.St.AllDoneNotice && sig == "closed" {
		e.St.IdleSig = sig // sent by the version before IdleSig
	}
	if sig == e.St.IdleSig {
		return
	}
	e.St.IdleSig = sig
	if sig == "closed" {
		e.msgNow("supervisor", "", "All issues and PRs are closed. The team is idle and waits for new issues.")
		return
	}
	var b strings.Builder
	b.WriteString("No work left for the team. These issues are open but left alone on purpose:")
	classes := make([]string, 0, len(groups))
	for c := range groups {
		classes = append(classes, c)
	}
	sort.Strings(classes)
	for _, c := range classes {
		fmt.Fprintf(&b, "\n- %s: %s", c, strings.Join(groups[c], ", "))
	}
	if e.Roles["qa"] != nil && (e.Cfg.Policy.QAFull || e.Cfg.Policy.QAMilestones) {
		b.WriteString("\nAcceptance (of a milestone, or of everything) starts by itself only once every issue in it is closed, these too; " +
			"`sup spawn qa --milestone <title>` or `sup spawn qa --all` starts it now.")
	}
	e.msgNow("supervisor", "", b.String())
}

// teamDone: no open issue is worked on, queued, waiting for the team or
// undecided.
func teamDone(open []OpenIssue) bool {
	for _, o := range open {
		switch o.Class {
		case openWorking, openQueued, openHeld, openDeps, openPending:
			return false
		}
	}
	return true
}
