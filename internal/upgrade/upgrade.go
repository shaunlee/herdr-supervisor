// Package upgrade lets a running daemon replace itself in place.
package upgrade

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type Fingerprint struct {
	Size  int64
	Mod   time.Time
	Inode uint64
}

func Stat(path string) (Fingerprint, error) {
	st, err := os.Stat(path)
	if err != nil {
		return Fingerprint{}, err
	}
	fp := Fingerprint{Size: st.Size(), Mod: st.ModTime()}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		fp.Inode = uint64(sys.Ino)
	}
	return fp, nil
}

var Stamp = "dev"

func StampOf(path string) string {
	if Stamp != "" && Stamp != "dev" {
		return Stamp
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "dev"
	}
	st, err := os.Stat(real)
	if err != nil {
		return "dev"
	}
	at := st.ModTime()
	out, err := exec.Command("git", "-C", filepath.Dir(real), "rev-list", "--count", fmt.Sprintf("--before=@%d", at.Unix()), "HEAD").Output()
	if n := strings.TrimSpace(string(out)); err == nil && n != "" && n != "0" {
		return at.Format("060102") + "." + n
	}
	return "dev"
}

func Label(stamp, hash string) string {
	if stamp == "" || stamp == "dev" {
		return "dev-" + hash
	}
	return stamp
}

func Version(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return "unknown"
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "unknown"
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

func SelfPath() string {
	cand := os.Args[0]
	if !strings.ContainsRune(cand, filepath.Separator) {
		// a name found only through "." in PATH (exec.ErrDot) is not used
		if p, err := exec.LookPath(cand); err == nil {
			cand = p
		} else {
			cand = ""
		}
	}
	if cand != "" {
		if p, err := filepath.Abs(cand); err == nil {
			return p
		}
	}
	p, _ := os.Executable()
	return p
}

func Verify(path string) (string, error) {
	v, _, err := Probe(path)
	return v, err
}

type Watcher struct {
	Path          string
	Settle        time.Duration
	base, changed Fingerprint
	since         time.Time
}

func NewWatcher(path string) *Watcher {
	fp, _ := Stat(path)
	return &Watcher{Path: path, Settle: 3 * time.Second, base: fp}
}

func (w *Watcher) Due(now time.Time) bool {
	fp, err := Stat(w.Path)
	if err != nil || fp == w.base {
		w.since = time.Time{}
		return false
	}
	if fp != w.changed || w.since.IsZero() {
		w.changed, w.since = fp, now
		return false
	}
	return now.Sub(w.since) >= w.Settle
}

func (w *Watcher) Accept() {
	w.base, _ = Stat(w.Path)
	w.since = time.Time{}
}

func Exec(path string, env ...string) error {
	return syscall.Exec(path, append([]string{path}, os.Args[1:]...), append(os.Environ(), env...))
}

const (
	CapLockFD      = "lock-fd"
	CapCheckConfig = "check-config"
)

var Caps = []string{CapLockFD, CapCheckConfig}

func Probe(path string) (string, map[string]bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "version")
	cmd.Env = append(os.Environ(), "SUP_PRINT_CAPS=1")
	out, err := cmd.Output()
	if err != nil {
		return "", nil, fmt.Errorf("new binary failed `version`: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if !strings.HasPrefix(lines[0], "sup ") {
		return "", nil, fmt.Errorf("unexpected `version` output: %q", strings.TrimSpace(string(out)))
	}
	caps := map[string]bool{}
	for _, l := range lines[1:] {
		if rest, ok := strings.CutPrefix(l, "caps "); ok {
			for _, c := range strings.Fields(rest) {
				caps[c] = true
			}
		}
	}
	return lines[0], caps, nil
}

func CheckStart(path, root string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "daemon", "--check", "--repo", root).CombinedOutput()
	if err != nil {
		return fmt.Errorf("new binary cannot start this daemon: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
