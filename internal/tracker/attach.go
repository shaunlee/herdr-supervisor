package tracker

import (
	"context"
	"encoding/json"
	"fmt"
)

// Attachment is a file the tracker holds on an issue or PR.
type Attachment struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// Attacher lists the files attached to an issue or PR (kind: "issue" |
// "pr"): sup deletes a local screenshot only once the tracker holds a copy.
type Attacher interface {
	Attachments(ctx context.Context, kind, key string) ([]Attachment, error)
}

// Attachments lists an issue's or PR's attachments (`gt <kind> attachment list`).
func (g *Gitea) Attachments(ctx context.Context, kind, key string) ([]Attachment, error) {
	if kind != "issue" && kind != "pr" {
		return nil, fmt.Errorf("attachments of a %q", kind)
	}
	out, err := g.r.run(ctx, append([]string{kind, "attachment", "list", key, "--json", "name,size", "--limit", "1000"}, repoArgs(g.repo)...)...)
	if err != nil {
		return nil, err
	}
	var as []Attachment
	if err := json.Unmarshal(out, &as); err != nil {
		return nil, fmt.Errorf("%s %s attachments: %w", kind, key, err)
	}
	return as, nil
}
