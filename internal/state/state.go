// Package state holds persistent team state and the lessons book.
package state

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/sessions"
)

const (
	KindIssue      = "issue"
	KindPR         = "pr"
	KindTask       = "task"
	PhaseQueued    = "queued"
	PhaseWorking   = "working"
	PhasePROpen    = "pr_open"
	PhaseReviewing = "reviewing"
	PhaseFixing    = "fixing"
	PhaseChoosing  = "choosing"
	PhaseCleanup   = "cleanup"
	PhaseDone      = "done"
	PhaseFailed    = "failed"
	MsgFYI         = "FYI"
	MsgQuestion    = "QUESTION"
	MsgBlocked     = "BLOCKED"
	MsgStalled     = "STALLED"
	MsgDied        = "DIED"
	MsgLoop        = "LOOP"
	MsgFailed      = "FAILED"
	MsgIdle        = "IDLE"
	FactRefused    = "refused-report"
	FactFindings   = "p0-p1-findings"
	FactLongReview = "long-review"
	FactDied       = "died"
	FactGaveUp     = "gave-up"
	FactHeld       = "held"
	FactEscalated  = "escalated"
	FactUnreviewed = "unreviewed-merge"
	ProposeAdd     = "add"
	ProposeRewrite = "rewrite"
	ProposeDrop    = "drop"
	MaxLessons     = 8
	maxFacts       = 200
)

var SevereFacts = map[string]bool{FactUnreviewed: true}

type Agent struct {
	Name         string    `json:"name"`
	Role         string    `json:"role"`
	Kind         string    `json:"kind"`
	Model        string    `json:"model,omitempty"`
	Effort       string    `json:"effort,omitempty"`
	PaneID       string    `json:"pane_id"`
	TabID        string    `json:"tab_id"`
	Terminal     string    `json:"terminal,omitempty"`
	Shell        string    `json:"shell,omitempty"` // its PID and start
	Worktree     string    `json:"worktree,omitempty"`
	Branch       string    `json:"branch,omitempty"`
	ItemID       string    `json:"item_id,omitempty"`
	Started      time.Time `json:"started"`
	Ready        bool      `json:"ready"`
	Admitted     bool      `json:"admitted,omitempty"`
	Status       string    `json:"status"`
	StatusSince  time.Time `json:"status_since"`
	StatusSeq    uint64    `json:"status_seq"`
	Failed       time.Time `json:"failed,omitempty"`
	Expecting    bool      `json:"expecting"`
	LastPrompt   time.Time `json:"last_prompt"`
	LastReport   time.Time `json:"last_report"`
	Nudges       int       `json:"nudges"`
	ScreenHash   string    `json:"screen_hash,omitempty"`
	ScreenAt     time.Time `json:"screen_at"`
	StallAlerted bool      `json:"stall_alerted,omitempty"`
	Outbox       []string  `json:"outbox,omitempty"`
	Token        string    `json:"token,omitempty"`
	CPUTime      int64     `json:"cpu_ns,omitempty"`
	BlockedSeq   uint64    `json:"blocked_seq,omitempty"`
	AutoSeq      uint64    `json:"auto_seq,omitempty"`
	AutoTries    int       `json:"auto_tries,omitempty"`
	Releasing    bool      `json:"releasing,omitempty"`
	Session      string    `json:"session,omitempty"`
	SeenSession  string    `json:"seen_session,omitempty"`
	Epoch        int       `json:"epoch,omitempty"`
}

type Item struct {
	ID              string        `json:"id"`
	Kind            string        `json:"kind"`
	Key             string        `json:"key"`
	Title           string        `json:"title"`
	URL             string        `json:"url,omitempty"`
	Role            string        `json:"role"`
	Task            string        `json:"task,omitempty"`
	Phase           string        `json:"phase"`
	PR              int           `json:"pr,omitempty"`
	ForIssue        string        `json:"for_issue,omitempty"` // external PR: the issue its branch names
	Worker          string        `json:"worker,omitempty"`
	Reviewer        string        `json:"reviewer,omitempty"`
	Rounds          int           `json:"rounds"`
	Held            bool          `json:"held,omitempty"`
	HeldWhy         string        `json:"held_why,omitempty"`
	Respawns        int           `json:"respawns,omitempty"`
	Summary         string        `json:"summary,omitempty"`
	Created         time.Time     `json:"created"`
	Updated         time.Time     `json:"updated"`
	Closed          time.Time     `json:"closed,omitempty"`
	KeepAgent       bool          `json:"keep_agent,omitempty"`
	Priority        bool          `json:"priority,omitempty"`
	RoleChosen      bool          `json:"role_chosen,omitempty"`
	Findings        string        `json:"findings,omitempty"`
	Stuck           time.Time     `json:"stuck,omitempty"`
	WorkerSessions  []string      `json:"worker_sessions,omitempty"`
	WorkerNames     []string      `json:"worker_names,omitempty"`
	ReviewerNames   []string      `json:"reviewer_names,omitempty"`
	LeftoverSweep   bool          `json:"leftover_sweep,omitempty"`
	SweepOf         string        `json:"sweep_of,omitempty"` // the work whose stopped agents this task cleans up after
	Foreign         *ForeignClaim `json:"foreign,omitempty"`
	Takeover        string        `json:"takeover,omitempty"`
	OwnerChecked    time.Time     `json:"owner_checked,omitempty"`
	ClaimComment    int64         `json:"claim_comment,omitempty"`
	ClaimAgent      string        `json:"claim_agent,omitempty"`
	ClaimRole       string        `json:"claim_role,omitempty"`
	ClaimSession    string        `json:"claim_session,omitempty"`
	ClaimSupersede  string        `json:"claim_supersedes,omitempty"`
	ClaimModel      string        `json:"claim_model,omitempty"`
	ClaimCLI        string        `json:"claim_cli,omitempty"`
	ClaimEffort     string        `json:"claim_effort,omitempty"`
	ClaimSynced     bool          `json:"claim_synced,omitempty"`
	LookupFails     int           `json:"lookup_fails,omitempty"`
	Tally           string        `json:"tally,omitempty"`
	FullTests       string        `json:"full_tests,omitempty"`
	FullTestsManual bool          `json:"full_tests_manual,omitempty"`
	ReviewMark      int64         `json:"review_mark,omitempty"`
	ReviewMarked    bool          `json:"review_marked,omitempty"`
	ReviewSHA       string        `json:"review_sha,omitempty"`
	ReviewedSHA     string        `json:"reviewed_sha,omitempty"`
	ReviewedBy      string        `json:"reviewed_by,omitempty"`
	RoundMoved      bool          `json:"round_moved,omitempty"`
	ScopeBase       string        `json:"scope_base,omitempty"`
	ConflictSeen    string        `json:"conflict_seen,omitempty"`
	Conflicts       []string      `json:"conflicts,omitempty"`
	ConflictTold    string        `json:"conflict_told,omitempty"`
	PendingClose    string        `json:"pending_close,omitempty"`
	WorkerParked    bool          `json:"worker_parked,omitempty"`
	KeptWorktree    string        `json:"kept_worktree,omitempty"`
	KeptBranch      string        `json:"kept_branch,omitempty"`
	Merged          bool          `json:"merged,omitempty"`
	MergedSHA       string        `json:"merged_sha,omitempty"`
	MergeSeen       time.Time     `json:"merge_seen,omitempty"`
	FullTestsLabel  string        `json:"full_tests_label,omitempty"`
	TestsManual     string        `json:"tests_manual,omitempty"`
	LastBeat        time.Time     `json:"last_beat,omitempty"`
	Milestone       string        `json:"milestone,omitempty"`
	QATarget        string        `json:"qa_target,omitempty"`
	QARound         int           `json:"qa_round,omitempty"`
	QASHA           string        `json:"qa_sha,omitempty"`
	BlockedBy       []string      `json:"blocked_by,omitempty"`
	DepsAt          time.Time     `json:"deps_at,omitempty"`
	DepFails        int           `json:"dep_fails,omitempty"`
	DepErr          string        `json:"dep_err,omitempty"`
	WaitedFor       []string      `json:"waited_for,omitempty"`
	Base            string        `json:"base,omitempty"`
	BaseWhy         string        `json:"base_why,omitempty"`
	AnswerTurn      string        `json:"answer_turn,omitempty"`
	ReviewAskDue    bool          `json:"review_ask_due,omitempty"`
	Direction       string        `json:"direction,omitempty"`
	Redo            string        `json:"redo,omitempty"`
	OptionsAt       int           `json:"options_at,omitempty"`
	SpelledOut      bool          `json:"spelled_out,omitempty"`
	Retro           bool          `json:"retro,omitempty"`
}

func (it *Item) Active() bool { return it.Phase != PhaseDone }

type Seen struct {
	Class string    `json:"class"`
	Since time.Time `json:"since"`
}

type UnreadableMsg struct {
	ID int `json:"id"`
	PR int `json:"pr"`
}

// LeftBehind is an agent whose resource record nobody has looked at yet, and
// the work it was on.
type LeftBehind struct {
	Label string `json:"label"`
	Agent string `json:"agent"`
	Asked int    `json:"asked,omitempty"` // the message about its record being unreadable
}

type PRClaim struct {
	PR      int       `json:"pr"`
	Session string    `json:"session"`
	At      time.Time `json:"at"`
}

type ForeignClaim struct {
	Instance string    `json:"instance"`
	Host     string    `json:"host"`
	Team     string    `json:"team"`
	Login    string    `json:"login"`
	Agent    string    `json:"agent"`
	Session  string    `json:"session"`
	At       time.Time `json:"at"`
	Beat     time.Time `json:"beat"`
	Status   string    `json:"status"`
	Since    time.Time `json:"since"`
}

type Message struct {
	ID          int       `json:"id"`
	Kind        string    `json:"kind"`
	From        string    `json:"from,omitempty"`
	ItemID      string    `json:"item_id,omitempty"`
	Text        string    `json:"text"`
	NeedsReply  bool      `json:"needs_reply"`
	Created     time.Time `json:"created"`
	Delivered   time.Time `json:"delivered,omitempty"`
	Reminded    time.Time `json:"reminded,omitempty"`
	Closed      time.Time `json:"closed,omitempty"`
	Resolution  string    `json:"resolution,omitempty"`
	Escalated   bool      `json:"escalated,omitempty"`
	HoldsReview bool      `json:"holds_review,omitempty"`
	Immediate   bool      `json:"immediate,omitempty"`
}

type CoordRecord struct {
	Name     string `json:"name,omitempty"`
	Pane     string `json:"pane,omitempty"`
	Terminal string `json:"terminal,omitempty"`
	Shell    string `json:"shell,omitempty"` // its PID and start
	Kind     string `json:"kind,omitempty"`
	Session  string `json:"session,omitempty"`
	Launched bool   `json:"launched,omitempty"`
}

type Orphan struct {
	Seen  time.Time `json:"seen"`
	Left  string    `json:"left,omitempty"`
	Pane  string    `json:"pane,omitempty"`
	Agent string    `json:"agent,omitempty"`
}

type WorktreeSession struct {
	sessions.Place
	Gone time.Time `json:"gone,omitempty"` // when the worktree was first found gone
}

type QATrack struct {
	Armed      bool      `json:"armed,omitempty"`
	Rounds     int       `json:"rounds,omitempty"`
	LastResult string    `json:"last_result,omitempty"`
	LastReport string    `json:"last_report,omitempty"`
	LastSHA    string    `json:"last_sha,omitempty"`
	Last       time.Time `json:"last,omitempty"`
}

// Where Leftover.Holds comes from. Empty: recorded with the pane.
const (
	HoldsUnread  = "unread"  // an older record, and herdr did not say yet where its pane works: it may be any checkout
	HoldsGuessed = "guessed" // an older record: every checkout it may work in
)

type Leftover struct {
	Agent     string    `json:"agent"`
	Pane      string    `json:"pane,omitempty"`
	Terminal  string    `json:"terminal,omitempty"`
	Shell     string    `json:"shell,omitempty"`
	Session   string    `json:"session,omitempty"`
	Holds     []string  `json:"holds,omitempty"` // checkouts nobody else gets while the pane is open
	HoldsFrom string    `json:"holds_from,omitempty"`
	NoLabel   bool      `json:"no_label,omitempty"` // the label may have been put on somebody else's pane
	Worktree  string    `json:"worktree,omitempty"`
	Branch    string    `json:"branch,omitempty"`
	Delete    bool      `json:"delete,omitempty"`
	Careful   bool      `json:"careful,omitempty"`
	MergedSHA string    `json:"merged_sha,omitempty"`
	Since     time.Time `json:"since"`
	Tries     int       `json:"tries"`
	Unsure    bool      `json:"unsure,omitempty"`
	Err       string    `json:"err,omitempty"`
}

type State struct {
	Instance       string               `json:"instance"`
	Team           string               `json:"team"`
	Agents         map[string]*Agent    `json:"agents"`
	Items          map[string]*Item     `json:"items"`
	Messages       []*Message           `json:"messages"`
	Tabs           map[string]string    `json:"tabs"`
	NextMsg        int                  `json:"next_msg"`
	NextTask       int                  `json:"next_task"`
	NextAgent      map[string]int       `json:"next_agent"`
	Paused         bool                 `json:"paused"`
	Offline        bool                 `json:"offline,omitempty"`
	OfflineSince   time.Time            `json:"offline_since,omitempty"`
	LastDelivery   time.Time            `json:"last_delivery"`
	SeenPRs        map[string]bool      `json:"seen_prs,omitempty"`
	Notices        map[string]time.Time `json:"notices,omitempty"`
	AllDoneNotice  bool                 `json:"all_done_notice,omitempty"`
	IdleSig        string               `json:"idle_sig,omitempty"`
	StuckSig       string               `json:"stuck_sig,omitempty"`
	Unhandled      map[string]Seen      `json:"unhandled,omitempty"`
	UnhandledMsg   int                  `json:"unhandled_msg,omitempty"`
	UnhandledSig   string               `json:"unhandled_sig,omitempty"`
	RoleChosenKept bool                 `json:"role_chosen_kept,omitempty"`
	Leftovers      []Leftover           `json:"leftovers,omitempty"`
	LeftBehind     []LeftBehind         `json:"left_behind,omitempty"`
	Orphans        map[string]Orphan    `json:"orphans,omitempty"`
	// WorktreeSessions holds the agent sessions to delete once their worktree is gone, by session ID.
	WorktreeSessions map[string]WorktreeSession `json:"worktree_sessions,omitempty"`
	SessionsAdopted  bool                       `json:"sessions_adopted,omitempty"`
	Coord            CoordRecord                `json:"coord,omitempty"`
	OwnerWait        map[string]bool            `json:"owner_wait,omitempty"`
	ClaimSettle      map[string]string          `json:"claim_settle,omitempty"`
	// AdoptWait holds the PR each issue waits for before anyone starts on it, by item.
	AdoptWait map[string]int `json:"adopt_wait,omitempty"`
	// UnreadableMsgs holds the questions about issues whose claims cannot be read, by issue.
	UnreadableMsgs map[string]UnreadableMsg `json:"unreadable_msgs,omitempty"`
	// PRClaims holds the claims our reviewers posted on PRs and that we have not seen released, by agent.
	PRClaims map[string]PRClaim  `json:"pr_claims,omitempty"`
	QA       map[string]*QATrack `json:"qa,omitempty"`
	jsonSaver
}

func initMap[K comparable, V any](m *map[K]V) {
	if *m == nil {
		*m = map[K]V{}
	}
}

func (s *State) initMaps() {
	initMap(&s.Agents)
	initMap(&s.Items)
	initMap(&s.Tabs)
	initMap(&s.NextAgent)
	initMap(&s.SeenPRs)
	initMap(&s.Notices)
	initMap(&s.Unhandled)
}

func New(team, path string) *State {
	s := &State{Team: team, NextMsg: 1, NextTask: 1, jsonSaver: jsonSaver{path: path}, Instance: NewID()}
	s.initMaps()
	return s
}

type jsonSaver struct {
	path           string
	saved          bool
	buf, indentBuf bytes.Buffer
	lastCompact    []byte
}

func (j *jsonSaver) save(v any, force bool) error {
	if j.path == "" {
		return nil
	}
	j.buf.Reset()
	if err := json.NewEncoder(&j.buf).Encode(v); err != nil {
		return err
	}
	compact := j.buf.Bytes()
	if !force && j.saved && bytes.Equal(compact, j.lastCompact) {
		if _, err := os.Stat(j.path); err == nil {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(j.path), 0o700); err != nil {
		return err
	}
	j.indentBuf.Reset()
	if err := json.Indent(&j.indentBuf, bytes.TrimSuffix(compact, []byte("\n")), "", "  "); err != nil {
		return err
	}
	tmp := j.path + ".tmp"
	_ = os.Remove(tmp)
	if err := os.WriteFile(tmp, j.indentBuf.Bytes(), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, j.path); err != nil {
		return err
	}
	j.lastCompact = append(j.lastCompact[:0], compact...)
	j.saved = true
	return nil
}

func loadJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return json.Unmarshal(b, v)
}

func Load(team, path string) (*State, error) {
	s := New(team, path)
	if err := loadJSON(path, s); err != nil {
		return nil, err
	}
	s.path = path
	s.initMaps()
	if s.Instance == "" {
		s.Instance = NewID()
	}
	return s, nil
}

func NewID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func (s *State) Save() error      { return s.jsonSaver.save(s, false) }
func (s *State) ForceSave() error { return s.jsonSaver.save(s, true) }

func (s *State) AddMessage(m *Message) *Message {
	m.ID = s.NextMsg
	s.NextMsg++
	s.Messages = append(s.Messages, m)
	if len(s.Messages) > 500 {
		cut := len(s.Messages) - 200
		var keep []*Message
		for i, x := range s.Messages {
			if x.Closed.IsZero() || i > cut {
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

func (s *State) OpenMessages() []*Message {
	out := []*Message{}
	for _, m := range s.Messages {
		if m.Closed.IsZero() {
			out = append(out, m)
		}
	}
	return out
}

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

func (s *State) SortedItems() []*Item {
	out := make([]*Item, 0, len(s.Items))
	for _, it := range s.Items {
		out = append(out, it)
	}
	slices.SortFunc(out, func(a, b *Item) int {
		if a.Priority != b.Priority {
			if a.Priority {
				return -1
			}
			return 1
		}
		if c := a.Created.Compare(b.Created); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

func (s *State) SortedAgents() []*Agent {
	out := make([]*Agent, 0, len(s.Agents))
	for _, a := range s.Agents {
		out = append(out, a)
	}
	slices.SortFunc(out, func(a, b *Agent) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

// ---- lessons book ----

type Fact struct {
	Seq   int       `json:"seq"`
	At    time.Time `json:"at"`
	Last  time.Time `json:"last"`
	Count int       `json:"count"`
	Item  string    `json:"item"`
	Title string    `json:"title,omitempty"`
	Role  string    `json:"role,omitempty"`
	Kind  string    `json:"kind"`
	Text  string    `json:"text"`
}

type Lesson struct {
	ID    string    `json:"id"`
	Role  string    `json:"role"`
	Text  string    `json:"text"`
	Items []string  `json:"items"`
	Added time.Time `json:"added"`
	Once  bool      `json:"once,omitempty"`
}

type Proposal struct {
	N        int      `json:"n"`
	Action   string   `json:"action"`
	Role     string   `json:"role,omitempty"`
	Lesson   string   `json:"lesson,omitempty"`
	Text     string   `json:"text,omitempty"`
	Why      string   `json:"why"`
	Items    []string `json:"items,omitempty"`
	Replaces []string `json:"replaces,omitempty"`
	Once     bool     `json:"once,omitempty"`
}

type Book struct {
	Facts      []Fact     `json:"facts,omitempty"`
	NextFact   int        `json:"next_fact"`
	Seen       int        `json:"seen,omitempty"`
	RetroFrom  int        `json:"retro_from,omitempty"`
	LastRetro  time.Time  `json:"last_retro,omitempty"`
	Unreported bool       `json:"unreported,omitempty"`
	Lessons    []Lesson   `json:"lessons,omitempty"`
	NextLesson int        `json:"next_lesson"`
	Proposals  []Proposal `json:"proposals,omitempty"`
	jsonSaver
}

func NewBook(path string) *Book {
	return &Book{NextFact: 1, NextLesson: 1, jsonSaver: jsonSaver{path: path}}
}

func LoadBook(path string) (*Book, error) {
	b := NewBook(path)
	if err := loadJSON(path, b); err != nil {
		return nil, err
	}
	b.path = path
	b.NextFact = max(b.NextFact, b.Seen+1)
	for _, f := range b.Facts {
		b.NextFact = max(b.NextFact, f.Seq+1)
	}
	for _, l := range b.Lessons {
		if n, err := strconv.Atoi(strings.TrimPrefix(l.ID, "L")); err == nil {
			b.NextLesson = max(b.NextLesson, n+1)
		}
	}
	return b, nil
}

func (b *Book) Save() error      { return b.jsonSaver.save(b, false) }
func (b *Book) ForceSave() error { return b.jsonSaver.save(b, true) }

func (b *Book) Note(f Fact) {
	f.Seq, f.Last = b.NextFact, f.At
	b.NextFact++
	for i, o := range b.Facts {
		if o.Item == f.Item && o.Kind == f.Kind && o.Role == f.Role {
			f.At, f.Count = o.At, o.Count+1
			b.Facts = append(b.Facts[:i:i], b.Facts[i+1:]...)
			break
		}
	}
	if f.Count == 0 {
		f.Count = 1
	}
	b.Facts = append(b.Facts, f)
	if len(b.Facts) > maxFacts {
		b.Facts = b.Facts[len(b.Facts)-maxFacts:]
	}
}

func (b *Book) Copy() *Book {
	c := Book{
		NextFact: b.NextFact, Seen: b.Seen, RetroFrom: b.RetroFrom, LastRetro: b.LastRetro,
		Unreported: b.Unreported, NextLesson: b.NextLesson, jsonSaver: jsonSaver{path: b.path},
	}
	c.Facts = slices.Clone(b.Facts)
	c.Lessons = slices.Clone(b.Lessons)
	for i := range c.Lessons {
		c.Lessons[i].Items = slices.Clone(c.Lessons[i].Items)
	}
	c.Proposals = slices.Clone(b.Proposals)
	for i := range c.Proposals {
		c.Proposals[i].Items = slices.Clone(c.Proposals[i].Items)
		c.Proposals[i].Replaces = slices.Clone(c.Proposals[i].Replaces)
	}
	return &c
}

func (b *Book) Fresh() []Fact {
	var out []Fact
	for _, f := range b.Facts {
		if f.Seq > b.Seen {
			out = append(out, f)
		}
	}
	return out
}

func (b *Book) Lesson(id string) *Lesson {
	for i := range b.Lessons {
		if b.Lessons[i].ID == id {
			return &b.Lessons[i]
		}
	}
	return nil
}

func (b *Book) RoleLessons(role string) []Lesson {
	var out []Lesson
	for _, l := range b.Lessons {
		if l.Role == role {
			out = append(out, l)
		}
	}
	return out
}
