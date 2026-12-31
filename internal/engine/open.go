package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/capacity"
	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

const (
	openWorking = "working"
	openQueued  = "queued"
	openHeld    = "held"
	openDeps    = "dependencies"
	openParked  = "parked"
	openWaiting = "waiting"
	openNotOurs = "not ours"
	openPending = "undecided"

	depFresh       = 10 * time.Minute
	depRecheck     = time.Hour
	depRecheckOut  = 15 * time.Minute
	depLookups     = 5
	depRecheckAsk  = time.Minute
	depFailAsk     = 3
	pendingGrace   = 10 * time.Minute
	depsRetry      = time.Hour
	depsDownIssues = 3
	depsDownAfter  = 2 * time.Minute
)

type OpenIssue struct {
	Key    string    `json:"key"`
	Title  string    `json:"title"`
	Class  string    `json:"class"`
	Why    string    `json:"why"`
	Detail string    `json:"detail,omitempty"`
	Since  time.Time `json:"since"`
	Do     string    `json:"do,omitempty"`
}

func (e *Engine) depGated(it *state.Item) bool {
	_, ok := e.Tracker.(tracker.DepReader)
	return ok && it.Kind == state.KindIssue && !it.Priority
}

func depStage(it *state.Item) bool {
	return it.Active() && it.Worker == "" && it.PR == 0 && (it.Phase == state.PhaseQueued || it.Phase == state.PhaseWorking)
}

func workerLeft(it *state.Item) {
	it.Worker = ""
	if it.PR == 0 {
		it.DepsAt = time.Time{}
	}
}

func (e *Engine) depWait(it *state.Item) bool {
	return depStage(it) && e.depGated(it) && !e.depsClear(it)
}

func (e *Engine) depsOn() bool { return e.depsOff.IsZero() || e.Now().Sub(e.depsOff) >= depsRetry }

func (e *Engine) depsClear(it *state.Item) bool {
	if !e.depsOn() || !e.trackerOK {
		return len(it.BlockedBy) == 0
	}
	return it.DepFails == 0 && len(it.BlockedBy) == 0 && !it.DepsAt.IsZero() && e.Now().Sub(it.DepsAt) < depFresh
}

func (e *Engine) depsDown(err error) {
	e.depsOff, e.depFailed = e.Now(), nil
	e.logf("dependencies cannot be read: %v (dispatching without the unread ones for %s)", err, depsRetry)
	e.notice("deps-unsupported", 24*time.Hour, state.MsgFYI, "", fmt.Sprintf(
		"Dependencies (\"blocked by\") cannot be read from the %s tracker: %v. Issues whose dependencies were not read before are dispatched without waiting for them; "+
			"issues already known to wait keep waiting. Tried again every hour. Check the CLI version, its login, and whether the repository has issue dependencies enabled.", e.Tracker.Name(), err), false)
}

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
			e.depFailed = nil
			return calls
		}
		if e.depBadControl == nil {
			e.depBadControl = map[string]bool{}
		}
		e.depBadControl[c.Key] = true
	}
	if (controls > 0 || len(e.depFailed) >= min(depsDownIssues, max(e.depReadable, 1))) && (e.Now().Sub(e.depFailedFrom) >= depsDownAfter || !e.depsOff.IsZero()) {
		e.depsDown(err)
	}
	return calls
}

func (e *Engine) depControl(it *state.Item) *state.Item {
	var best *state.Item
	for _, c := range e.St.Items {
		if c.Kind == state.KindIssue && c.Key != it.Key && !e.depBadControl[c.Key] && !c.DepsAt.IsZero() && c.DepFails == 0 && (best == nil || c.DepsAt.After(best.DepsAt)) {
			best = c
		}
	}
	return best
}

func (e *Engine) checkDeps(ctx context.Context, anyOpen map[string]bool, sample capacity.Sample) {
	dr, ok := e.Tracker.(tracker.DepReader)
	if !ok {
		return
	}
	if !e.depsOn() {
		e.dropClosedDeps(anyOpen)
		return
	}
	now, asked := e.Now(), map[string]bool{}
	for _, o := range e.lastOpen {
		asked[o.Key] = o.Class == openPending
	}
	ns := e.needs()
	e.depReadable = 0
	for _, nd := range ns {
		if depStage(nd.it) && e.depGated(nd.it) && nd.deps != depsBlocked {
			e.depReadable++
		}
	}
	b, lookups := e.budget(sample), 0
	for _, nd := range ns {
		switch nd.deps {
		case depsReady:
			b.admit(nd)
			continue
		case depsBlocked:
			if !e.depRecheckDue(nd.it, anyOpen, asked[nd.it.Key], now) {
				continue
			}
		case depsUnread:
			if b.room(nd) != startNow {
				continue
			}
		}
		if lookups >= depLookups {
			return
		}
		lookups += e.readDeps(ctx, dr, nd.it, anyOpen)
		if !e.depsOn() {
			return
		}
		if e.depsClear(nd.it) && b.room(nd) == startNow {
			b.take(nd)
		}
	}
}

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
			dropped := slices.DeleteFunc(slices.Clone(it.BlockedBy), func(r string) bool { return slices.Contains(left, r) })
			e.logf("%s: %s no longer open (dependencies are not read now)", it.ID, strings.Join(dropped, ", "))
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
		if key, here := strings.CutPrefix(ref, "#"); here && !anyOpen[key] {
			return true
		} else if !here {
			every = min(every, depRecheckOut)
		}
	}
	return now.Sub(it.DepsAt) >= every
}

func (e *Engine) readDeps(ctx context.Context, dr tracker.DepReader, it *state.Item, anyOpen map[string]bool) int {
	deps, err := dr.BlockedBy(ctx, it.Key)
	calls := 1
	if errors.Is(err, tracker.ErrDepsUnsupported) {
		e.depsDown(err)
		return calls
	}
	var open []string
	for _, d := range deps {
		if err != nil {
			break
		}
		if !strings.HasPrefix(d.Ref, "#") || (!anyOpen[d.Key] && d.State == "") {
			calls++
		}
		var isOpen bool
		if isOpen, err = e.depOpen(ctx, d, anyOpen); isOpen {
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

// parkLabel is the label that leaves a held issue alone on purpose. Only one
// nobody works on, with no PR: labelling it does not stop work under way.
func (e *Engine) parkLabel(it *state.Item, labels []string) string {
	if !it.Held || it.Worker != "" || it.Reviewer != "" || it.PR != 0 {
		return ""
	}
	if x := e.excludedBy(labels); x != "" && !config.WaitLabel(x) {
		return x
	}
	return ""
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

func (e *Engine) classifyOpen(issues []tracker.Issue) []OpenIssue {
	now, asked := e.Now(), map[string]bool{}
	for _, m := range e.St.OpenMessages() {
		if m.NeedsReply && m.ItemID != "" && m.ID != e.St.UnhandledMsg {
			asked[m.ItemID] = true
		}
	}
	raw, keys := map[string]OpenIssue{}, make([]string, 0, len(issues))
	for _, is := range issues {
		c, w, d := e.rawClass(is)
		raw[is.Key] = OpenIssue{Key: is.Key, Title: is.Title, Class: c, Why: w, Detail: d}
		keys = append(keys, is.Key)
	}
	slices.SortFunc(keys, keyOrder)
	seen := map[string]state.Seen{}
	var out []OpenIssue
	for _, k := range keys {
		o, since := raw[k], now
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
				o.Class, o.Detail, o.Do = openPending, " for "+age(now.Sub(since)), "make sure that issue gets done, or remove the dependency"
			}
		case openHeld:
			if it := e.St.Items["issue-"+k]; it != nil && !asked[it.ID] && now.Sub(since) >= e.Cfg.Timing.StaleClaim.Duration {
				o.Class, o.Detail, o.Do = openPending, " for "+age(now.Sub(since)), fmt.Sprintf("`sup unhold %s`, or `sup release` its workers and close the issue", it.ID)
			}
		case openWaiting:
			if now.Sub(since) >= e.waitLimit() {
				o.Class, o.Detail, o.Do = openPending, " for "+age(now.Sub(since)), "take the label off once it no longer waits"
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
	return positive(e.Cfg.Timing.WaitLabel.Duration, 7*24*time.Hour)
}

func (e *Engine) rawClass(is tracker.Issue) (class, why, detail string) {
	if it := e.St.Items["issue-"+is.Key]; it != nil {
		switch {
		case !it.Active():
			return openWorking, "finishing", ""
		case it.Foreign != nil:
			return openNotOurs, fmt.Sprintf("claimed by another supervisor (%s on %s)", it.Foreign.Agent, it.Foreign.Host), ""
		case e.parkLabel(it, is.Labels) != "":
			return openParked, fmt.Sprintf("label `%s`", e.parkLabel(it, is.Labels)), ", held"
		case it.BaseWhy != "":
			return openPending, it.BaseWhy, ""
		case it.Held:
			return openHeld, "held: " + cmp.Or(it.HeldWhy, "no reason given"), ""
		case it.Phase == state.PhaseChoosing:
			return openWorking, "waits for a human to pick its design direction", ""
		case !depStage(it):
			return openWorking, it.Phase, ""
		case e.depGated(it) && e.depsOn() && it.DepFails >= depFailAsk:
			return openPending, "its dependencies cannot be read", ": " + it.DepErr
		case e.depGated(it) && e.depsOn() && it.DepFails > 0:
			return openQueued, "its dependencies could not be read, tried again", fmt.Sprintf(" (%d): %s", it.DepFails, it.DepErr)
		case e.depGated(it) && len(it.BlockedBy) > 0:
			return openDeps, "waits for " + strings.Join(it.BlockedBy, ", "), ""
		case it.Phase != state.PhaseQueued:
			return openQueued, "its worker is gone; a new one takes over", ""
		default:
			return openQueued, "waits for a free slot", ""
		}
	}
	if x := e.excludedBy(is.Labels); x != "" {
		if config.WaitLabel(x) {
			return openWaiting, fmt.Sprintf("label `%s`", x), ""
		}
		return openParked, fmt.Sprintf("label `%s`", x), ""
	}
	tc := e.Cfg.Tracker
	switch {
	case len(tc.Authors) > 0 && !anyFold([]string{is.Author}, tc.Authors):
		return openNotOurs, "opened by " + cmp.Or(is.Author, "an unknown author"), ""
	case func() bool { b, _ := e.assignedElsewhere(is); return b }():
		_, who := e.assignedElsewhere(is)
		return openNotOurs, "assigned to " + who, ""
	case len(tc.IncludeLabels) > 0 && !anyFold(is.Labels, tc.IncludeLabels):
		return openPending, "no label " + backticked(tc.IncludeLabels) + ", so it is not dispatched", ""
	}
	return openQueued, "not picked up yet", ""
}

func keyOrder(a, b string) int {
	pa, na := keyNum(a)
	pb, nb := keyNum(b)
	return cmp.Or(strings.Compare(pa, pb), cmp.Compare(na, nb), strings.Compare(a, b))
}

func keyNum(k string) (string, int) {
	i := len(k)
	for i > 0 && k[i-1] >= '0' && k[i-1] <= '9' {
		i--
	}
	n, _ := strconv.Atoi(k[i:])
	return k[:i], n
}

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
				continue
			}
			if slices.Contains(path, ref) {
				return OpenIssue{Class: openPending, Why: "dependency cycle: " + strings.Join(append(path, ref), " → ")}, ""
			}
			switch b.Class {
			case openWorking, openQueued, openHeld:
			case openDeps:
				path = append(path, ref)
				if bad, ext := walk(k); bad.Class != "" {
					return bad, ""
				} else if ext != "" {
					external = ext
				}
				path = path[:len(path)-1]
			default:
				if b.Class == openNotOurs && e.workedElsewhere(k) {
					continue
				}
				return OpenIssue{Class: openPending, Why: fmt.Sprintf("waits for %s, which is %s (%s)", ref, b.Class, b.Why)}, ""
			}
		}
		return OpenIssue{}, external
	}
	bad, external := walk(o.Key)
	switch {
	case bad.Class != "":
		o.Class, o.Why, o.Do = bad.Class, bad.Why, "decide about the issue it waits for, or remove the dependency"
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

func (e *Engine) askUnhandled(open []OpenIssue) {
	now, sig := e.Now(), ""
	var list []OpenIssue
	for _, o := range open {
		if o.Class == openPending && now.Sub(o.Since) >= pendingGrace {
			list = append(list, o)
			sig += o.Key + " " + o.Why + "\n"
		}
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
		b.WriteByte('\n')
	}
	b.WriteString("Decide each one: get it going as above, or close it with a comment that says why")
	if p := e.Cfg.Tracker.ParkLabel(); p != "" {
		fmt.Fprintf(&b, ", or label it `%s` to leave it for later", p)
	}
	b.WriteByte('.')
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

func (e *Engine) idleNotice(open []OpenIssue, done bool) {
	if !done {
		e.St.IdleSig, e.St.AllDoneNotice = "", false
		return
	}
	groups, sig, notOurs := map[string][]string{}, "closed", 0
	if len(open) > 0 {
		sig = ""
	}
	for _, o := range open {
		if o.Class == openNotOurs {
			notOurs++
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
		e.St.IdleSig = sig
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
	for _, c := range slices.Sorted(maps.Keys(groups)) {
		fmt.Fprintf(&b, "\n- %s: %s", c, strings.Join(groups[c], ", "))
	}
	if e.Roles["qa"] != nil && (e.Cfg.Policy.QAFull || e.Cfg.Policy.QAMilestones) {
		b.WriteString("\nAcceptance (of a milestone, or of everything) starts by itself only once every issue in it is closed, these too; " +
			"`sup spawn qa --milestone <title>` or `sup spawn qa --all` starts it now.")
	}
	e.msgNow("supervisor", "", b.String())
}

func teamDone(open []OpenIssue) bool {
	return !slices.ContainsFunc(open, func(o OpenIssue) bool {
		return o.Class == openWorking || o.Class == openQueued || o.Class == openHeld || o.Class == openDeps || o.Class == openPending
	})
}
