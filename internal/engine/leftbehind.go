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
	agents = slices.DeleteFunc(slices.Compact(slices.Sorted(slices.Values(agents))), func(n string) bool { return n == "" })
	if len(agents) == 0 {
		return
	}
	e.St.LeftBehind = append(e.St.LeftBehind, state.LeftBehind{Label: label, Agents: agents})
	e.Kick()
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

// sweepLeftBehind queues one cleanup task for each group of agents that left
// something unmarked. It has its own item, so it neither waits for the work it
// came from nor touches it.
func (e *Engine) sweepLeftBehind() {
	var wait []state.LeftBehind
	for _, lb := range e.St.LeftBehind {
		if slices.ContainsFunc(lb.Agents, func(n string) bool { return e.St.Agents[n] != nil || e.paneLeft(n) }) {
			wait = append(wait, lb)
			continue
		}
		lb.Agents = slices.DeleteFunc(lb.Agents, e.beingSwept)
		if len(lb.Agents) == 0 {
			continue
		}
		now := e.Now()
		it := &state.Item{Kind: state.KindTask, Role: e.roleFor(nil), Task: "Remove what agents left behind on " + lb.Label, SweepOf: lb.Label,
			Phase: state.PhaseCleanup, LeftoverSweep: true, WorkerNames: lb.Agents, Created: now, Updated: now}
		if len(e.openRecords(it)) == 0 {
			e.settleRecords(it)
			continue
		}
		it.Key = strconv.Itoa(e.St.NextTask)
		it.ID = "task-" + it.Key
		e.St.NextTask++
		e.St.Items[it.ID] = it
		e.msg(state.MsgFYI, "supervisor", it.ID, fmt.Sprintf(
			"Agents stopped on %s left resources behind. %s removes what they recorded.", lb.Label, it.ID), false)
	}
	e.St.LeftBehind = wait
}
