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
	var wait []state.LeftBehind
	var labels []string
	gone := map[string][]string{}
	for _, lb := range e.St.LeftBehind {
		if e.beingSwept(lb.Agent) {
			continue
		}
		if e.St.Agents[lb.Agent] != nil || e.paneLeft(lb.Agent) || !e.recordReadable(lb) {
			wait = append(wait, lb)
			continue
		}
		if gone[lb.Label] == nil {
			labels = append(labels, lb.Label)
		}
		gone[lb.Label] = append(gone[lb.Label], lb.Agent)
	}
	e.St.LeftBehind = wait
	for _, label := range labels {
		e.sweepAfter(label, gone[label])
	}
}

func (e *Engine) recordReadable(lb state.LeftBehind) bool {
	path := e.resourceRecord(lb.Agent)
	_, _, err := recordLines(path)
	if err != nil {
		e.notice("record-"+lb.Agent, e.Cfg.Timing.StaleClaim.Duration, state.MsgFailed, "", fmt.Sprintf(
			"%s was stopped on %s, and its resource record cannot be read: %v. What it created may still be running. "+
				"It is tried again by itself; make %s readable, or delete it once what it lists is gone.", lb.Agent, lb.Label, err, path), true)
		return false
	}
	delete(e.St.Notices, "record-"+lb.Agent)
	return true
}

func (e *Engine) sweepAfter(label string, agents []string) {
	now := e.Now()
	it := &state.Item{Kind: state.KindTask, Role: e.roleFor(nil), Task: "Remove what agents left behind on " + label, SweepOf: label,
		Phase: state.PhaseCleanup, LeftoverSweep: true, WorkerNames: agents, Created: now, Updated: now}
	if len(e.openRecords(it)) == 0 {
		e.settleRecords(it)
		return
	}
	it.Key = strconv.Itoa(e.St.NextTask)
	it.ID = "task-" + it.Key
	e.St.NextTask++
	e.St.Items[it.ID] = it
	e.msg(state.MsgFYI, "supervisor", it.ID, fmt.Sprintf(
		"Agents stopped on %s left resources behind. %s removes what they recorded.", label, it.ID), false)
}
