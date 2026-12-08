package state

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// What went wrong in the team's work is kept as facts; a retro agent reads
// them now and then and proposes lessons, and only the ones a human keeps
// reach the agents (in their task prompts). The book lives in sup's own
// directory (.supervisor/lessons.json), never in the repository's files.

// Fact kinds: what sup saw go wrong on an item.
const (
	FactRefused    = "refused-report"   // a report sup turned down
	FactFindings   = "p0-p1-findings"   // review found P0 or P1 problems
	FactLongReview = "long-review"      // a third review round started
	FactDied       = "died"             // an agent exited unexpectedly
	FactGaveUp     = "gave-up"          // an agent reported it cannot continue
	FactHeld       = "held"             // the coordinator stopped the item
	FactEscalated  = "escalated"        // the coordinator asked the human
	FactUnreviewed = "unreviewed-merge" // commits went in that no review covered
)

// SevereFacts are serious enough that one is reason to propose a lesson.
var SevereFacts = map[string]bool{FactUnreviewed: true}

// MaxLessons is how many lessons a role keeps at most: more would bury the
// ones that matter, and a full role makes a proposal say what it replaces.
const MaxLessons = 8

const maxFacts = 200

// Fact is one kind of trouble on one item. The same kind again on the
// item (by an agent of the same role) counts up and moves it to the end.
type Fact struct {
	Seq   int       `json:"seq"`
	At    time.Time `json:"at"`   // first seen
	Last  time.Time `json:"last"` // last seen
	Count int       `json:"count"`
	Item  string    `json:"item"`
	Title string    `json:"title,omitempty"`
	Role  string    `json:"role,omitempty"`
	Kind  string    `json:"kind"`
	Text  string    `json:"text"` // the latest occurrence
}

// Lesson is one the human kept.
type Lesson struct {
	ID    string    `json:"id"` // L<n>
	Role  string    `json:"role"`
	Text  string    `json:"text"`
	Items []string  `json:"items"` // the items it was learned from
	Added time.Time `json:"added"` // kept (or last rewritten)
	Once  bool      `json:"once,omitempty"`
}

// Proposal actions.
const (
	ProposeAdd     = "add"
	ProposeRewrite = "rewrite"
	ProposeDrop    = "drop"
)

// Proposal is a change to the lessons that waits for the human.
type Proposal struct {
	N        int      `json:"n"` // stable while the batch waits
	Action   string   `json:"action"`
	Role     string   `json:"role,omitempty"`
	Lesson   string   `json:"lesson,omitempty"` // rewrite, drop: the lesson's id
	Text     string   `json:"text,omitempty"`
	Why      string   `json:"why"`
	Items    []string `json:"items,omitempty"`
	Replaces []string `json:"replaces,omitempty"` // add: lessons it merges or replaces
	Once     bool     `json:"once,omitempty"`     // learned from a single item
}

// Book is the lessons file.
type Book struct {
	Facts    []Fact `json:"facts,omitempty"`
	NextFact int    `json:"next_fact"`
	// Seen: facts up to this seq were handed to a retro; LastRetro is when.
	// RetroFrom: Seen before that retro (later facts were new to it).
	// Unreported: that retro has not reported yet; if it ends without
	// reporting, its facts go back to being fresh.
	Seen       int        `json:"seen,omitempty"`
	RetroFrom  int        `json:"retro_from,omitempty"`
	LastRetro  time.Time  `json:"last_retro,omitempty"`
	Unreported bool       `json:"unreported,omitempty"`
	Lessons    []Lesson   `json:"lessons,omitempty"`
	NextLesson int        `json:"next_lesson"`
	Proposals  []Proposal `json:"proposals,omitempty"`

	path        string
	saved       bool
	dirReady    bool
	buf         bytes.Buffer
	indentBuf   bytes.Buffer
	lastCompact []byte
}

// NewBook is an empty book saved at path ("" = memory only).
func NewBook(path string) *Book { return &Book{NextFact: 1, NextLesson: 1, path: path} }

// LoadBook reads the book at path (an empty one if there is none yet).
func LoadBook(path string) (*Book, error) {
	b := NewBook(path)
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return b, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, b); err != nil {
		return nil, err
	}
	b.path = path
	// numbers stay unique whatever the file says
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

// Save writes atomically when the book changed since the last successful save.
func (b *Book) Save() error { return b.save(false) }

// ForceSave writes atomically even if the book has not changed since the last save.
func (b *Book) ForceSave() error { return b.save(true) }

func (b *Book) save(force bool) error {
	if b.path == "" {
		return nil
	}
	b.buf.Reset()
	enc := json.NewEncoder(&b.buf)
	if err := enc.Encode(b); err != nil {
		return err
	}
	compact := b.buf.Bytes()
	if !force && b.saved && bytes.Equal(compact, b.lastCompact) {
		return nil
	}
	if !b.dirReady {
		if err := os.MkdirAll(filepath.Dir(b.path), 0o700); err != nil {
			return err
		}
		b.dirReady = true
	}
	b.indentBuf.Reset()
	if err := json.Indent(&b.indentBuf, bytes.TrimSuffix(compact, []byte("\n")), "", "  "); err != nil {
		return err
	}
	tmp := b.path + ".tmp"
	_ = os.Remove(tmp)
	if err := os.WriteFile(tmp, b.indentBuf.Bytes(), 0o600); err != nil {
		b.dirReady = false
		return err
	}
	if err := os.Rename(tmp, b.path); err != nil {
		b.dirReady = false
		return err
	}
	b.lastCompact = append(b.lastCompact[:0], compact...)
	b.saved = true
	return nil
}

// Note records a fact (f.Seq, Count and Last are set here).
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

// Copy is a copy that shares nothing with b (for reading off the lock).
func (b *Book) Copy() *Book {
	c := Book{
		NextFact:   b.NextFact,
		Seen:       b.Seen,
		RetroFrom:  b.RetroFrom,
		LastRetro:  b.LastRetro,
		Unreported: b.Unreported,
		NextLesson: b.NextLesson,
		path:       b.path,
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

// Fresh are the facts no retro has seen yet.
func (b *Book) Fresh() []Fact {
	var out []Fact
	for _, f := range b.Facts {
		if f.Seq > b.Seen {
			out = append(out, f)
		}
	}
	return out
}

// Lesson returns the lesson with that id, or nil.
func (b *Book) Lesson(id string) *Lesson {
	for i := range b.Lessons {
		if b.Lessons[i].ID == id {
			return &b.Lessons[i]
		}
	}
	return nil
}

// RoleLessons are the lessons of one role.
func (b *Book) RoleLessons(role string) []Lesson {
	var out []Lesson
	for _, l := range b.Lessons {
		if l.Role == role {
			out = append(out, l)
		}
	}
	return out
}
