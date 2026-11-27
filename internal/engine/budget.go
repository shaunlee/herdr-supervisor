package engine

import (
	"maps"
	"slices"

	"github.com/shaun/supervisor/internal/capacity"
	"github.com/shaun/supervisor/internal/state"
)

// slotBudget is the one account of which needs may start now: their
// role's cap ([roles.<role>] max_agents), max_agents for new items, and
// the machine's CPU and memory. A need takes its slots only when it
// starts. dispatch, checkDeps (which dependencies are worth reading now)
// and the status views all go through it, so they cannot disagree.
type slotBudget struct {
	e                *Engine
	newLeft, anyLeft int
	dNew, dAny       capacity.Decision
	running          map[string]int // agents per role when the budget was made
	taken            map[string]int // per role: needs started on this budget
}

// wait is what holds a need back.
type wait int

const (
	startNow wait = iota
	waitRole      // its role is at its max_agents
	waitSlot      // max_agents or the machine is full
	waitDeps      // its dependencies are open, or not read yet
)

// depState: how far the issue's dependencies let it start.
type depState int

const (
	depsReady   depState = iota // nothing to wait for (or not an issue that waits)
	depsUnread                  // not read yet (or read too long ago, or the read failed)
	depsBlocked                 // waits for open issues
)

func (e *Engine) depState(it *state.Item) depState {
	switch {
	case !e.depWait(it):
		return depsReady
	case len(it.BlockedBy) > 0 && it.DepFails == 0:
		return depsBlocked
	}
	return depsUnread
}

// budget counts the machine's free slots from sample.
func (e *Engine) budget(sample capacity.Sample) *slotBudget {
	b := e.roleBudget()
	l := e.Cfg.Limits
	lim := capacity.Limits{MaxAgents: l.MaxAgents, MaxLoad: l.MaxLoad, MaxMem: l.MaxMem, AgentMemMB: l.AgentMemMB}
	b.dNew = capacity.Decide(sample, lim, len(e.St.Agents))
	lim.MaxAgents = 1 << 20
	b.dAny = capacity.Decide(sample, lim, len(e.St.Agents))
	b.newLeft, b.anyLeft = b.dNew.Slots, b.dAny.Slots
	return b
}

// roleBudget counts role caps only, as if the machine had room: what
// would start, and what waits for its role whatever the machine has.
func (e *Engine) roleBudget() *slotBudget {
	b := &slotBudget{e: e, newLeft: 1 << 30, anyLeft: 1 << 30, running: map[string]int{}, taken: map[string]int{}}
	for _, a := range e.St.Agents {
		b.running[a.Role]++
	}
	return b
}

// room is what nd waits for, its dependencies aside. A worker rejoining
// an item whose reviewer is still there is not held by its role's cap:
// that reviewer holds a reviewer slot while it waits for the worker, and
// the role's slots may be held by workers waiting for a reviewer.
func (b *slotBudget) room(nd need) wait {
	limit := b.e.Cfg.RoleCap(nd.role)
	if limit > 0 && !b.e.rejoinsReview(nd) && b.running[nd.role]+b.taken[nd.role] >= limit {
		return waitRole
	}
	if b.anyLeft <= 0 || !nd.inFlight && b.newLeft <= 0 {
		return waitSlot
	}
	return startNow
}

func (b *slotBudget) take(nd need) {
	b.anyLeft--
	b.newLeft--
	b.taken[nd.role]++
}

// admit says whether nd starts now, and takes its slots if it does.
func (b *slotBudget) admit(nd need) wait {
	if nd.deps == depsBlocked {
		return waitDeps
	}
	w := b.room(nd)
	if nd.deps == depsUnread && w != waitRole {
		return waitDeps // (read when it could start: checkDeps)
	}
	if w == startNow {
		b.take(nd)
	}
	return w
}

// slotReason names what the needs that wait for a slot wait for.
func (b *slotBudget) slotReason() string {
	if b.anyLeft <= 0 {
		return b.dAny.Reason
	}
	return b.dNew.Reason
}

func (e *Engine) rejoinsReview(nd need) bool {
	return nd.slot == "worker" && nd.it.Reviewer != "" && e.St.Agents[nd.it.Reviewer] != nil
}

// roleWaits: as if the machine had room, how many needs would start, and
// which wait for their role's cap. Caller holds e.mu.
func (e *Engine) roleWaits() (start int, capped []need) {
	b := e.roleBudget()
	for _, nd := range e.needs() {
		switch b.admit(nd) {
		case startNow:
			start++
		case waitRole:
			capped = append(capped, nd)
		}
	}
	return start, capped
}

// logRoleWaits logs the needs held back by role caps when their number
// changes (a role at its cap is normal and lasts).
func (e *Engine) logRoleWaits(waiting map[string]int) {
	for _, role := range slices.Sorted(maps.Keys(waiting)) {
		if n := waiting[role]; n != e.roleWaitLogged[role] {
			e.logf("capacity: %d %s need(s) waiting (roles.%s.max_agents=%d)", n, role, role, e.Cfg.RoleCap(role))
		}
	}
	e.roleWaitLogged = waiting
}
