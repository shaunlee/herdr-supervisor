package engine

import (
	"fmt"
	"slices"
	"strconv"

	"github.com/shaunlee/herdr-supervisor/internal/state"
)

// leaveBehind notes agents that no item of ours will clean up after. What they
// recorded is looked at once their panes are gone: until then they may still
// create and record more.
func (e *Engine) leaveBehind(label string, agents ...string) {
	for _, n := range agents {
		if n == "" || slices.ContainsFunc(e.St.LeftBehind, func(lb state.LeftBehind) bool { return lb.Agent == n }) {
			continue
		}
		e.St.LeftBehind = append(e.St.LeftBehind, state.LeftBehind{Label: label, Agent: n})
		e.Kick()
	}
}

// handOverRecords takes the cleanup off an item whose work is not ours any
// more. Call it before its agents are released: one that is still starting is
// known only by its slot.
func (e *Engine) handOverRecords(it *state.Item) {
	e.leaveBehind(e.itemLabel(it), append(itemAgents(it), it.Worker, it.Reviewer)...)
	it.WorkerNames, it.ReviewerNames = nil, nil
}

func (e *Engine) dropItem(it *state.Item) {
	e.handOverRecords(it)
	delete(e.St.Items, it.ID)
}

// beingSwept: an agent stopped while it was starting is noted twice, by the
// item that lost it and by its own cancelled start.
func (e *Engine) beingSwept(agent string) bool {
	for _, it := range e.St.Items {
		if it.SweepOf != "" && it.Active() && slices.Contains(it.WorkerNames, agent) {
			return true
		}
	}
	return false
}

// sweepLeftBehind queues one cleanup task per piece of work whose stopped
// agents left something unmarked. It has its own item, so it neither waits for
// the work it came from nor touches it.
func (e *Engine) sweepLeftBehind() {
	type group struct {
		label    string
		agents   []string
		unmarked bool
	}
	var wait []state.LeftBehind
	var groups []*group
	for _, lb := range e.St.LeftBehind {
		if e.beingSwept(lb.Agent) {
			continue
		}
		if e.St.Agents[lb.Agent] != nil || e.paneLeft(lb.Agent) {
			wait = append(wait, lb)
			continue
		}
		open, _, err := recordLines(e.resourceRecord(lb.Agent))
		if err != nil {
			e.askUnreadableRecord(&lb, err)
			wait = append(wait, lb)
			continue
		}
		if lb.Asked != 0 {
			e.closeMsgs("the record can be read again", func(m *state.Message) bool { return m.ID == lb.Asked })
		}
		i := slices.IndexFunc(groups, func(g *group) bool { return g.label == lb.Label })
		if i < 0 {
			i, groups = len(groups), append(groups, &group{label: lb.Label})
		}
		groups[i].agents = append(groups[i].agents, lb.Agent)
		groups[i].unmarked = groups[i].unmarked || len(open) > 0
	}
	e.St.LeftBehind = wait
	for _, g := range groups {
		it := e.cleanupTask(g.label, g.agents)
		if g.unmarked {
			e.queueCleanup(it)
		} else {
			e.settleRecords(it)
		}
	}
}

func (e *Engine) askUnreadableRecord(lb *state.LeftBehind, err error) {
	if lb.Asked != 0 {
		return
	}
	lb.Asked = e.msg(state.MsgFailed, "supervisor", "", fmt.Sprintf(
		"%s was stopped on %s, and its resource record cannot be read: %v. What it created may still be running. "+
			"It is tried again by itself, and this closes once it can be read; make %s readable, or delete it once what it lists is gone.",
		lb.Agent, lb.Label, err, e.resourceRecord(lb.Agent)), true).ID
}

func (e *Engine) cleanupTask(label string, agents []string) *state.Item {
	now := e.Now()
	return &state.Item{Kind: state.KindTask, Role: e.roleFor(nil), Task: "Remove what agents left behind on " + label, SweepOf: label,
		Phase: state.PhaseCleanup, LeftoverSweep: true, WorkerNames: agents, Created: now, Updated: now}
}

func (e *Engine) queueCleanup(it *state.Item) {
	it.Key = strconv.Itoa(e.St.NextTask)
	it.ID = "task-" + it.Key
	e.St.NextTask++
	e.St.Items[it.ID] = it
	e.msg(state.MsgFYI, "supervisor", it.ID, fmt.Sprintf(
		"Agents stopped on %s left resources behind. %s removes what they recorded.", it.SweepOf, it.ID), false)
}
