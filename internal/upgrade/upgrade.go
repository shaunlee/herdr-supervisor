// Package upgrade lets a running daemon replace itself with a newly built
// sup binary in place (same PID, same herdr pane), keeping workers running.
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

// Fingerprint identifies a binary on disk (follows symlinks).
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

// Stamp is the release version, set at build time by scripts/build.sh:
// YYMMDD.N, the build date and the git revision count (e.g. 261124.11). A
// plain `go build` leaves "dev".
var Stamp = "dev"

// StampOf is the version of the binary at path: its build stamp, or for a
// plain `go build` (no stamp) the same YYMMDD.N worked out from the git
// repository the binary sits in: the day the file was written and the
// revision count at that time. "dev" when neither can be told.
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
	out, err := exec.Command("git", "-C", filepath.Dir(real), "rev-list", "--count",
		fmt.Sprintf("--before=@%d", at.Unix()), "HEAD").Output()
	n := strings.TrimSpace(string(out))
	if err != nil || n == "" || n == "0" {
		return "dev"
	}
	return at.Format("060102") + "." + n
}

// Label is how a build is shown: its stamp, or "dev-<hash>" when unstamped.
// The content hash (Version) stays the identity hot upgrades compare.
func Label(stamp, hash string) string {
	if stamp == "" || stamp == "dev" {
		return "dev-" + hash
	}
	return stamp
}

// Version is a short content hash of a binary.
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

// SelfPath is the path this process was started from, without resolving
// symlinks (so retargeting a symlink is picked up as a new version).
func SelfPath() string {
	if strings.ContainsRune(os.Args[0], filepath.Separator) {
		if p, err := filepath.Abs(os.Args[0]); err == nil {
			return p
		}
	}
	if p, err := exec.LookPath(os.Args[0]); err == nil {
		if ap, err := filepath.Abs(p); err == nil {
			return ap
		}
	}
	p, _ := os.Executable()
	return p
}

// Verify runs `<path> version` to make sure a new build actually starts.
func Verify(path string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "version").Output()
	if err != nil {
		return "", fmt.Errorf("new binary failed `version`: %v", err)
	}
	if !strings.HasPrefix(string(out), "sup ") {
		return "", fmt.Errorf("unexpected `version` output: %q", strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// Watcher reports when the binary changed and has been stable for Settle.
type Watcher struct {
	Path    string
	Settle  time.Duration
	base    Fingerprint
	changed Fingerprint
	since   time.Time
}

func NewWatcher(path string) *Watcher {
	fp, _ := Stat(path)
	return &Watcher{Path: path, Settle: 3 * time.Second, base: fp}
}

// Due returns true once a changed binary has stopped changing.
func (w *Watcher) Due(now time.Time) bool {
	fp, err := Stat(w.Path)
	if err != nil || fp == w.base {
		w.since = time.Time{}
		return false
	}
	if fp != w.changed || w.since.IsZero() {
		w.changed, w.since = fp, now // still being written, or a new change
		return false
	}
	return now.Sub(w.since) >= w.Settle
}

// Accept marks the current binary as the running one (after a failed verify,
// so we don't retry the same broken build in a loop).
func (w *Watcher) Accept() {
	w.base, _ = Stat(w.Path)
	w.since = time.Time{}
}

// Exec replaces the current process with path, same args and environment
// plus env (KEY=value entries).
func Exec(path string, env ...string) error {
	return syscall.Exec(path, append([]string{path}, os.Args[1:]...), append(os.Environ(), env...))
}

// Capabilities a build announces (`SUP_PRINT_CAPS=1 sup version`), so an
// older daemon knows what the binary it hands over to understands, and a
// newer one does not hand an older binary things it would misread.
const (
	CapLockFD      = "lock-fd"      // adopts the daemon lock passed in ipc.LockEnv
	CapCheckConfig = "check-config" // `sup daemon --check` validates a startup
)

// Caps is what this build supports.
var Caps = []string{CapLockFD, CapCheckConfig}

// Probe runs `<path> version` and returns its version line and capabilities
// (none for builds older than capability reporting).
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

// CheckStart runs `<path> daemon --check --repo root`: the new build loads
// this repo's config, roles and tracker exactly as a start would, without
// starting anything.
func CheckStart(path, root string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "daemon", "--check", "--repo", root).CombinedOutput()
	if err != nil {
		return fmt.Errorf("new binary cannot start this daemon: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
