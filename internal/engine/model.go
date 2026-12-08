package engine

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shaun/supervisor/internal/config"
)

// Claim comments name the model an agent runs on. Before the agent starts,
// only its configuration says which one (launchModel, often an alias such as
// "sonnet"); once it has answered, claude's session transcript records the
// exact model id (sessionModel), and claim updates switch to that.

// pick resolves a role's agent, model and thinking level from config.
func (e *Engine) pick(role string) config.Pick {
	kind := ""
	if r := e.Roles[role]; r != nil {
		kind = r.Kind
	}
	return e.Cfg.Resolve(role, kind)
}

// agentArgs builds a worker's CLI args: kind args, role-file args, the
// [roles.*] args, then the configured model and thinking level. A role's own [roles.<role>] entry
// beats a --model/effort flag in its role file, which beats [roles.default].
func (e *Engine) agentArgs(pk config.Pick, roleArgs []string) []string {
	kc := e.Cfg.Agents[pk.Agent]
	args := append(append(append([]string{}, kc.Args...), roleArgs...), pk.Args...)
	if pk.Model != "" && !(pk.ModelInherited && hasFlag(roleArgs, kc.ModelFlag, "{}")) {
		args = SetFlag(args, kc.ModelFlag, "{}", pk.Model)
	}
	if pk.Effort != "" && !(pk.EffortInherited && hasFlag(roleArgs, kc.EffortFlag, kc.EffortValue)) {
		args = SetFlag(args, kc.EffortFlag, kc.EffortValue, pk.Effort)
	}
	return args
}

// SetFlag: see config.SetFlag.
func SetFlag(args []string, flag, format, value string) []string {
	return config.SetFlag(args, flag, format, value)
}

func hasFlag(args []string, flag, format string) bool {
	if flag == "" {
		return false
	}
	if format == "" {
		format = "{}"
	}
	return flagValue(args, flag, format[:strings.Index(format+"{}", "{}")]) != ""
}

// flagValue returns the value of the last "flag <v>" / "flag=<v>" whose value
// starts with prefix (the one the CLI uses).
func flagValue(args []string, flag, prefix string) string {
	if flag == "" {
		return ""
	}
	v := ""
	for i, a := range args {
		if a == flag && i+1 < len(args) && strings.HasPrefix(args[i+1], prefix) {
			v = args[i+1]
		}
		if x, ok := strings.CutPrefix(a, flag+"="); ok && strings.HasPrefix(x, prefix) {
			v = x
		}
	}
	return strings.TrimPrefix(v, prefix)
}

// launchModel resolves the model an agent will start with, in claude's order:
// --model flag, ANTHROPIC_MODEL, project local settings, project settings,
// user settings. "" means the CLI's default.
func (e *Engine) launchModel(kind string, args []string) string {
	flag := e.Cfg.Agents[kind].ModelFlag
	if flag == "" {
		flag = "--model"
	}
	if v := flagValue(args, flag, ""); v != "" {
		return v
	}
	if kind != "claude" {
		return ""
	}
	if m := os.Getenv("ANTHROPIC_MODEL"); m != "" {
		return m
	}
	files := []string{
		filepath.Join(e.Cfg.Root, ".claude", "settings.local.json"),
		filepath.Join(e.Cfg.Root, ".claude", "settings.json"),
		filepath.Join(claudeDir(), "settings.json"),
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var s struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(b, &s) == nil && s.Model != "" {
			return s.Model
		}
	}
	return ""
}

func claudeDir() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude")
}

type sessionModelEntry struct {
	path  string
	size  int64
	mtime time.Time
	model string
}

var (
	sessionModelMu    sync.Mutex
	sessionModelCache = map[string]sessionModelEntry{}
	scanBufPool       = sync.Pool{New: func() any { b := make([]byte, 64<<10); return &b }}
	assistantNeedle   = []byte(`"assistant"`)
)

// sessionModel returns the model that answered most often in a claude
// session's transcript ("" if there is no transcript yet).
func sessionModel(session string) string {
	if session == "" || strings.ContainsAny(session, `/\*?[`) {
		return ""
	}
	cdir := claudeDir()
	ckey := cdir + "\x00" + session

	sessionModelMu.Lock()
	ent, cached := sessionModelCache[ckey]
	sessionModelMu.Unlock()

	// found anew each time: the transcript can move to another project
	// directory; the cache only spares rereading an unchanged file
	files, _ := filepath.Glob(filepath.Join(cdir, "projects", "*", session+".jsonl"))
	if len(files) == 0 {
		return ""
	}
	path := files[0]
	if cached && ent.path == path {
		if fi, err := os.Stat(path); err == nil && fi.Size() == ent.size && fi.ModTime().Equal(ent.mtime) {
			return ent.model
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, statErr := f.Stat()
	count := map[string]int{}
	best := ""
	bp := scanBufPool.Get().(*[]byte)
	sc := bufio.NewScanner(f)
	sc.Buffer(*bp, 64<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.Contains(line, assistantNeedle) {
			continue
		}
		var ev struct {
			Type    string `json:"type"`
			Message struct {
				Model string `json:"model"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &ev) != nil || ev.Type != "assistant" {
			continue
		}
		m := ev.Message.Model
		if m == "" || strings.HasPrefix(m, "<") { // "<synthetic>" placeholder entries
			continue
		}
		count[m]++
		if count[m] > count[best] {
			best = m
		}
	}
	scanBufPool.Put(bp)
	if statErr == nil {
		sessionModelMu.Lock()
		if len(sessionModelCache) > 256 {
			clear(sessionModelCache)
		}
		sessionModelCache[ckey] = sessionModelEntry{path: path, size: fi.Size(), mtime: fi.ModTime(), model: best}
		sessionModelMu.Unlock()
	}
	return best
}

// claimModel is the best known model for a claim: the transcript's when the
// session has one, otherwise the configured one.
func claimModel(session, configured string) string {
	if m := sessionModel(session); m != "" {
		return m
	}
	return configured
}

func modelLabel(m string) string {
	if m == "" {
		return "default"
	}
	return m
}

// KnownAgents are the agent kinds herdr 0.9.5 can start and detect.
var KnownAgents = map[string]bool{"pi": true, "claude": true, "codex": true, "gemini": true, "cursor": true, "devin": true,
	"agy": true, "cline": true, "omp": true, "mastracode": true, "opencode": true, "copilot": true, "kimi": true, "kiro": true,
	"droid": true, "amp": true, "grok": true, "hermes": true, "kilo": true, "qodercli": true, "qwen": true, "letta": true,
	"maki": true, "muse": true}

// configWarnings flags [roles.*] problems that would otherwise fail late or
// silently: names matching no role, unknown agents, agents sup has no
// settings for (no approval bypass, no model/effort flag).
func (e *Engine) configWarnings() []string {
	var out []string
	for _, k := range []string{"default", "coordinator"} {
		if e.Cfg.Roles[k].MaxAgents != 0 {
			out = append(out, fmt.Sprintf("[roles.%s] max_agents caps nothing: set it under each role ([roles.coder], [roles.reviewer], ...)", k))
		}
	}
	for _, k := range slices.Sorted(maps.Keys(e.Cfg.Roles)) {
		if v := e.Cfg.Roles[k].PickDirection; v != nil && *v && (k == "default" || k == "coordinator" || e.Roles[k] != nil && !e.prFlow(k)) {
			out = append(out, fmt.Sprintf("[roles.%s] pick_direction does nothing: only roles that ship through a PR (designer, writer, coder) pick a direction", k))
		}
	}
	for k := range e.Cfg.Roles {
		if k != "default" && k != "coordinator" {
			if _, ok := e.Roles[k]; !ok {
				out = append(out, fmt.Sprintf("[roles.%s] matches no role (roles: %s)", k, strings.Join(roleNames(e), ", ")))
			}
		}
	}
	seen := map[string]bool{}
	for _, n := range append(roleNames(e), "coordinator") {
		pk := e.pick(n)
		if seen[pk.Agent] {
			continue
		}
		seen[pk.Agent] = true
		kc, ok := e.Cfg.Agents[pk.Agent]
		switch {
		case !KnownAgents[pk.Agent]:
			out = append(out, fmt.Sprintf("agent %q (role %s) is not an agent kind herdr can start", pk.Agent, n))
		case !ok:
			out = append(out, fmt.Sprintf("agent %q (role %s) has no [agents.%s] settings: workers may stop at approval prompts, and model/effort are not passed", pk.Agent, n, pk.Agent))
		default:
			if pk.Model != "" && kc.ModelFlag == "" {
				out = append(out, fmt.Sprintf("agent %q has no model_flag: model %q is ignored", pk.Agent, pk.Model))
			}
			if pk.Effort != "" && kc.EffortFlag == "" {
				out = append(out, fmt.Sprintf("agent %q has no effort_flag: effort %q is ignored", pk.Agent, pk.Effort))
			}
		}
	}
	sort.Strings(out)
	return out
}

func roleNames(e *Engine) []string {
	var n []string
	for k := range e.Roles {
		n = append(n, k)
	}
	sort.Strings(n)
	return n
}
