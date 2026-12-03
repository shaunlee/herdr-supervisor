package config

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// A team's name starts the herdr names of its agents, and herdr shares agent
// names across workspaces: two repos on one machine must not get the same
// one. The name is the repo's directory name; a repo whose directory name
// another repo here already uses gets a short code from its path. The name
// book (<state>/names/<name>, holding the repo path) remembers which repo
// uses which name, also while its team is down. A repo that no longer
// exists frees its name.

// StateBase is sup's machine-wide state directory.
func StateBase() string {
	if d := os.Getenv("SUP_STATE_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "sup")
}

func namesDir() string { return filepath.Join(StateBase(), "names") }

// teamNames: the directory name, then the same with a code from the path.
func teamNames(root string) [2]string {
	base := TeamName(filepath.Base(root))
	h := sha1.Sum([]byte(root))
	short := strings.TrimRight(base[:min(len(base), 9)], "-")
	return [2]string{base, short + "-" + hex.EncodeToString(h[:2])}
}

// nameOwner is the repo a name is booked for ("" when free).
func nameOwner(name string) string {
	b, err := os.ReadFile(filepath.Join(namesDir(), name))
	if err != nil {
		return ""
	}
	repo := strings.TrimSpace(string(b))
	if _, err := os.Stat(repo); err != nil {
		return ""
	}
	return repo
}

// teamFor is the repo's team name: the one booked for it, else the first
// free one. It books nothing (see BookTeam).
func teamFor(root string) string {
	names := teamNames(root)
	for _, n := range names {
		if nameOwner(n) == root {
			return n
		}
	}
	for _, n := range names {
		if nameOwner(n) == "" {
			return n
		}
	}
	return names[1] // both booked by other repos: a clash of path codes
}

// BookTeam books the repo's team name, so a repo of the same directory name
// started later gets another. The daemon calls it when it starts.
func BookTeam(root string) (string, error) {
	if err := os.MkdirAll(namesDir(), 0o700); err != nil {
		return "", err
	}
	for range 2 {
		name := teamFor(root)
		p := filepath.Join(namesDir(), name)
		if nameOwner(name) == root {
			return name, nil
		}
		if _, err := os.Lstat(p); err == nil { // booked for a repo that is gone
			tmp := p + ".tmp"
			if err := os.WriteFile(tmp, []byte(root+"\n"), 0o600); err != nil {
				return "", err
			}
			return name, os.Rename(tmp, p)
		}
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue // another repo booked it just now
		}
		if err != nil {
			return "", err
		}
		_, err = f.WriteString(root + "\n")
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		return name, err
	}
	return teamFor(root), nil
}
