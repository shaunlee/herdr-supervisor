package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/shaun/supervisor/internal/config"
	"github.com/shaun/supervisor/internal/state"
	"github.com/shaun/supervisor/internal/tracker"
)

// A role with pick_direction (designer by default) does not build or ship
// on its own judgement: its worker first posts options on the issue and
// reports `options`, the item then waits in PhaseChoosing until a human's
// pick comes back through `sup pick`, and nothing about it is reviewed
// before a direction is set. A PR that shows up without one (opened
// against the instructions, adopted, or begun before this existed) waits
// for the human the same way, its before/after being the option.

// pickAsk starts the coordinator message that asks for a human's pick;
// Answer refuses it, only `sup pick` settles it.
const pickAsk = "PICK A DESIGN DIRECTION: "

// directionMissing: the item may not be built past options, nor reviewed,
// before a human picks its direction.
func (e *Engine) directionMissing(it *state.Item) bool {
	return it.Direction == "" && it.Kind == state.KindIssue && e.prFlow(it.Role) && e.Cfg.PicksDirection(it.Role)
}

// awaitPick parks the item until the human picks: its worker goes (the
// branch checkout stays for the next one) and the human is told. what says
// what they choose from. Caller holds e.mu.
func (e *Engine) awaitPick(ctx context.Context, it *state.Item, what string) {
	it.Phase = state.PhaseChoosing
	it.Updated = e.Now()
	if a := e.St.Agents[it.Worker]; a != nil {
		e.release(ctx, a, "waits for a human to pick the direction")
	}
	for _, m := range e.St.OpenMessages() {
		if m.ItemID == it.ID && strings.HasPrefix(m.Text, pickAsk) {
			m.Closed, m.Resolution = e.Now(), "asked again"
		}
	}
	where, keep := "", "close the issue"
	if it.URL != "" {
		where = " (" + it.URL + ")"
	}
	if it.PR > 0 {
		keep = fmt.Sprintf("close the issue and PR #%d", it.PR)
	}
	text := fmt.Sprintf(pickAsk+"%s%s: %s\n"+
		"Show this to the human and pass on only their answer: `sup pick %s \"<the option they chose, and any changes>\"`, "+
		"or `sup pick %s --again \"<what they want instead>\"` for a new round. Never pick yourself, however long it waits. "+
		"To keep the current design, %s.", e.itemLabel(it), where, what, it.ID, it.ID, keep)
	e.St.Notices["human-escalated"] = e.Now() // told now: the escalation reminders start from here
	told := e.notify(ctx, fmt.Sprintf("[%s] pick a design direction", e.Cfg.Team), oneLine(e.itemLabel(it)+where+": "+what, 200)) == nil
	if !told {
		text += "\nThe human could not be notified (desktop notifications fail): tell them in your chat now."
	}
	m := e.msg(state.MsgQuestion, "supervisor", it.ID, text, true)
	// the human's to answer: reminders go to them, not to the coordinator,
	// unless they cannot be reached that way
	m.Escalated = told
	e.logf("%s waits for a human to pick its direction", it.ID)
}

// gateDirections parks PRs that wait for a reviewer without a picked
// direction (adopted, or opened before pick_direction applied to them; a
// review already under way then runs on).
// Caller holds e.mu.
func (e *Engine) gateDirections(ctx context.Context) {
	for _, it := range e.St.SortedItems() {
		waits := it.Phase == state.PhasePROpen || it.Phase == state.PhaseReviewing
		if it.Active() && it.PR > 0 && waits && it.Reviewer == "" && !it.Held && it.Foreign == nil && !e.St.OwnerWait[it.ID] && e.directionMissing(it) {
			e.awaitPick(ctx, it, fmt.Sprintf("PR #%d is open, but nobody picked its design direction. Its before/after screenshots are the option: "+
				"pick it as it is, or ask for changes with --again.", it.PR))
		}
	}
}

// Pick records a human's answer (`sup pick`): the direction, or with again
// what they want from a new round instead.
func (e *Engine) Pick(ctx context.Context, key, text string, again bool) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	it := e.findItem(key)
	switch {
	case it == nil:
		return "", fmt.Errorf("no item %q", key)
	case strings.TrimSpace(text) == "":
		return "", fmt.Errorf("say what the human picked (or, with --again, what they want instead)")
	case !it.Active():
		return "", fmt.Errorf("%s is finished", it.ID)
	case !e.prFlow(it.Role) || !e.Cfg.PicksDirection(it.Role) || it.Kind != state.KindIssue:
		return "", fmt.Errorf("%s (%s) does not pick a direction ([roles.%s] pick_direction)", it.ID, it.Role, it.Role)
	}
	now := e.Now()
	done := func(out string) (string, error) {
		if it.Held {
			out += fmt.Sprintf(" It is on hold, so nothing starts until `sup unhold %s`.", it.ID)
		}
		return out, nil
	}
	if it.Phase != state.PhaseChoosing {
		// before the options: the human already knows what they want
		if again || it.PR > 0 || it.Phase != state.PhaseQueued && it.Phase != state.PhaseWorking {
			return "", fmt.Errorf("%s does not wait for a pick (phase %s)", it.ID, it.Phase)
		}
		return done(it.ID + ": " + e.presetDirection(ctx, it, text) + ".")
	}
	for _, m := range e.St.OpenMessages() {
		if m.ItemID == it.ID && strings.HasPrefix(m.Text, pickAsk) {
			m.Closed, m.Resolution = now, "picked: "+oneLine(text, 120)
		}
	}
	it.Updated = now
	switch {
	case again && it.PR == 0:
		it.Redo, it.Phase = text, state.PhaseWorking
		e.Kick()
		return done(fmt.Sprintf("%s: a designer makes new options.", it.ID))
	case again:
		it.Findings, it.Tally = "The human looked at the PR's before/after and wants changes:\n"+text, ""
		it.Phase = state.PhaseFixing
		e.Kick()
		return done(fmt.Sprintf("%s: a designer changes PR #%d; the human looks at it again.", it.ID, it.PR))
	}
	it.Direction, it.Redo, it.SpelledOut = text, "", false
	if it.PR == 0 {
		it.Phase = state.PhaseWorking
		e.Kick()
		return done(fmt.Sprintf("%s: direction recorded; a designer builds it.", it.ID))
	}
	it.Phase = state.PhasePROpen
	return done(fmt.Sprintf("%s: direction recorded; PR #%d %s.", it.ID, it.PR, e.awaitReview(it)))
}

// presetDirection records a direction the human gave before any options
// (sup pick ahead of them): there is no options round, and a worker making
// options is told. Caller holds e.mu.
func (e *Engine) presetDirection(ctx context.Context, it *state.Item, text string) string {
	it.Direction, it.Redo, it.SpelledOut, it.Updated = text, "", false, e.Now()
	if a := e.St.Agents[it.Worker]; a != nil && a.Ready {
		note := e.handoff(ctx, a, "[supervisor] The design direction is already given, so skip the options."+directionText(it, e.Tracker.Name(), e.Cfg.RunDir()))
		return fmt.Sprintf("direction recorded and passed to %s%s", a.Name, note)
	}
	return "direction recorded; it is built without options"
}

// fixLabelDirection: an issue labelled design-fix when it is queued is
// built as it spells out, without options. Only before a worker starts: a
// label put on later (by the worker itself, say) does not skip them.
// Caller holds e.mu.
func (e *Engine) fixLabelDirection(it *state.Item, labels []string) {
	if it.Phase != state.PhaseQueued || it.Worker != "" || !anyFold(labels, []string{config.FixLabel}) || !e.directionMissing(it) {
		return
	}
	it.Direction, it.SpelledOut = "as the issue describes", true
	e.logf("%s: label %s: built as the issue describes, without options", it.ID, config.FixLabel)
}

// errWaitsForPick refuses to move an item on before the human picked.
func errWaitsForPick(it *state.Item) error {
	return fmt.Errorf("%s waits for a human to pick its design direction: pass on their answer with `sup pick %s \"...\"` (or `--again`)", it.ID, it.ID)
}

// optionsText is a worker's assignment while the direction is not picked;
// shots is where its images go (they outlast its release).
func optionsText(it *state.Item, trackerName, shots string) string {
	var b strings.Builder
	b.WriteString("\nA human picks the design direction first. Do not implement anything or open a PR yet. " +
		"Capture the screens the issue touches as they are now (before), then make 2 or 3 clearly different options as images " +
		"(mockups, or screenshots of a prototype built in a new directory of your scratch, `mktemp -d \"$SUP_SCRATCH/proto.XXXX\"`, " +
		"which the supervisor deletes when you are released: don't delete it yourself). Save every image under " + shots + "/options/ " +
		"(the before ones under " + shots + "/before/), and never delete or empty anything there. " +
		"Post one comment on the issue that shows the before and every option as images, each option named (A, B, C) with a sentence or two " +
		"on its idea and what it costs, and the images' paths. Images: " + tracker.Images(trackerName, it.ID) + ". " +
		"Leave your worktree as you found it (no commits, no changed or untracked files): the designer that builds the pick starts from it. " +
		"Stop the servers and browsers you started, by the PID or name you recorded (protocol rule 3): nobody cleans up after this run. " +
		"Then run `sup report options -F <file>`: the comment's link and one line per option. You are released then, " +
		"and a designer builds the direction the human picks.")
	if it.Redo != "" {
		b.WriteString("\nThe human looked at the earlier options (on the issue) and wants a new round: " + it.Redo +
			"\nFirst post that on the issue as a comment (\"The human asked for a new round: ...\") so it is on record.")
	}
	return b.String()
}

// directionText is a worker's assignment once the direction is set.
func directionText(it *state.Item, trackerName, runDir string) string {
	images := "Show the before and after screenshots in the PR as images (" + tracker.Images(trackerName, it.ID) + "), and give their paths too."
	switch {
	case it.SpelledOut:
		return "\nThe issue spells out the fix: build exactly what it describes. There are no design options for it, and no human picked one. " + images
	case it.OptionsAt == 0:
		return "\nThe human gave this design direction (there were no options): " + it.Direction + "\n" +
			"First post it on the issue as a comment (\"Direction given by the human: ...\") so it is on record, then build exactly that. " + images
	}
	return "\nThe human picked this design direction: " + it.Direction + "\n" +
		"The options are on the issue, their images also under " + runDir + "/*-shots/: look at the picked one before you start. " +
		"First post the pick on the issue as a comment (\"Direction picked by the human: ...\") so it is on record, then build exactly that. " + images
}

// reviewDirectionText tells the reviewer what the PR has to match.
func reviewDirectionText(it *state.Item, runDir string) string {
	const differs = "what visibly differs from it is a [P1] finding.\n"
	switch {
	case it.SpelledOut:
		return "\nThe issue spells out this fix (no design options, no human pick): compare the PR's after screenshots, " +
			"and the screens themselves where you can run them, with what the issue describes; " + differs
	case it.OptionsAt == 0:
		return "\nThe human gave this design direction (there were no options): " + it.Direction + "\n" +
			"Compare the PR's after screenshots, and the screens themselves where you can run them, with it; " + differs
	}
	return "\nThe human picked this design direction: " + it.Direction + "\n" +
		"The options are on the issue, their images also under " + runDir + "/*-shots/. Compare the PR's after screenshots with the picked one, " +
		"and the screens themselves where you can run them; " + differs
}
