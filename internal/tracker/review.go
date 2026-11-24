package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// ErrNoInline: the code host cannot list inline review comments.
var ErrNoInline = errors.New("this code host cannot list inline review comments")

// ReviewComment is one inline (diff-anchored) review comment on a PR,
// including replies in its thread.
type ReviewComment struct {
	ID     int64  `json:"id"`
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Author string `json:"author"`
	Body   string `json:"body,omitempty"`
	// Thread is the id of the thread's first comment when the tracker reports
	// reply links (GitHub in_reply_to_id); 0 when it does not (Gitea), and
	// then a thread is identified by path and line.
	Thread int64 `json:"thread,omitempty"`
	// Old: anchored on the old (base) side of the diff, a removed line; Line
	// then numbers the old file, not the PR head's.
	Old bool `json:"old,omitempty"`
}

// ReviewCommenter lists a PR's inline review comments, so the supervisor can
// check that reported findings really are inline threads.
type ReviewCommenter interface {
	ReviewComments(ctx context.Context, pr int) ([]ReviewComment, error)
}

// ReviewComments of a Jira setup come from its code host.
func (j *Jira) ReviewComments(ctx context.Context, pr int) ([]ReviewComment, error) {
	if rc, ok := j.code.(ReviewCommenter); ok {
		return rc.ReviewComments(ctx, pr)
	}
	return nil, ErrNoInline
}

func (g *Gitea) ReviewComments(ctx context.Context, pr int) ([]ReviewComment, error) {
	var raw []struct {
		ID      int64  `json:"id"`
		Path    string `json:"path"`
		Line    int    `json:"line"`
		OldLine int    `json:"old_line"`
		Author  user   `json:"author"`
		Body    string `json:"body"`
	}
	args := append([]string{"pr", "review", "comments", strconv.Itoa(pr), "--json", "id,path,line,old_line,author,body", "--limit", "1000"}, repoArgs(g.repo)...)
	if err := g.r.json(ctx, &raw, args...); err != nil {
		return nil, err
	}
	out := make([]ReviewComment, len(raw))
	for i, c := range raw {
		out[i] = ReviewComment{ID: c.ID, Path: c.Path, Line: c.Line, Author: string(c.Author), Body: c.Body, Old: c.Line == 0 && c.OldLine > 0}
	}
	return out, nil
}

func (g *GitHub) ReviewComments(ctx context.Context, pr int) ([]ReviewComment, error) {
	repo := "{owner}/{repo}"
	if g.repo != "" {
		repo = g.repo
	}
	b, err := g.r.run(ctx, "api", fmt.Sprintf("repos/%s/pulls/%d/comments", repo, pr), "--paginate", "--slurp")
	if err != nil {
		return nil, err
	}
	var pages [][]struct {
		ID           int64  `json:"id"`
		Path         string `json:"path"`
		Line         *int   `json:"line"`
		OriginalLine *int   `json:"original_line"`
		InReplyTo    int64  `json:"in_reply_to_id"`
		Side         string `json:"side"`
		User         user   `json:"user"`
		Body         string `json:"body"`
	}
	if err := json.Unmarshal(b, &pages); err != nil {
		return nil, fmt.Errorf("pull comments: %w", err)
	}
	var out []ReviewComment
	for _, p := range pages {
		for _, c := range p {
			line := 0
			if c.Line != nil {
				line = *c.Line
			} else if c.OriginalLine != nil { // outdated after a push: still the same thread
				line = *c.OriginalLine
			}
			thread := c.ID
			if c.InReplyTo != 0 {
				thread = c.InReplyTo // GitHub replies always point at the thread's first comment
			}
			out = append(out, ReviewComment{ID: c.ID, Path: c.Path, Line: line, Author: string(c.User), Body: c.Body, Thread: thread, Old: c.Side == "LEFT"})
		}
	}
	return out, nil
}
