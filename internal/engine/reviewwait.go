package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/shaun/supervisor/internal/state"
)

// A worker's question can change its PR (the owner may want something else
// on the page they were asked to confirm), so the PR is not reviewed until
// the question is settled: answered, and the worker done acting on the
// answer (it reports, asks again, ends its turn, or goes). No reviewer
// starts meanwhile, one already on it goes (sup cannot undo a merge, only
// keep it from happening), and dispatch starts the next once it is settled.
// An open question stays the gate when its worker goes meanwhile.

// reviewWait says why the item's PR is not reviewed now, or "" when it may
// be. Caller holds e.mu.
func (e *Engine) reviewWait(it *state.Item) string {
	if m := e.reviewQuestion(it); m != nil {
		return fmt.Sprintf("question #%d from its worker waits for an answer", m.ID)
	}
	if e.answerTurn(it) != nil {
		return fmt.Sprintf("its worker %s is acting on the answer to its question", it.AnswerTurn)
	}
	return ""
}

// reviewable: the item's PR is open and may still be reviewed.
func reviewable(it *state.Item) bool {
	switch it.Phase {
	case state.PhasePROpen, state.PhaseReviewing, state.PhaseFixing:
		return it.PR > 0
	}
	return false
}

// reviewQuestion is the worker's open question the PR waits for, or nil.
func (e *Engine) reviewQuestion(it *state.Item) *state.Message {
	for _, m := range e.St.OpenMessages() {
		if m.ItemID == it.ID && m.HoldsReview && m.NeedsReply {
			return m
		}
	}
	return nil
}

// answerTurn is the worker still acting on an answer, or nil (also when it
// is gone).
func (e *Engine) answerTurn(it *state.Item) *state.Agent {
	return e.St.Agents[it.AnswerTurn]
}

// answerTurnOver ends the answer turn of an idle worker: its turn after the
// answer is over once it is idle past the grace after the answer arrived
// (a status read before it started on the answer is not the end of it).
// With nothing changed, it owes no report while its PR is reviewed.
// Caller holds e.mu.
func (e *Engine) answerTurnOver(a *state.Agent, now time.Time) {
	it := e.itemOf(a)
	if it == nil || it.AnswerTurn != a.Name {
		return
	}
	grace := e.Cfg.Timing.IdleGrace.Duration
	if now.Sub(a.StatusSince) < grace || now.Sub(a.LastPrompt) < grace {
		return
	}
	it.AnswerTurn = ""
	if it.Phase == state.PhasePROpen || it.Phase == state.PhaseReviewing {
		a.Expecting = false
	}
	e.logf("%s: %s ended its turn after the answer; PR #%d may be reviewed", it.ID, a.Name, it.PR)
	e.Kick()
}

// workerAsked makes m, a question from agent a, the gate of its item's
// review when a works the item. A reviewer on the PR goes, unless it only
// waits for fixes (it merges nothing before they are pushed, and a push
// while the question waits sends it away then). Caller holds e.mu.
func (e *Engine) workerAsked(ctx context.Context, a *state.Agent, m *state.Message) {
	it := e.St.Items[a.ItemID]
	if it == nil || !it.Active() || it.Worker != a.Name {
		return
	}
	m.HoldsReview = true
	if !reviewable(it) {
		return // (merged already: the question holds no review)
	}
	note := fmt.Sprintf("PR #%d is not reviewed until you answer this (`sup answer %d`) or close it (`sup ack %d`)", it.PR, m.ID, m.ID)
	if it.Phase != state.PhaseFixing {
		if gone := e.stopReview(ctx, it, m); gone != "" {
			note += fmt.Sprintf("; its reviewer %s was released, and the review goes on after that", gone)
		}
	}
	m.Text += "\n\n(" + note + ": the answer may change it.)"
}

// stopReview takes the reviewer off the item's PR while m waits, and
// returns the name of one that was at work. Caller holds e.mu.
func (e *Engine) stopReview(ctx context.Context, it *state.Item, m *state.Message) string {
	rv := e.St.Agents[it.Reviewer]
	switch {
	case it.Reviewer == "":
	case rv == nil || !rv.Ready:
		it.Reviewer = "" // a spawn in flight is cancelled when it completes
		e.logf("%s: the reviewer being started is not wanted: the PR waits for the answer to #%d", it.ID, m.ID)
	default:
		e.release(ctx, rv, fmt.Sprintf("PR #%d waits for the answer to #%d from its worker", it.PR, m.ID))
		return rv.Name
	}
	return ""
}

// askDueReviews asks the coordinator for the reviews that waited for a
// worker's question, however it was settled (answered, acked, unheld after
// an escalation). Caller holds e.mu.
func (e *Engine) askDueReviews() {
	for _, it := range e.St.SortedItems() {
		if !it.ReviewAskDue || e.reviewWait(it) != "" || it.Held {
			continue // (held: asked once it is unheld)
		}
		it.ReviewAskDue = false
		if it.Active() && it.Phase == state.PhasePROpen && it.Reviewer == "" && !e.Cfg.Policy.AutoReview && !it.Priority && !e.directionMissing(it) {
			e.askReview(it)
		}
	}
}

// questionClosed: a review that waited for m may start now (or once the
// worker acted on the answer).
func (e *Engine) questionClosed(m *state.Message) {
	if m.HoldsReview {
		e.Kick()
	}
}

func errReviewWaits(it *state.Item, why string) error {
	return fmt.Errorf("PR #%d of %s is not reviewed yet: %s (the answer may change the PR). "+
		"A waiting question: answer it (`sup answer <id> \"...\"`) or close it (`sup ack <id>`); a reviewer can start once it is settled", it.PR, it.ID, why)
}
