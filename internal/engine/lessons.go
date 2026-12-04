package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shaun/supervisor/internal/state"
)

// Learning from past work. sup notes the facts of what went wrong (a fact
// per kind of trouble per item; items that went smoothly leave none). Now
// and then a retro agent reads them, with the lessons kept so far, and
// proposes changes; the coordinator shows them to the human, and only what
// the human keeps reaches the agents, in the task prompts of their role.
// Nothing of it is written into the repository.

const (
	retroRole = "retro"
	// lessonsAsk starts the coordinator message that asks the human which
	// proposals to keep; only `sup lessons` settles it.
	lessonsAsk = "LESSONS TO KEEP? "

	retroItems     = 3                  // items in trouble since the last retro that start one
	retroWeek      = 7 * 24 * time.Hour // or: any, this long after the last one
	retroGap       = 24 * time.Hour     // never sooner than this after the last one
	lessonsRemind  = 24 * time.Hour     // how often the human is reminded of proposals
	maxProposals   = 6
	maxLessonRunes = 400
	maxWhyRunes    = 600
)

// errLater marks a refused report that says nothing about the agent: the
// supervisor could not check it now (offline, tracker unreachable).
type errLater struct{ error }

func (e errLater) Unwrap() error { return e.error }

func later(err error) error { return errLater{err} }

var errRetroOwn = errors.New("the supervisor starts a retro itself, when enough went wrong to learn from")

// workerRole: the role of an item's worker (whose work a fact is about).
func workerRole(it *state.Item) string {
	if it.Kind == state.KindPR || it.Role == "" {
		return "coder"
	}
	return it.Role
}

// noteFact records trouble on an item. Caller holds e.mu.
func (e *Engine) noteFact(it *state.Item, role, kind, text string) {
	if it == nil || it.Retro {
		return
	}
	e.Book.Note(state.Fact{At: e.Now(), Item: it.ID, Title: it.Title, Role: role, Kind: kind, Text: clip(text, 1000)})
}

// noteRefused records a refused report, unless the refusal was the
// supervisor's own inability to check it.
func (e *Engine) noteRefused(a *state.Agent, event string, err error) {
	if errors.As(err, new(errLater)) {
		return
	}
	e.noteFact(e.itemOf(a), a.Role, state.FactRefused, fmt.Sprintf("`sup report %s` refused: %v", event, err))
}

// learnsFrom: the roles whose agents get lessons (the ones with task prompts).
func (e *Engine) learnsFrom(role string) bool {
	_, ok := e.Roles[role]
	return ok && role != "coordinator" && role != retroRole
}

func (e *Engine) learningRoles() []string {
	var out []string
	for n := range e.Roles {
		if e.learnsFrom(n) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

// workingAgents: agents at the team's work (not a retro's).
func (e *Engine) workingAgents() int {
	n := 0
	for _, a := range e.St.Agents {
		if it := e.St.Items[a.ItemID]; it == nil || !it.Retro {
			n++
		}
	}
	return n
}

func (e *Engine) retroItem() *state.Item {
	for _, it := range e.St.Items {
		if it.Retro && it.Active() {
			return it
		}
	}
	return nil
}

// endRetro ends a retro that stopped without reporting: a retro waits for
// no one (gave up, released, held, died again). What it was shown is left
// for the next one (queueRetro), and nothing about it waits for a reply.
// Caller holds e.mu.
func (e *Engine) endRetro(ctx context.Context, it *state.Item, why string) {
	e.logf("%s: the retro stopped (%s); it ends", it.ID, why)
	e.release(ctx, e.St.Agents[it.Worker], "retro stopped")
	it.Held, it.HeldWhy = false, ""
	for _, m := range e.St.OpenMessages() {
		if m.ItemID == it.ID && m.NeedsReply {
			m.Closed, m.Resolution = e.Now(), "retro ended"
		}
	}
	e.finish(ctx, it)
}

// queueRetro starts a retro when enough went wrong since the last one: a
// few items in trouble, or any after a week. Not while the human still has
// proposals to answer, nor when nothing would dispatch it.
// Caller holds e.mu.
func (e *Engine) queueRetro(ctx context.Context) {
	b := e.Book
	if it := e.retroItem(); it != nil && it.Held {
		e.endRetro(ctx, it, it.HeldWhy)
	}
	if b.Unreported && e.retroItem() == nil {
		// the retro ended without reporting (failed, closed): what it was
		// shown is fresh again for the next one
		b.Seen, b.Unreported = b.RetroFrom, false
	}
	if !e.Cfg.Policy.AutoDispatch || e.St.Paused || e.Roles[retroRole] == nil || len(b.Proposals) > 0 || e.retroItem() != nil {
		return
	}
	now := e.Now()
	if !b.LastRetro.IsZero() && now.Sub(b.LastRetro) < retroGap {
		return
	}
	fresh := b.Fresh()
	if len(fresh) == 0 {
		return
	}
	items, since := map[string]bool{}, b.LastRetro
	for _, f := range fresh {
		items[f.Item] = true
		if b.LastRetro.IsZero() && (since.IsZero() || f.At.Before(since)) {
			since = f.At // the first retro: a week after the first trouble
		}
	}
	if len(items) < retroItems && now.Sub(since) < retroWeek {
		return
	}
	// what it is shown counts as seen once it reports: facts that come
	// later wait for the next one
	b.RetroFrom, b.Seen, b.LastRetro, b.Unreported = b.Seen, b.NextFact-1, now, true
	key := strconv.Itoa(e.St.NextTask)
	e.St.NextTask++
	id := "task-" + key
	e.St.Items[id] = &state.Item{ID: id, Kind: state.KindTask, Key: key, Role: retroRole, Retro: true,
		Task: "Learn from what went wrong", Phase: state.PhaseQueued, Created: now, Updated: now}
	e.logf("%s: a retro reads what went wrong on %d item(s)", id, len(items))
}

// retroOut is the file a retro writes.
type retroOut struct {
	Proposals []struct {
		Action   string   `json:"action"`
		Role     string   `json:"role"`
		Lesson   string   `json:"lesson_id"`
		Text     string   `json:"lesson"`
		Why      string   `json:"why"`
		Items    []string `json:"items"`
		Replaces []string `json:"replaces"`
	} `json:"proposals"`
	SupProblems []struct {
		Text  string   `json:"text"`
		Items []string `json:"items"`
	} `json:"sup_problems"`
}

func (e *Engine) retroFiles(agent string) (facts, out string) {
	return filepath.Join(e.Cfg.RunDir(), agent+"-facts.md"), filepath.Join(e.Cfg.RunDir(), agent+"-lessons.json")
}

// retroPrompt is a retro's assignment. The facts go into a file next to
// it: too many for a prompt.
func (e *Engine) retroPrompt(book *state.Book, it *state.Item, agent, wt string) string {
	factsPath, outPath := e.retroFiles(agent)
	var f strings.Builder
	f.WriteString("# What went wrong\n\nOne entry per kind of trouble per item, oldest first. NEW: since the last retro.\n\n")
	for _, x := range book.Facts {
		mark := ""
		if x.Seq > book.RetroFrom {
			mark = "NEW "
		}
		when := x.At.Format("2006-01-02")
		if x.Last.Format("2006-01-02") != when {
			when += " to " + x.Last.Format("2006-01-02")
		}
		fmt.Fprintf(&f, "- %s%s %q: %s, role %s, %s, %d time(s). Latest:\n  %s\n", mark, x.Item, x.Title, x.Kind, orElse(x.Role, "?"), when, x.Count,
			strings.ReplaceAll(x.Text, "\n", "\n  "))
	}
	where := "Read " + factsPath + ": it lists what went wrong."
	if err := os.MkdirAll(filepath.Dir(factsPath), 0o700); err != nil || os.WriteFile(factsPath, []byte(f.String()), 0o600) != nil {
		where = "What went wrong:\n\n" + clip(f.String(), 20000) + "\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Your assignment (%s): learn from what went wrong in this repository's work, and propose lessons for its agents.\n", it.ID)
	fmt.Fprintf(&b, "Your worktree %s is a detached checkout of %s. Read the code there; change nothing, commit nothing.\n", wt, e.WT.BaseRef())
	fmt.Fprintf(&b, "%s Where an entry is not enough, read the item's issue or PR (`%s view <n>`, `%s view <n>`).\n\n", where, e.Tracker.IssueCmd(), e.Tracker.PRCmd())
	b.WriteString("Lessons kept so far (a human approved each; every agent of the role gets its role's lessons in its task):\n")
	if len(book.Lessons) == 0 {
		b.WriteString("(none yet)\n")
	}
	for _, l := range book.Lessons {
		once := ""
		if l.Once {
			once = ", seen once"
		}
		fmt.Fprintf(&b, "- %s [%s] kept %s, from %s%s: %s\n", l.ID, l.Role, l.Added.Format("2006-01-02"), strings.Join(l.Items, ", "), once, l.Text)
	}
	fmt.Fprintf(&b, "\nPropose changes to these lessons. Rules:\n"+
		"1. A lesson is one concrete instruction for one role (%s) that would have prevented the trouble: name the command, file or check. "+
		"No general advice (\"be careful\", \"test more\"). One line, at most %d characters; its why at most %d.\n"+
		"2. A new lesson names the items it comes from, by the ids in the list, and needs the same kind of trouble on at least 2 different items; "+
		"one item is enough only for %s. A rewrite names the items of new trouble behind it, if any: none when only the files or commands it names changed.\n"+
		"3. Trouble caused by the supervisor itself (its checks, prompts, timing), not by how an agent worked, is no lesson: list it under sup_problems.\n"+
		"4. Check every kept lesson: drop or rewrite one whose files, commands or checks are gone from the checkout, or that the facts contradict. "+
		"Where the trouble a lesson should prevent happened again after it was kept (fact dates after the lesson's), it did not work: rewrite or drop it.\n"+
		"5. No two lessons may contradict or repeat each other.\n"+
		"6. A role keeps at most %d lessons. An added lesson for a role that has %d names the ones it merges or replaces in replaces.\n"+
		"7. At most %d proposals. None is fine when nothing is worth learning.\n\n",
		strings.Join(e.learningRoles(), ", "), maxLessonRunes, maxWhyRunes, state.FactUnreviewed, state.MaxLessons, state.MaxLessons, maxProposals)
	fmt.Fprintf(&b, "Write %s as JSON:\n"+
		"{\"proposals\": [\n"+
		"  {\"action\": \"add\", \"role\": \"coder\", \"lesson\": \"...\", \"items\": [\"issue-12\", \"issue-15\"], \"why\": \"what went wrong, and how this prevents it\", \"replaces\": []},\n"+
		"  {\"action\": \"rewrite\", \"lesson_id\": \"L3\", \"lesson\": \"...\", \"items\": [], \"why\": \"...\"},\n"+
		"  {\"action\": \"drop\", \"lesson_id\": \"L4\", \"why\": \"...\"}],\n"+
		" \"sup_problems\": [{\"text\": \"...\", \"items\": [\"issue-7\"]}]}\n"+
		"Then run `sup report done -m \"<one line>\"`. The supervisor checks the file and shows your proposals to the human, who decides. "+
		"Don't file issues, post comments or change anything.", outPath)
	return b.String()
}

// retroDone takes a retro's proposals: checked, then put to the human.
// Caller holds e.mu.
func (e *Engine) retroDone(ctx context.Context, a *state.Agent, it *state.Item) error {
	_, path := e.retroFiles(a.Name)
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read your proposals: %v. Write them to %s, then report `done` again", err, path)
	}
	var out retroOut
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return fmt.Errorf("%s is not the JSON asked for: %v. Fix it, then report `done` again", path, err)
	}
	ps, err := e.checkProposals(out)
	if err != nil {
		return fmt.Errorf("%s: %v. Fix it, then report `done` again", path, err)
	}
	e.Book.Proposals, e.Book.Unreported = ps, false
	var probs []string
	for _, p := range out.SupProblems {
		if t := strings.TrimSpace(p.Text); t != "" {
			from := ""
			if len(p.Items) > 0 {
				from = " (" + strings.Join(p.Items, ", ") + ")"
			}
			probs = append(probs, "- "+oneLine(t, 600)+from)
		}
	}
	if len(probs) > 0 {
		e.msgNow(a.Name, it.ID, "The retro found trouble caused by sup itself, not by how the agents worked. These are no lessons; tell the human, there is nothing to answer:\n"+
			strings.Join(probs, "\n"))
	}
	if len(ps) == 0 {
		e.msg(state.MsgFYI, a.Name, it.ID, "The retro read what went wrong and proposes no lessons.", false)
	}
	e.askLessons(ctx)
	return nil
}

// checkProposals turns a retro's file into proposals, or says what is wrong.
func (e *Engine) checkProposals(out retroOut) ([]state.Proposal, error) {
	if len(out.Proposals) > maxProposals {
		return nil, fmt.Errorf("%d proposals; at most %d", len(out.Proposals), maxProposals)
	}
	kinds := map[string]map[string]bool{} // item -> its fact kinds
	for _, f := range e.Book.Facts {
		if kinds[f.Item] == nil {
			kinds[f.Item] = map[string]bool{}
		}
		kinds[f.Item][f.Kind] = true
	}
	touched := map[string]int{}
	var ps []state.Proposal
	for i, in := range out.Proposals {
		n := i + 1
		p := state.Proposal{N: n, Action: in.Action, Role: strings.TrimSpace(in.Role), Lesson: strings.TrimSpace(in.Lesson),
			Text: strings.TrimSpace(in.Text), Why: strings.TrimSpace(in.Why), Items: in.Items, Replaces: in.Replaces}
		bad := func(format string, v ...any) error {
			return fmt.Errorf("proposal %d: "+format, append([]any{n}, v...)...)
		}
		if p.Why == "" {
			return nil, bad("why is empty: say what went wrong and how this changes it")
		}
		if utf8.RuneCountInString(p.Why) > maxWhyRunes {
			return nil, bad("why is longer than %d characters", maxWhyRunes)
		}
		for _, id := range append([]string{p.Lesson}, p.Replaces...) {
			if id == "" {
				continue
			}
			if e.Book.Lesson(id) == nil {
				return nil, bad("there is no lesson %s", id)
			}
			if o := touched[id]; o != 0 {
				return nil, bad("proposal %d already changes %s", o, id)
			}
			touched[id] = n
		}
		checkText := func() error {
			switch {
			case p.Text == "":
				return bad("lesson is empty")
			case strings.ContainsAny(p.Text, "\n\r"):
				return bad("a lesson is one line")
			case utf8.RuneCountInString(p.Text) > maxLessonRunes:
				return bad("the lesson is longer than %d characters", maxLessonRunes)
			case len(p.Items) == 0 && p.Action == state.ProposeAdd:
				return bad("items is empty: name the items it comes from")
			}
			for _, item := range p.Items {
				if kinds[item] == nil {
					return bad("%s is not in the list of what went wrong", item)
				}
			}
			return nil
		}
		switch p.Action {
		case state.ProposeAdd:
			if p.Lesson != "" {
				return nil, bad("an add has no lesson_id (to change a lesson, rewrite it)")
			}
			if !e.learnsFrom(p.Role) {
				return nil, bad("role %q: want one of %s", p.Role, strings.Join(e.learningRoles(), ", "))
			}
			if err := checkText(); err != nil {
				return nil, err
			}
			for _, id := range p.Replaces {
				if l := e.Book.Lesson(id); l.Role != p.Role {
					return nil, bad("%s is a %s lesson; an add replaces only lessons of its own role", id, l.Role)
				}
			}
			if have := len(e.Book.RoleLessons(p.Role)); have+1-len(p.Replaces) > state.MaxLessons {
				return nil, bad("%s has %d lessons, at most %d: name the ones this merges or replaces in replaces", p.Role, have, state.MaxLessons)
			}
			p.Once = !sameKindTwice(p.Items, kinds)
			if p.Once && !slices.ContainsFunc(p.Items, func(item string) bool { return severe(kinds[item]) }) {
				return nil, bad("a new lesson needs the same kind of trouble on at least 2 different items (one is enough only for %s)", state.FactUnreviewed)
			}
		case state.ProposeRewrite:
			if p.Lesson == "" {
				return nil, bad("a rewrite names its lesson in lesson_id")
			}
			if err := checkText(); err != nil {
				return nil, err
			}
			p.Role, p.Replaces = e.Book.Lesson(p.Lesson).Role, nil
		case state.ProposeDrop:
			if p.Lesson == "" {
				return nil, bad("a drop names its lesson in lesson_id")
			}
			p.Role, p.Text, p.Replaces = e.Book.Lesson(p.Lesson).Role, "", nil
		default:
			return nil, bad("action %q: want add, rewrite or drop", p.Action)
		}
		ps = append(ps, p)
	}
	return ps, nil
}

// sameKindTwice: two of the items had the same kind of trouble.
func sameKindTwice(items []string, kinds map[string]map[string]bool) bool {
	seen := map[string]string{} // kind -> an item that had it
	for _, item := range items {
		for k := range kinds[item] {
			if o, ok := seen[k]; ok && o != item {
				return true
			}
			seen[k] = item
		}
	}
	return false
}

func severe(kinds map[string]bool) bool {
	for k := range kinds {
		if state.SevereFacts[k] {
			return true
		}
	}
	return false
}

// lessonsMsg is the open question about the proposals, or nil.
func (e *Engine) lessonsMsg() *state.Message {
	for _, m := range e.St.OpenMessages() {
		if isLessonsAsk(m) {
			return m
		}
	}
	return nil
}

// humansOnly refuses to settle a message only the human may answer.
func humansOnly(m *state.Message) error {
	switch {
	case !m.Closed.IsZero():
		return nil
	case strings.HasPrefix(m.Text, pickAsk):
		return fmt.Errorf("message #%d waits for the human's pick: pass on their answer with `sup pick %s \"...\"` (or `--again`); to keep the current design, close the issue", m.ID, m.ItemID)
	case strings.HasPrefix(m.Text, lessonsAsk):
		return fmt.Errorf("message #%d waits for the human: pass on their answer with `sup lessons keep <n>` or `sup lessons reject <n>`", m.ID)
	}
	return nil
}

// askLessons keeps one open question while proposals wait for the human,
// and closes it when none do. Run on every reconcile, so the question is
// there whatever happened to an earlier one. Proposals hold nothing up, so
// the human is reminded once a day, not as often as of escalations (when
// the toast fails, the coordinator gets the question again to tell them).
// Caller holds e.mu.
func (e *Engine) askLessons(ctx context.Context) {
	open := e.lessonsMsg()
	if len(e.Book.Proposals) == 0 {
		if open != nil {
			open.Closed, open.Resolution = e.Now(), "settled"
		}
		return
	}
	now := e.Now()
	if open == nil || now.Sub(e.St.Notices["lessons-asked"]) >= lessonsRemind {
		e.St.Notices["lessons-asked"] = now
		if e.notify(ctx, fmt.Sprintf("[%s] lessons to keep?", e.Cfg.Team), fmt.Sprintf("%d proposal(s) from what went wrong wait for your answer", len(e.Book.Proposals))) != nil {
			e.St.Notices["lessons-unnotified"] = now
			if open != nil {
				open.Delivered = time.Time{} // the coordinator tells them instead
			}
		} else {
			delete(e.St.Notices, "lessons-unnotified")
		}
	}
	if open == nil {
		open = e.msg(state.MsgQuestion, "supervisor", "", fmt.Sprintf("%s%d proposal(s)", lessonsAsk, len(e.Book.Proposals)), true)
		// the human's to answer: the coordinator is not reminded every
		// timing.remind, nor the human as of an escalation (see above)
		open.Escalated = true
	}
	// what still waits (some may be answered since it was asked)
	open.Text = lessonsAsk + "The retro read what went wrong in this repository's work and proposes these changes to the lessons the agents get:\n\n" +
		e.proposalsText() + "\n" +
		"Show them to the human and pass on only their answer: `sup lessons keep <n>...` for the ones they keep " +
		"(one changed in their words: `sup lessons keep <n> -m \"<their wording>\"`), `sup lessons reject <n>...` for the ones they turn down. " +
		"One they say nothing about stays waiting: never reject it for them, and never offer a choice where leaving one out rejects it. " +
		"Never decide yourself, however long it waits; nothing changes until they answer. `sup lessons` lists the lessons kept so far."
	if _, ok := e.St.Notices["lessons-unnotified"]; ok {
		open.Text += "\nThe human could not be notified (desktop notifications fail): tell them in your chat now."
	}
}

// isLessonsAsk: the proposals' question, which keeps its own reminders.
func isLessonsAsk(m *state.Message) bool { return strings.HasPrefix(m.Text, lessonsAsk) }

func (e *Engine) proposalsText() string {
	var b strings.Builder
	for _, p := range e.Book.Proposals {
		switch p.Action {
		case state.ProposeAdd:
			fmt.Fprintf(&b, "%d. new for %s: %s", p.N, p.Role, p.Text)
			if len(p.Replaces) > 0 {
				fmt.Fprintf(&b, " (replaces %s)", strings.Join(p.Replaces, ", "))
			}
		case state.ProposeRewrite:
			fmt.Fprintf(&b, "%d. rewrite %s (%s): %s", p.N, p.Lesson, p.Role, p.Text)
		case state.ProposeDrop:
			old := ""
			if l := e.Book.Lesson(p.Lesson); l != nil {
				old = ": " + l.Text
			}
			fmt.Fprintf(&b, "%d. drop %s (%s)%s", p.N, p.Lesson, p.Role, old)
		}
		fmt.Fprintf(&b, "\n   why: %s", p.Why)
		if len(p.Items) > 0 {
			fmt.Fprintf(&b, " (from %s)", strings.Join(p.Items, ", "))
		}
		if p.Once {
			b.WriteString(" [happened once]")
		}
		b.WriteString("\n")
	}
	return b.String()
}

func (e *Engine) lessonsList() string {
	var b strings.Builder
	if len(e.Book.Lessons) == 0 {
		b.WriteString("No lessons kept yet.\n")
	}
	for _, role := range e.learningRoles() {
		ls := e.Book.RoleLessons(role)
		if len(ls) == 0 {
			continue
		}
		fmt.Fprintf(&b, "%s (%d of %d):\n", role, len(ls), state.MaxLessons)
		for _, l := range ls {
			fmt.Fprintf(&b, "  %s %s (from %s): %s\n", l.ID, l.Added.Format("2006-01-02"), strings.Join(l.Items, ", "), l.Text)
		}
	}
	if len(e.Book.Proposals) > 0 {
		b.WriteString("\nWaiting for the human:\n" + e.proposalsText())
	}
	return strings.TrimRight(b.String(), "\n")
}

// lessonsFor is what an agent of the role is told from the kept lessons.
func lessonsFor(book *state.Book, role string) string {
	if book == nil {
		return ""
	}
	ls := book.RoleLessons(role)
	if len(ls) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\nLessons from this repository's past work (a human approved each; follow them):")
	for _, l := range ls {
		b.WriteString("\n- " + l.Text)
	}
	return b.String()
}

// Lessons is `sup lessons`: list them; keep or reject proposals the human
// answered; remove a kept lesson the human no longer wants.
func (e *Engine) Lessons(op string, args []string, text string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.save()
	switch op {
	case "", "list":
		return e.lessonsList(), nil
	case "keep", "reject":
		if len(args) == 0 {
			return "", fmt.Errorf("say which proposals: `sup lessons %s <n>...`", op)
		}
		if strings.TrimSpace(text) != "" && (op != "keep" || len(args) > 1) {
			return "", fmt.Errorf("-m gives the human's wording of one proposal they keep: `sup lessons keep <n> -m \"...\"`")
		}
		var ps []state.Proposal
		for _, s := range args {
			n, err := strconv.Atoi(strings.TrimPrefix(s, "#"))
			i := slices.IndexFunc(e.Book.Proposals, func(p state.Proposal) bool { return p.N == n })
			if err != nil || i < 0 {
				return "", fmt.Errorf("no proposal %q waits: it was answered already, or withdrawn with the lesson it was about (`sup lessons` lists those that wait)", s)
			}
			ps = append(ps, e.Book.Proposals[i])
		}
		if op == "keep" {
			if err := e.keepProposals(ps, strings.TrimSpace(text)); err != nil {
				return "", err
			}
		}
		e.Book.Proposals = slices.DeleteFunc(e.Book.Proposals, func(p state.Proposal) bool {
			return slices.ContainsFunc(ps, func(q state.Proposal) bool { return q.N == p.N })
		})
		e.askLessons(context.Background())
		done := "kept"
		if op == "reject" {
			done = "rejected"
		}
		out := fmt.Sprintf("%d proposal(s) %s.", len(ps), done)
		if len(e.Book.Proposals) > 0 {
			out += " Still waiting for the human:\n" + e.proposalsText()
		}
		return strings.TrimRight(out, "\n"), nil
	case "remove":
		if len(args) == 0 {
			return "", fmt.Errorf("say which lessons: `sup lessons remove <L-id>...`")
		}
		for _, id := range args {
			if e.Book.Lesson(id) == nil {
				return "", fmt.Errorf("no lesson %s (`sup lessons` lists them)", id)
			}
		}
		e.Book.Lessons = slices.DeleteFunc(e.Book.Lessons, func(l state.Lesson) bool { return slices.Contains(args, l.ID) })
		out := fmt.Sprintf("removed %s; agents started from now on no longer get it.", strings.Join(args, ", "))
		// proposals about a removed lesson have nothing left to change
		var moot []string
		e.Book.Proposals = slices.DeleteFunc(e.Book.Proposals, func(p state.Proposal) bool {
			if slices.Contains(args, p.Lesson) {
				moot = append(moot, strconv.Itoa(p.N))
				return true
			}
			return false
		})
		for i := range e.Book.Proposals {
			p := &e.Book.Proposals[i]
			p.Replaces = slices.DeleteFunc(p.Replaces, func(id string) bool { return slices.Contains(args, id) })
		}
		if len(moot) > 0 {
			out += fmt.Sprintf(" Proposal(s) %s were about it and are withdrawn.", strings.Join(moot, ", "))
		}
		e.askLessons(context.Background())
		return out, nil
	}
	return "", fmt.Errorf("unknown `sup lessons %s` (want: list, keep, reject, remove)", op)
}

// keepProposals applies proposals the human kept, all or none. wording, if
// given, is the human's text for the one proposal.
func (e *Engine) keepProposals(ps []state.Proposal, wording string) error {
	ls := slices.Clone(e.Book.Lessons)
	next := e.Book.NextLesson
	now := e.Now()
	find := func(id string) int { return slices.IndexFunc(ls, func(l state.Lesson) bool { return l.ID == id }) }
	for _, p := range ps {
		text := p.Text
		if wording != "" {
			if p.Action == state.ProposeDrop {
				return fmt.Errorf("proposal %d drops a lesson; it takes no wording", p.N)
			}
			if strings.ContainsAny(wording, "\n\r") || utf8.RuneCountInString(wording) > maxLessonRunes {
				return fmt.Errorf("a lesson is one line of at most %d characters", maxLessonRunes)
			}
			text = wording
		}
		for _, id := range append([]string{p.Lesson}, p.Replaces...) {
			if id != "" && find(id) < 0 {
				return fmt.Errorf("proposal %d: lesson %s is gone (removed since); reject it", p.N, id)
			}
		}
		switch p.Action {
		case state.ProposeAdd:
			ls = slices.DeleteFunc(ls, func(l state.Lesson) bool { return slices.Contains(p.Replaces, l.ID) })
			ls = append(ls, state.Lesson{ID: "L" + strconv.Itoa(next), Role: p.Role, Text: text, Items: p.Items, Added: now, Once: p.Once})
			next++
			have := 0
			for _, l := range ls {
				if l.Role == p.Role {
					have++
				}
			}
			if have > state.MaxLessons {
				return fmt.Errorf("proposal %d would give %s %d lessons, at most %d: the human has to let one go first (`sup lessons remove <L-id>`, or keep a proposal that drops one)",
					p.N, p.Role, have, state.MaxLessons)
			}
		case state.ProposeRewrite:
			l := &ls[find(p.Lesson)]
			l.Text, l.Added, l.Once = text, now, false
			for _, item := range p.Items {
				if !slices.Contains(l.Items, item) {
					l.Items = append(l.Items, item)
				}
			}
		case state.ProposeDrop:
			ls = slices.Delete(ls, find(p.Lesson), find(p.Lesson)+1)
		}
	}
	e.Book.Lessons, e.Book.NextLesson = ls, next
	return nil
}
