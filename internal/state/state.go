// Package state holds the supervisor's persistent team state.
package state

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Item kinds.
const (
	KindIssue = "issue"
	KindPR    = "pr"
	KindTask  = "task"
)

// Item phases.
const (
	PhaseQueued    = "queued"    // waiting for a worker (capacity / dispatch)
	PhaseWorking   = "working"   // coder implementing / researcher researching / task running
	PhasePROpen    = "pr_open"   // PR exists, reviewer pending
	PhaseReviewing = "reviewing" // reviewer active
	PhaseFixing    = "fixing"    // coder fixing findings
	PhaseChoosing  = "choosing"  // waits for a human to pick the design direction (sup pick)
	PhaseCleanup   = "cleanup"   // merged; coder cleaning up
	PhaseDone      = "done"
	PhaseFailed    = "failed" // needs coordinator decision
)

// Agent is a worker pane the supervisor created and owns.
type Agent struct {
	Name   string `json:"name"`
	Role   string `json:"role"`
	Kind   string `json:"kind"`
	Model  string `json:"model,omitempty"`  // configured model at launch ("" = CLI default)
	Effort string `json:"effort,omitempty"` // configured thinking level ("" = CLI default)
	PaneID string `json:"pane_id"`
	TabID  string `json:"tab_id"`
	// Terminal: the herdr terminal of its pane when it was made. herdr hands
	// pane ids out again, so the pane is closed only while it holds this one.
	Terminal string    `json:"terminal,omitempty"`
	Worktree string    `json:"worktree,omitempty"` // path we created (removed on release)
	Branch   string    `json:"branch,omitempty"`
	ItemID   string    `json:"item_id,omitempty"`
	Started  time.Time `json:"started"`
	Ready    bool      `json:"ready"`              // initial prompt delivered
	Admitted bool      `json:"admitted,omitempty"` // passed the machine-wide gate

	Status      string    `json:"status"` // last herdr status
	StatusSince time.Time `json:"status_since"`
	StatusSeq   uint64    `json:"status_seq"`

	// Failed: when the agent reported it cannot continue; cleared once the
	// coordinator tells or answers it, or it reports again.
	Failed time.Time `json:"failed,omitempty"`

	// Expecting is true while we wait for the agent to report (after a prompt).
	Expecting    bool      `json:"expecting"`
	LastPrompt   time.Time `json:"last_prompt"`
	LastReport   time.Time `json:"last_report"`
	Nudges       int       `json:"nudges"`
	ScreenHash   string    `json:"screen_hash,omitempty"`
	ScreenAt     time.Time `json:"screen_at"`
	StallAlerted bool      `json:"stall_alerted,omitempty"`
	// Outbox holds supervisor prompts that could not be delivered (agent
	// blocked, herdr error); Poll retries them in order.
	Outbox []string `json:"outbox,omitempty"`
	// Token is given to the agent's pane (SUP_TOKEN); its reports must carry
	// it. Empty for agents started by an older sup (accepted as before).
	Token      string `json:"token,omitempty"`
	CPUTime    int64  `json:"cpu_ns,omitempty"`      // process-tree CPU at the last stall probe
	BlockedSeq uint64 `json:"blocked_seq,omitempty"` // last blocked episode forwarded
	// AutoSeq / AutoTries: the blocked episode auto-answered and how often;
	// one that keys do not end is forwarded after a few tries.
	AutoSeq   uint64 `json:"auto_seq,omitempty"`
	AutoTries int    `json:"auto_tries,omitempty"`
	Releasing bool   `json:"releasing,omitempty"`
	Session   string `json:"session,omitempty"` // agent session id (unique per spawn)
	// SeenSession is the CLI session herdr last reported for it; Epoch counts
	// changes of it (the CLI was restarted under the same name, with a fresh
	// context): what it has read before does not carry over.
	SeenSession string `json:"seen_session,omitempty"`
	Epoch       int    `json:"epoch,omitempty"`
}

// Item is a unit of work: an issue, an external PR, or an ad-hoc task.
type Item struct {
	ID        string    `json:"id"` // issue-12, pr-34, task-3, issue-PROJ-9
	Kind      string    `json:"kind"`
	Key       string    `json:"key"` // issue key ("12", "PROJ-9"); task: sequence
	Title     string    `json:"title"`
	URL       string    `json:"url,omitempty"`
	Role      string    `json:"role"` // primary worker role
	Task      string    `json:"task,omitempty"`
	Phase     string    `json:"phase"`
	PR        int       `json:"pr,omitempty"`
	Worker    string    `json:"worker,omitempty"`   // primary agent (coder/researcher)
	Reviewer  string    `json:"reviewer,omitempty"` // reviewer agent
	Rounds    int       `json:"rounds"`
	Held      bool      `json:"held,omitempty"`
	HeldWhy   string    `json:"held_why,omitempty"`
	Respawns  int       `json:"respawns,omitempty"`
	Summary   string    `json:"summary,omitempty"`
	Created   time.Time `json:"created"`
	Updated   time.Time `json:"updated"`
	Closed    time.Time `json:"closed,omitempty"`
	KeepAgent bool      `json:"keep_agent,omitempty"`
	Priority  bool      `json:"priority,omitempty"` // coordinator-requested: dispatch first
	// RoleChosen: the coordinator picked the role (sup assign/spawn), so the
	// issue's labels no longer do.
	RoleChosen bool      `json:"role_chosen,omitempty"`
	Findings   string    `json:"findings,omitempty"`
	Stuck      time.Time `json:"stuck,omitempty"` // since when nothing is moving

	// Claims
	WorkerSessions  []string      `json:"worker_sessions,omitempty"` // every implementer session (reviewers must differ)
	WorkerNames     []string      `json:"worker_names,omitempty"`    // every implementer agent, and
	ReviewerNames   []string      `json:"reviewer_names,omitempty"`  // every reviewer: whoever comes after them reads their resource records
	LeftoverSweep   bool          `json:"leftover_sweep,omitempty"`  // sent back to cleanup once, for what exited agents left
	Foreign         *ForeignClaim `json:"foreign,omitempty"`         // claimed by another sup instance
	Takeover        string        `json:"takeover,omitempty"`        // instance whose claim our next claim supersedes
	OwnerChecked    time.Time     `json:"owner_checked,omitempty"`
	ClaimComment    int64         `json:"claim_comment,omitempty"` // our active claim comment (heartbeats edit it)
	ClaimAgent      string        `json:"claim_agent,omitempty"`
	ClaimRole       string        `json:"claim_role,omitempty"`
	ClaimSession    string        `json:"claim_session,omitempty"`
	ClaimSupersede  string        `json:"claim_supersedes,omitempty"` // takeover target, kept in every heartbeat
	ClaimModel      string        `json:"claim_model,omitempty"`
	ClaimCLI        string        `json:"claim_cli,omitempty"`
	ClaimEffort     string        `json:"claim_effort,omitempty"`
	ClaimSynced     bool          `json:"claim_synced,omitempty"`      // Claim* fields hold everything our claim comment says
	LookupFails     int           `json:"lookup_fails,omitempty"`      // consecutive failed lookups while missing from the open list
	Tally           string        `json:"tally,omitempty"`             // severity counts of the latest findings, e.g. "P1x3 P2x2"
	FullTests       string        `json:"full_tests,omitempty"`        // why this item needs the full test suite ("" = incremental)
	FullTestsManual bool          `json:"full_tests_manual,omitempty"` // set by sup tests; labels do not clear it
	// ReviewMark: highest inline review comment id when the current review
	// round started (-1 unknown). Findings must have inline comments above it.
	ReviewMark   int64  `json:"review_mark,omitempty"`
	ReviewMarked bool   `json:"review_marked,omitempty"` // ReviewMark was taken for the current round (a respawn keeps it)
	ReviewSHA    string `json:"review_sha,omitempty"`    // PR head this review round covers; the merge must be at it
	// ReviewedSHA is the commit the last finished round (findings) covered:
	// the base of an incremental re-review ("" = none, review in full).
	// RoundMoved: the head moved again (another `pushed`) after the current
	// round began, so what that round's reviewer covered is not known.
	// ReviewedBy identifies the reviewer (agent, session, restarts) that
	// finished that round: only it may review incrementally from there (a
	// replacement, or the same name in a new CLI session, has not seen the PR).
	ReviewedSHA string `json:"reviewed_sha,omitempty"`
	ReviewedBy  string `json:"reviewed_by,omitempty"`
	RoundMoved  bool   `json:"round_moved,omitempty"`
	// ScopeBase: the reviewer of the current round was told that code
	// unchanged since this commit (a finished round reviewed it) gets no new
	// findings below P0. Set only with that prompt, so it is enforced only
	// on a reviewer that was told.
	ScopeBase string `json:"scope_base,omitempty"`
	// Merge check of the PR head against the base branch: ConflictSeen is
	// the "<base>..<head>" pair last checked, Conflicts the files that
	// conflicted there (none: clean), ConflictTold the pair the coder was
	// sent back for. A new pair is checked, and told, again.
	ConflictSeen string   `json:"conflict_seen,omitempty"`
	Conflicts    []string `json:"conflicts,omitempty"`
	ConflictTold string   `json:"conflict_told,omitempty"`
	// PendingClose is the comment of an issue close that failed (or could not
	// be checked); reconcile retries it. A finished item with a pending close
	// is not "reopened" when its issue shows up open.
	PendingClose string `json:"pending_close,omitempty"`
	// WorkerParked: the worker was released to free a machine-wide slot
	// (max_agents_total) while it waited. Its next step, fixes or cleanup
	// after the merge, still belongs to a worker, which dispatch respawns.
	WorkerParked bool `json:"worker_parked,omitempty"`
	// KeptWorktree/KeptBranch: a worker left without cleaning up and its
	// branch checkout was kept for a successor; removed when the item ends.
	KeptWorktree string `json:"kept_worktree,omitempty"`
	KeptBranch   string `json:"kept_branch,omitempty"`
	// Merged: its PR was verified merged; MergedSHA is the PR head that went
	// in (a local branch is deleted only while its tip is that work).
	Merged    bool      `json:"merged,omitempty"`
	MergedSHA string    `json:"merged_sha,omitempty"`
	MergeSeen time.Time `json:"merge_seen,omitempty"` // the tracker first showed the PR merged (waiting for the reviewer's report)
	// Test scope sources, kept apart: the label sets FullTestsLabel, `sup tests`
	// sets TestsManual ("" none, "incremental", or the full-test reason), which
	// wins. FullTests is the effective scope.
	FullTestsLabel string    `json:"full_tests_label,omitempty"`
	TestsManual    string    `json:"tests_manual,omitempty"`
	LastBeat       time.Time `json:"last_beat,omitempty"`
	// Milestone of an issue item (its tracker milestone title).
	Milestone string `json:"milestone,omitempty"`
	// Acceptance (qa) task: QATarget is "all" or "milestone:<title>",
	// QARound counts the rounds since the last clean pass, QASHA is the
	// base commit the verdict covers.
	QATarget string `json:"qa_target,omitempty"`
	QARound  int    `json:"qa_round,omitempty"`
	QASHA    string `json:"qa_sha,omitempty"`
	// Dependencies of an issue with no worker and no PR, read before one is
	// dispatched: BlockedBy holds the ones still open at DepsAt ("#12",
	// "owner/repo#3"). DepFails counts failed reads in a row, DepErr is the
	// last error.
	BlockedBy []string  `json:"blocked_by,omitempty"`
	DepsAt    time.Time `json:"deps_at,omitempty"`
	DepFails  int       `json:"dep_fails,omitempty"`
	DepErr    string    `json:"dep_err,omitempty"`
	// WaitedFor: what it waited for after a worker had started on it (the
	// next worker is told to merge the base in)
	WaitedFor []string `json:"waited_for,omitempty"`
	// Base: the branch its work starts from and merges into ("" = the base
	// branch). BaseWhy: why that cannot be told (a tag, no branch named,
	// changed after a branch was made); it is not dispatched then.
	Base    string `json:"base,omitempty"`
	BaseWhy string `json:"base_why,omitempty"`
	// AnswerTurn: the worker acting on the answer to its question; the PR is
	// not reviewed until that turn is over (it may push what the answer asked).
	AnswerTurn string `json:"answer_turn,omitempty"`
	// ReviewAskDue: with auto_review off, the coordinator is asked to start
	// a reviewer once the worker's question the PR waits for is closed.
	ReviewAskDue bool `json:"review_ask_due,omitempty"`
	// Direction: the design direction a human picked (sup pick), for roles
	// that pick one (pick_direction); nothing is reviewed before it is set.
	// Redo: the human's feedback asking for new options.
	Direction string `json:"direction,omitempty"`
	Redo      string `json:"redo,omitempty"`
	// OptionsAt: len(WorkerSessions) when the last options were posted. The
	// worker that comes right after starts from the pick, not from its
	// predecessor's progress: that one only made options.
	OptionsAt int `json:"options_at,omitempty"`
	// SpelledOut: no human picked the direction; the issue spells out the
	// fix (design-fix) and is built as it says.
	SpelledOut bool `json:"spelled_out,omitempty"`
	// Retro: the task that reads what went wrong and proposes lessons
	// (see Book); nothing that happens to it is a fact itself.
	Retro bool `json:"retro,omitempty"`
}

// Seen is since when an open issue has been in one state nobody works on.
type Seen struct {
	Class string    `json:"class"`
	Since time.Time `json:"since"`
}

// ForeignClaim describes another sup instance's active claim on an item.
type ForeignClaim struct {
	Instance string    `json:"instance"`
	Host     string    `json:"host"`
	Team     string    `json:"team"`
	Login    string    `json:"login"`
	Agent    string    `json:"agent"`
	Session  string    `json:"session"`
	At       time.Time `json:"at"`   // claim comment time
	Beat     time.Time `json:"beat"` // last heartbeat (zero: none)
	Status   string    `json:"status"`
	Since    time.Time `json:"since"` // when we first saw it without progress
}

// Message kinds sent to the coordinator.
const (
	MsgFYI      = "FYI"
	MsgQuestion = "QUESTION"
	MsgBlocked  = "BLOCKED"
	MsgStalled  = "STALLED"
	MsgDied     = "DIED"
	MsgLoop     = "LOOP"
	MsgFailed   = "FAILED"
	MsgIdle     = "IDLE" // team has open work but nothing running
)

type Message struct {
	ID         int       `json:"id"`
	Kind       string    `json:"kind"`
	From       string    `json:"from,omitempty"` // agent name or "supervisor"
	ItemID     string    `json:"item_id,omitempty"`
	Text       string    `json:"text"`
	NeedsReply bool      `json:"needs_reply"`
	Created    time.Time `json:"created"`
	Delivered  time.Time `json:"delivered,omitempty"`
	Reminded   time.Time `json:"reminded,omitempty"`
	Closed     time.Time `json:"closed,omitempty"`
	Resolution string    `json:"resolution,omitempty"`
	Escalated  bool      `json:"escalated,omitempty"`
	// HoldsReview: the item's worker asked this, and its PR is not reviewed
	// until it is answered or closed (the answer may change the PR).
	HoldsReview bool `json:"holds_review,omitempty"`
	// Immediate: an FYI the coordinator must see now (it has to act on it),
	// not held back for the next batch.
	Immediate bool `json:"immediate,omitempty"`
}

// Leftover is a resource the supervisor created and failed to remove.
// CoordRecord identifies the coordinator's pane across restarts of its CLI.
// A pane id alone is no identity (herdr hands the same ids out again), so
// the terminal id must match too.
type CoordRecord struct {
	Name     string `json:"name,omitempty"`     // the coordinator's herdr agent name
	Pane     string `json:"pane,omitempty"`     // pane it last ran in
	Terminal string `json:"terminal,omitempty"` // herdr terminal id of that pane
	Kind     string `json:"kind,omitempty"`     // agent kind (claude, codex, ...)
	Session  string `json:"session,omitempty"`  // its CLI session id, for resuming
	// Launched: started by `sup start`, so sup knows how to start it again
	// (a `sup up` coordinator was started by hand: sup only re-attaches it).
	Launched bool `json:"launched,omitempty"`
}

type Orphan struct {
	Seen time.Time `json:"seen"`
	Left string    `json:"left,omitempty"` // left alone because of this; not retried
	// Pane/Agent: a pane whose identity could not be told may still run that
	// agent in it; the checkout is never handed to another worker either.
	Pane  string `json:"pane,omitempty"`
	Agent string `json:"agent,omitempty"`
}

// QATrack is the acceptance state of one target.
type QATrack struct {
	// Armed: an open issue was seen in the target since its last acceptance
	// run, so finishing the target starts one (a milestone that was already
	// done when sup first saw it never does).
	Armed bool `json:"armed,omitempty"`
	// Rounds: acceptance rounds that filed issues since the last clean pass.
	Rounds     int       `json:"rounds,omitempty"`
	LastResult string    `json:"last_result,omitempty"` // PASS | FAIL
	LastReport string    `json:"last_report,omitempty"`
	LastSHA    string    `json:"last_sha,omitempty"`
	Last       time.Time `json:"last,omitempty"`
}

type Leftover struct {
	Agent string `json:"agent"`
	Pane  string `json:"pane,omitempty"`
	// Terminal: the terminal the pane held when closing it failed; a retry
	// closes the pane only while it still holds that terminal (herdr hands
	// pane ids out again).
	Terminal string `json:"terminal,omitempty"`
	Worktree string `json:"worktree,omitempty"`
	Branch   string `json:"branch,omitempty"`
	Delete   bool   `json:"delete,omitempty"` // also delete the branch (not with Careful)
	// Careful: also delete the branch, but only when its tip is the merged PR
	// head MergedSHA or is saved elsewhere (the checkout itself goes the safe
	// way, as always). For checkouts no agent ended.
	Careful   bool      `json:"careful,omitempty"`
	MergedSHA string    `json:"merged_sha,omitempty"`
	Since     time.Time `json:"since"`
	Tries     int       `json:"tries"`
	// Unsure: which terminal the pane holds cannot be told, so it is not
	// closed, and its agent may still run there: the record stays (checked
	// again quietly) and keeps its checkout and scratch dir, until the pane
	// is gone or shown to be another terminal.
	Unsure bool   `json:"unsure,omitempty"`
	Err    string `json:"err,omitempty"`
}

type State struct {
	Instance  string            `json:"instance"` // stable id of this sup instance (claims)
	Team      string            `json:"team"`
	Agents    map[string]*Agent `json:"agents"`
	Items     map[string]*Item  `json:"items"`
	Messages  []*Message        `json:"messages"`
	Tabs      map[string]string `json:"tabs"` // role -> tab id
	NextMsg   int               `json:"next_msg"`
	NextTask  int               `json:"next_task"`
	NextAgent map[string]int    `json:"next_agent"` // role -> seq
	Paused    bool              `json:"paused"`
	// Offline: the machine left the network (`sup offline`); nothing that
	// needs it runs and nobody is nudged until `sup online`.
	Offline       bool                 `json:"offline,omitempty"`
	OfflineSince  time.Time            `json:"offline_since,omitempty"`
	LastDelivery  time.Time            `json:"last_delivery"`
	SeenPRs       map[string]bool      `json:"seen_prs,omitempty"`        // external PR notices sent
	Notices       map[string]time.Time `json:"notices,omitempty"`         // dedupe keys -> last sent
	AllDoneNotice bool                 `json:"all_done_notice,omitempty"` // before IdleSig: the idle notice was sent
	// IdleSig is what the last "no work left" notice said (sent again when
	// that changes). Unhandled: open issues nobody works on, by key, and
	// since when; UnhandledMsg is the open question that lists the ones
	// that need a decision, UnhandledSig what it lists.
	IdleSig      string          `json:"idle_sig,omitempty"`
	Unhandled    map[string]Seen `json:"unhandled,omitempty"`
	UnhandledMsg int             `json:"unhandled_msg,omitempty"`
	UnhandledSig string          `json:"unhandled_sig,omitempty"`
	// RoleChosenKept: items record RoleChosen. State written before that
	// field lacks it, so the first issue sync after loading such state keeps
	// every queued role its labels would change (a `sup assign` it cannot tell).
	RoleChosenKept bool `json:"role_chosen_kept,omitempty"`
	// Leftovers are panes and worktrees whose cleanup failed; reconcile retries.
	Leftovers []Leftover `json:"leftovers,omitempty"`
	// Orphans are our worktrees no agent or active item uses: first seen, or
	// why they were left alone (uncommitted work). See sweepOrphans.
	Orphans map[string]Orphan `json:"orphans,omitempty"`
	// Coord is what sup knows about the coordinator it last saw or started.
	Coord CoordRecord `json:"coord,omitempty"`
	// OwnerWait: items whose owner `sup online` could not confirm; prompts
	// to their agents wait until a claim check does (kept across restarts).
	OwnerWait map[string]bool `json:"owner_wait,omitempty"`
	// ClaimSettle: issues (key -> release note, "" for the default) whose
	// claim comments this instance has to bring in line with its state. A
	// key goes in before an active claim is posted; reconcile reads the
	// issue's claims and releases ours while the issue is no longer ours
	// in progress, and drops the key once a read shows ours is not active.
	ClaimSettle map[string]string `json:"claim_settle,omitempty"`
	// QA tracks acceptance per target ("all", "milestone:<title>").
	QA map[string]*QATrack `json:"qa,omitempty"`

	path        string
	saved       bool
	dirReady    bool
	buf         bytes.Buffer
	indentBuf   bytes.Buffer
	lastCompact []byte
}

func New(team, path string) *State {
	return &State{
		Team: team, Agents: map[string]*Agent{}, Items: map[string]*Item{},
		Tabs: map[string]string{}, NextAgent: map[string]int{}, SeenPRs: map[string]bool{},
		Notices: map[string]time.Time{}, Unhandled: map[string]Seen{}, NextMsg: 1, NextTask: 1, path: path, Instance: NewID(),
	}
}

func Load(team, path string) (*State, error) {
	s := New(team, path)
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, s); err != nil {
		return nil, err
	}
	s.path = path
	if s.Agents == nil {
		s.Agents = map[string]*Agent{}
	}
	if s.Items == nil {
		s.Items = map[string]*Item{}
	}
	if s.Tabs == nil {
		s.Tabs = map[string]string{}
	}
	if s.NextAgent == nil {
		s.NextAgent = map[string]int{}
	}
	if s.SeenPRs == nil {
		s.SeenPRs = map[string]bool{}
	}
	if s.Unhandled == nil {
		s.Unhandled = map[string]Seen{}
	}
	if s.Notices == nil {
		s.Notices = map[string]time.Time{}
	}
	if s.Instance == "" {
		s.Instance = NewID()
	}
	return s, nil
}

// NewID returns a random 128-bit id formatted as a UUID (v4).
func NewID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// Save writes atomically when the state changed since the last successful save.
// A State with an empty path is memory-only.
func (s *State) Save() error { return s.save(false) }

// ForceSave writes atomically even if the state has not changed since the last
// save (used before a hot-upgrade re-exec to verify disk writability).
func (s *State) ForceSave() error { return s.save(true) }

func (s *State) save(force bool) error {
	if s.path == "" {
		return nil
	}
	s.buf.Reset()
	enc := json.NewEncoder(&s.buf)
	if err := enc.Encode(s); err != nil {
		return err
	}
	compact := s.buf.Bytes()
	if !force && s.saved && bytes.Equal(compact, s.lastCompact) {
		return nil
	}
	if !s.dirReady {
		if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
			return err
		}
		s.dirReady = true
	}
	s.indentBuf.Reset()
	if err := json.Indent(&s.indentBuf, bytes.TrimSuffix(compact, []byte("\n")), "", "  "); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	_ = os.Remove(tmp) // WriteFile keeps an existing file's mode
	if err := os.WriteFile(tmp, s.indentBuf.Bytes(), 0o600); err != nil {
		s.dirReady = false
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		s.dirReady = false
		return err
	}
	s.lastCompact = append(s.lastCompact[:0], compact...)
	s.saved = true
	return nil
}

func (s *State) AddMessage(m *Message) *Message {
	m.ID = s.NextMsg
	s.NextMsg++
	s.Messages = append(s.Messages, m)
	// keep history bounded
	if len(s.Messages) > 500 {
		var keep []*Message
		for i, x := range s.Messages {
			if x.Closed.IsZero() || i > len(s.Messages)-200 {
				keep = append(keep, x)
			}
		}
		s.Messages = keep
	}
	return m
}

func (s *State) Message(id int) *Message {
	for _, m := range s.Messages {
		if m.ID == id {
			return m
		}
	}
	return nil
}

// OpenMessages returns messages not yet closed (FYIs close on delivery).
func (s *State) OpenMessages() []*Message {
	out := []*Message{}
	for _, m := range s.Messages {
		if m.Closed.IsZero() {
			out = append(out, m)
		}
	}
	return out
}

// OpenMessagesCopy returns copies of the open messages, safe to hand out
// after the caller releases the engine lock (status/inbox serialization).
func (s *State) OpenMessagesCopy() []*Message {
	out := []*Message{}
	for _, m := range s.Messages {
		if m.Closed.IsZero() {
			c := *m
			out = append(out, &c)
		}
	}
	return out
}

// SortedItems returns items ordered for dispatch (issues by created time).
func (s *State) SortedItems() []*Item {
	out := make([]*Item, 0, len(s.Items))
	for _, it := range s.Items {
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Priority != out[j].Priority {
			return out[i].Priority
		}
		if !out[i].Created.Equal(out[j].Created) {
			return out[i].Created.Before(out[j].Created)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (s *State) SortedAgents() []*Agent {
	out := make([]*Agent, 0, len(s.Agents))
	for _, a := range s.Agents {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Active reports whether the item still needs work.
func (it *Item) Active() bool { return it.Phase != PhaseDone }
