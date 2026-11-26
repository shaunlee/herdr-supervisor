package tracker

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ErrDepsUnsupported: the tracker CLI is too old to report dependencies.
var ErrDepsUnsupported = errors.New("the tracker CLI does not know dependencies")

// unknownField: the CLI is too old to know the JSON field (the error names
// it; gt lists every field it does know, so the name alone is not enough).
func unknownField(err error, field string) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "unknown json field") && strings.Contains(err.Error(), `"`+field+`"`)
}

// depsField marks an error about an unknown JSON field as ErrDepsUnsupported.
func depsField(err error, cli, field string) error {
	if unknownField(err, field) {
		return fmt.Errorf("%w (%s has no %q field: upgrade %s): %v", ErrDepsUnsupported, cli, field, cli, err)
	}
	return err
}

// Dep is an issue another issue is blocked by.
type Dep struct {
	Ref   string // "#12", or "owner/repo#12" in another repository
	Key   string // the issue key in this repository; "" for another repository
	State string // open|closed; "" when the tracker did not say
}

// DepReader reads an issue's dependencies ("blocked by"). Trackers without
// them (gitlab, jira, none) don't implement it, and nothing waits there.
type DepReader interface {
	BlockedBy(ctx context.Context, key string) ([]Dep, error)
}

// Deps says how an agent marks an issue it files as waiting for another one
// ("" where the tracker has no dependencies).
func Deps(trackerName string) string {
	switch trackerName {
	case "gitea":
		return "`--blocked-by <M>` on `gt issue create`, or `gt issue edit <N> --add-blocked-by <M>`"
	case "github":
		return "`--blocked-by <M>` on `gh issue create`, or `gh issue edit <N> --add-blocked-by <M>`"
	}
	return ""
}

func sameRepo(a, b string) bool { return a == "" || strings.EqualFold(a, b) }

func (g *Gitea) BlockedBy(ctx context.Context, key string) ([]Dep, error) {
	self, err := g.self(ctx)
	if err != nil {
		return nil, err
	}
	var x struct {
		BlockedBy []struct {
			Number     int    `json:"number"`
			Repository string `json:"repository"`
		} `json:"blocked_by"`
	}
	args := append([]string{"issue", "view", key, "--json", "number,blocked_by"}, repoArgs(g.repo)...)
	if err := g.r.json(ctx, &x, args...); err != nil {
		return nil, depsField(err, "gt", "blocked_by")
	}
	var out []Dep
	for _, b := range x.BlockedBy {
		n := strconv.Itoa(b.Number)
		if sameRepo(b.Repository, self) {
			out = append(out, Dep{Ref: "#" + n, Key: n}) // its state: the open list, or GetIssue
			continue
		}
		d := Dep{Ref: b.Repository + "#" + n}
		var st struct {
			State string `json:"state"`
		}
		if err := g.r.json(ctx, &st, "issue", "view", d.Ref, "--json", "state"); err != nil {
			return nil, fmt.Errorf("dependency %s: %w", d.Ref, err)
		}
		d.State = strings.ToLower(st.State)
		out = append(out, d)
	}
	return out, nil
}

func (g *GitHub) BlockedBy(ctx context.Context, key string) ([]Dep, error) {
	var x struct {
		URL       string `json:"url"`
		BlockedBy struct {
			Nodes []struct {
				Number     int    `json:"number"`
				State      string `json:"state"`
				Repository struct {
					NameWithOwner string `json:"nameWithOwner"`
				} `json:"repository"`
			} `json:"nodes"`
		} `json:"blockedBy"`
	}
	args := append([]string{"issue", "view", key, "--json", "url,blockedBy"}, repoArgs(g.repo)...)
	if err := g.r.json(ctx, &x, args...); err != nil {
		return nil, depsField(err, "gh", "blockedBy")
	}
	self := repoOfURL(x.URL)
	var out []Dep
	for _, b := range x.BlockedBy.Nodes {
		n := strconv.Itoa(b.Number)
		d := Dep{Ref: "#" + n, Key: n, State: strings.ToLower(b.State)}
		if !sameRepo(b.Repository.NameWithOwner, self) {
			d.Ref, d.Key = b.Repository.NameWithOwner+"#"+n, ""
		}
		out = append(out, d)
	}
	return out, nil
}

// repoOfURL: "owner/name" of an issue URL https://host/owner/name/issues/N.
func repoOfURL(u string) string {
	parts := strings.Split(strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://"), "/")
	if len(parts) < 3 {
		return ""
	}
	return parts[1] + "/" + parts[2]
}
