package engine

import (
	"cmp"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/sessions"
	"github.com/shaunlee/herdr-supervisor/internal/state"
)

// recordSession remembers a session the supervisor started in a worktree. Only
// those: one merely seen in an agent's pane may be the user's own, resumed
// there. Call with e.mu held.
func (e *Engine) recordSession(id, kind, worktree string) {
	if id == "" || worktree == "" || worktree == e.Cfg.Root {
		return
	}
	if place, ok := sessions.PlaceFor(kind, filepath.Base(worktree)); ok {
		e.keepSessionRecord(id, place)
	}
}

func (e *Engine) keepSessionRecord(id string, place sessions.Place) {
	if e.St.WorktreeSessions == nil {
		e.St.WorktreeSessions = map[string]state.WorktreeSession{}
	}
	e.St.WorktreeSessions[id] = state.WorktreeSession{Place: place}
}

// sweepSessions deletes the recorded sessions of worktrees that have been gone
// for timing.session_keep_days.
func (e *Engine) sweepSessions() {
	e.adoptEarlierSessions()
	expired, err := e.expiredSessions()
	if err != nil {
		e.logf("agent sessions: cannot tell which worktrees are gone, nothing deleted: %v", err)
		return
	}
	failed, firstErr := 0, error(nil)
	for id, place := range expired {
		e.mu.Lock()
		resumed := e.sessionRunning(id)
		e.mu.Unlock()
		if resumed {
			continue
		}
		removed, err := place.Remove(id)
		for _, path := range removed {
			e.logf("agent sessions: deleted %s", path)
		}
		if err == nil {
			e.mu.Lock()
			delete(e.St.WorktreeSessions, id)
			e.mu.Unlock()
		} else if !errors.Is(err, fs.ErrNotExist) { // a missing store may only be unmounted: keep the record, quietly
			failed, firstErr = failed+1, cmp.Or(firstErr, err)
		}
	}
	if failed > 0 {
		e.logf("agent sessions: %d could not be deleted (will retry): %v", failed, firstErr)
	}
}

// adoptEarlierSessions records, once, the sessions from before the supervisor
// kept WorktreeSessions: items still list their IDs.
func (e *Engine) adoptEarlierSessions() {
	e.mu.Lock()
	if e.St.SessionsAdopted {
		e.mu.Unlock()
		return
	}
	earlier := map[string]bool{}
	for _, it := range e.St.Items {
		for _, id := range it.WorkerSessions {
			if _, ok := e.St.WorktreeSessions[id]; !ok && id != "" {
				earlier[id] = true
			}
		}
	}
	e.mu.Unlock()
	var found map[string]sessions.Place
	var err error
	if len(earlier) > 0 {
		if found, err = sessions.Locate(earlier); err != nil {
			e.logf("agent sessions: looking for earlier ones (will retry): %v", err)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for id, place := range found {
		e.keepSessionRecord(id, place)
	}
	e.St.SessionsAdopted = err == nil
}

// expiredSessions keeps the clocks and returns the sessions whose time is up.
func (e *Engine) expiredSessions() (map[string]sessions.Place, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	inUse, err := e.worktreesInUse()
	if err != nil {
		return nil, err
	}
	expired := map[string]sessions.Place{}
	for id, s := range e.St.WorktreeSessions {
		switch {
		case e.sessionRunning(id) || inUse(s.Worktree):
			s.Gone = time.Time{}
		case s.Gone.IsZero():
			s.Gone = e.Now()
		}
		e.St.WorktreeSessions[id] = s
		// Whole days are compared: a large setting would overflow a Duration.
		if !s.Gone.IsZero() && int(e.Now().Sub(s.Gone)/(24*time.Hour)) >= e.Cfg.Timing.SessionKeepDays {
			expired[id] = s.Place
		}
	}
	return expired, nil
}

// sessionRunning reports whether a worker or the coordinator has the session
// (the coordinator may also resume it later). herdr reports some sessions, pi's,
// as the path of their file, which has the ID in its name. Call with e.mu held.
func (e *Engine) sessionRunning(id string) bool {
	if strings.Contains(e.St.Coord.Session, id) {
		return true
	}
	for _, a := range e.St.Agents {
		if strings.Contains(a.Session, id) || strings.Contains(a.SeenSession, id) {
			return true
		}
	}
	return false
}

// worktreesInUse tells which worktree names an agent, a pending removal or a
// checkout (in place or in the attic) still has. Call with e.mu held: removals
// register under it before they move anything.
func (e *Engine) worktreesInUse() (func(name string) bool, error) {
	sup := filepath.Join(e.Cfg.Root, config.Dir)
	if _, err := os.Stat(sup); err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for name, a := range e.St.Agents {
		names[name], names[filepath.Base(a.Worktree)] = true, true
	}
	for _, l := range e.St.Leftovers {
		names[l.Agent], names[filepath.Base(l.Worktree)] = true, true
		for _, p := range l.Holds {
			names[filepath.Base(p)] = true
		}
	}
	checkouts, err := os.ReadDir(e.Cfg.WorktreeDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, c := range checkouts {
		names[c.Name()] = true
	}
	attic, err := os.ReadDir(filepath.Join(sup, "attic"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return func(name string) bool {
		return names[name] || slices.ContainsFunc(attic, func(moved os.DirEntry) bool {
			return strings.HasPrefix(strings.TrimPrefix(moved.Name(), ".removing-"), name+"-")
		})
	}, nil
}
