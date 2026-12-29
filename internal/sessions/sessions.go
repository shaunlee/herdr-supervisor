// Package sessions removes the sessions coding agents stored for worktrees.
// A session is recognized by the ID the supervisor started it with; directory
// names only narrow down where to look.
package sessions

import (
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

const (
	worktreeMark = "-supervisor-worktrees-"
	uuidPattern  = `([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})`
)

var notAlnumRe = regexp.MustCompile(`[^A-Za-z0-9]`)

// layout is how an agent kind stores sessions: one directory per working
// directory, with a file and/or a directory per session in it.
type layout struct {
	env, home, sub string
	file, dir      *regexp.Regexp
}

var layouts = map[string]layout{
	"claude": {"CLAUDE_CONFIG_DIR", ".claude", "projects", regexp.MustCompile(`^` + uuidPattern + `\.jsonl$`), regexp.MustCompile(`^` + uuidPattern + `$`)},
	"pi":     {"PI_CODING_AGENT_DIR", ".pi/agent", "sessions", regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d-\d\d-\d\d-\d{3}Z_` + uuidPattern + `\.jsonl$`), nil},
	"grok":   {"GROK_HOME", ".grok", "sessions", nil, regexp.MustCompile(`^` + uuidPattern + `$`)},
}

func (l layout) store() string {
	base := os.Getenv(l.env)
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		base = filepath.Join(home, l.home)
	}
	return filepath.Join(base, l.sub)
}

func (l layout) idOf(ent fs.DirEntry) string {
	re := l.file
	if ent.IsDir() {
		re = l.dir
	} else if !ent.Type().IsRegular() {
		return ""
	}
	if re == nil {
		return ""
	}
	if m := re.FindStringSubmatch(ent.Name()); m != nil {
		return m[1]
	}
	return ""
}

// Place is where an agent stored a session.
type Place struct {
	Kind     string `json:"kind"`
	Store    string `json:"store"`
	Worktree string `json:"worktree"`
}

// PlaceFor returns where an agent kind stores sessions run in the named
// worktree; false if it does not store them by directory.
func PlaceFor(kind, worktree string) (Place, bool) {
	l, ok := layouts[kind]
	if !ok || l.store() == "" {
		return Place{}, false
	}
	return Place{Kind: kind, Store: l.store(), Worktree: worktree}, true
}

// plainName brings the agents' encodings of a working directory to one form.
func plainName(dir string) string {
	if p, err := url.PathUnescape(dir); err == nil {
		dir = p
	}
	return strings.TrimRight(notAlnumRe.ReplaceAllString(dir, "-"), "-")
}

// Locate finds the wanted session IDs that are stored under a supervisor worktree.
func Locate(wanted map[string]bool) (map[string]Place, error) {
	found := map[string]Place{}
	var errs []error
	for kind, l := range layouts {
		store := l.store()
		dirs, err := os.ReadDir(store)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
		for _, d := range dirs {
			plain := plainName(d.Name())
			i := strings.LastIndex(plain, worktreeMark)
			if i < 0 || !d.IsDir() {
				continue
			}
			ents, err := os.ReadDir(filepath.Join(store, d.Name()))
			errs = append(errs, err)
			for _, ent := range ents {
				if id := l.idOf(ent); wanted[id] {
					found[id] = Place{Kind: kind, Store: store, Worktree: plain[i+len(worktreeMark):]}
				}
			}
		}
	}
	return found, errors.Join(errs...)
}

// Remove deletes one session, and its directory if that leaves it empty.
// Nothing else in the directory is touched. Nil means the session is not
// stored there any more; a missing store is an error (fs.ErrNotExist).
func (p Place) Remove(id string) (removed []string, err error) {
	if id == "" { // idOf returns it for everything that is not a session
		return nil, errors.New("no session ID")
	}
	store, err := os.OpenRoot(p.Store)
	if err != nil {
		return nil, err
	}
	defer store.Close()
	dirs, err := fs.ReadDir(store.FS(), ".")
	if err != nil {
		return nil, err
	}
	var errs []error
	for _, d := range dirs {
		if !d.IsDir() || !strings.HasSuffix(plainName(d.Name()), "-"+plainName(p.Worktree)) {
			continue
		}
		names, err := p.removeIn(store, d.Name(), id)
		errs = append(errs, err)
		for _, n := range names {
			removed = append(removed, filepath.Join(p.Store, d.Name(), n))
		}
		if len(names) > 0 {
			// Rmdir, unlike os.Remove, only ever takes an empty directory.
			_ = syscall.Rmdir(filepath.Join(p.Store, d.Name(), "memory"))
			_ = syscall.Rmdir(filepath.Join(p.Store, d.Name()))
		}
	}
	return removed, errors.Join(errs...)
}

func (p Place) removeIn(store *os.Root, name, id string) (removed []string, err error) {
	dir, err := store.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	ents, err := fs.ReadDir(dir.FS(), ".")
	errs := []error{err}
	for _, ent := range ents {
		if layouts[p.Kind].idOf(ent) != id {
			continue
		}
		if err := dir.RemoveAll(ent.Name()); err != nil {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, ent.Name())
	}
	return removed, errors.Join(errs...)
}
