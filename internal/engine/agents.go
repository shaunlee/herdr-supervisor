package engine

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/coord"
	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
)

func (e *Engine) pick(role string) config.Pick {
	kind := ""
	if r := e.Roles[role]; r != nil {
		kind = r.Kind
	}
	return e.Cfg.Resolve(role, kind)
}

func (e *Engine) agentArgs(pk config.Pick, roleArgs []string) []string {
	kc := e.Cfg.Agents[pk.Agent]
	args := append([]string{}, slices.Concat(kc.Args, roleArgs, pk.Args)...) // never nil: herdr rejects "args":null
	if pk.Model != "" && !(pk.ModelInherited && hasFlag(roleArgs, kc.ModelFlag, "{}")) {
		args = SetFlag(args, kc.ModelFlag, "{}", pk.Model)
	}
	if pk.Effort != "" && !(pk.EffortInherited && hasFlag(roleArgs, kc.EffortFlag, kc.EffortValue)) {
		args = SetFlag(args, kc.EffortFlag, kc.EffortValue, pk.Effort)
	}
	return args
}

func SetFlag(args []string, flag, format, value string) []string {
	return config.SetFlag(args, flag, format, value)
}

func hasFlag(args []string, flag, format string) bool {
	if flag == "" {
		return false
	}
	f := cmp.Or(format, "{}")
	return flagValue(args, flag, f[:strings.Index(f+"{}", "{}")]) != ""
}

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

func (e *Engine) launchModel(kind string, args []string) string {
	if v := flagValue(args, cmp.Or(e.Cfg.Agents[kind].ModelFlag, "--model"), ""); v != "" {
		return v
	}
	if kind != "claude" {
		return ""
	}
	if m := os.Getenv("ANTHROPIC_MODEL"); m != "" {
		return m
	}
	for _, f := range []string{
		filepath.Join(e.Cfg.Root, ".claude", "settings.local.json"),
		filepath.Join(e.Cfg.Root, ".claude", "settings.json"),
		filepath.Join(claudeDir(), "settings.json"),
	} {
		var s struct {
			Model string `json:"model"`
		}
		if b, err := os.ReadFile(f); err == nil && json.Unmarshal(b, &s) == nil && s.Model != "" {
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

func sessionModel(session string) string {
	if session == "" || strings.ContainsAny(session, `/\*?[`) {
		return ""
	}
	cdir := claudeDir()
	ckey := cdir + "\x00" + session
	sessionModelMu.Lock()
	ent, cached := sessionModelCache[ckey]
	sessionModelMu.Unlock()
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
	count, best := map[string]int{}, ""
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
		if m := ev.Message.Model; m != "" && !strings.HasPrefix(m, "<") {
			if count[m]++; count[m] > count[best] {
				best = m
			}
		}
	}
	scanBufPool.Put(bp)
	if statErr == nil {
		sessionModelMu.Lock()
		if len(sessionModelCache) > 256 {
			clear(sessionModelCache)
		}
		sessionModelCache[ckey] = sessionModelEntry{path, fi.Size(), fi.ModTime(), best}
		sessionModelMu.Unlock()
	}
	return best
}

func claimModel(session, configured string) string { return cmp.Or(sessionModel(session), configured) }
func modelLabel(m string) string                   { return cmp.Or(m, "default") }

var KnownAgents = map[string]bool{"pi": true, "claude": true, "codex": true, "gemini": true, "cursor": true, "devin": true,
	"agy": true, "cline": true, "omp": true, "mastracode": true, "opencode": true, "copilot": true, "kimi": true, "kiro": true,
	"droid": true, "amp": true, "grok": true, "hermes": true, "kilo": true, "qodercli": true, "qwen": true, "letta": true,
	"maki": true, "muse": true}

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

func roleNames(e *Engine) []string { return slices.Sorted(maps.Keys(e.Roles)) }

func (e *Engine) reattachCoordinator(ctx context.Context, c string, byPane map[string]herdr.Agent) (herdr.Agent, bool) {
	rec := e.St.Coord
	ha, ok := byPane[rec.Pane]
	if rec.Name != c || rec.Pane == "" || rec.Terminal == "" || !ok || ha.Name != "" || ha.TerminalID != rec.Terminal {
		return herdr.Agent{}, false
	}
	for _, a := range e.St.Agents {
		if a.PaneID == rec.Pane {
			return herdr.Agent{}, false
		}
	}
	if err := e.Herdr.AgentRename(ctx, rec.Pane, c); err != nil {
		e.logf("re-attach coordinator in %s: %v", rec.Pane, err)
		return herdr.Agent{}, false
	}
	e.logf("coordinator %s re-attached: its %s was restarted in pane %s", c, ha.Agent, rec.Pane)
	ha.Name = c
	return ha, true
}

func (e *Engine) noteCoordinator(ha herdr.Agent) {
	rec := &e.St.Coord
	rec.Pane, rec.Kind = ha.PaneID, ha.Agent
	if ha.TerminalID != "" {
		rec.Terminal = ha.TerminalID
	}
	if ha.AgentSession != nil && ha.AgentSession.Value != "" {
		rec.Session = ha.AgentSession.Value
	}
}

var (
	restartIdleWait = 10 * time.Minute
	restartExitWait = time.Minute
	upgradeWait     = 15 * time.Minute
	restartPoll     = 2 * time.Second
)

func (e *Engine) RestartCoordinator(upgrade bool) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rec := e.St.Coord
	kc := e.Cfg.Agents[rec.Kind]
	switch {
	case e.coordRestart != "":
		return "", fmt.Errorf("a coordinator restart is already running (%s)", e.coordRestart)
	case e.draining:
		return "", fmt.Errorf("the daemon is restarting; try again in a moment")
	case e.cannotRestart(rec) != "":
		return "", errors.New(e.cannotRestart(rec))
	case upgrade && kc.UpgradeCmd == "":
		return "", fmt.Errorf("no upgrade_cmd for %s ([agents.%s] upgrade_cmd)", rec.Kind, rec.Kind)
	}
	cmd, what := "", "restart"
	if upgrade {
		cmd, what = kc.UpgradeCmd, "restart with `"+kc.UpgradeCmd+"`"
	}
	unlock, err := e.lockCoord()
	if err != nil {
		return "", err
	}
	e.startCoordRestart(coordRestart{rec: rec, upgrade: cmd, unlock: unlock})
	return fmt.Sprintf("coordinator %s: %s scheduled. It waits until %s is idle; messages are held meanwhile (`sup status` shows the step).", rec.Name, what, rec.Name), nil
}

func (e *Engine) cannotRestart(rec state.CoordRecord) string {
	switch {
	case !rec.Launched || rec.Name == "" || rec.Pane == "" || rec.Terminal == "":
		return fmt.Sprintf("coordinator %q was not started by `sup start` (or its pane is unknown), so sup cannot start it again. "+
			"Quit it, upgrade, and start it again in the same pane: the supervisor re-attaches it", rec.Name)
	case e.Cfg.Agents[rec.Kind].ExitCommand == "":
		return fmt.Sprintf("no exit_command for %s ([agents.%s] exit_command); restart it by hand", rec.Kind, rec.Kind)
	}
	return ""
}

type coordRestart struct {
	rec        state.CoordRecord
	kind       config.AgentKind
	upgrade    string // command to run in between
	afterHerdr bool   // herdr restarted it; nobody asked for this
	unlock     func()
}

// startCoordRestart: call with e.mu held.
func (e *Engine) startCoordRestart(r coordRestart) {
	if e.draining {
		r.unlock()
		return
	}
	r.kind = e.Cfg.Agents[r.rec.Kind]
	e.coordRestart = "waiting for the coordinator to be idle"
	if r.afterHerdr {
		e.logf("coordinator %s was restarted by herdr: starting it again with its role", r.rec.Name)
	}
	e.wg.Add(1)
	go e.runCoordRestart(r)
}

func (e *Engine) setRestartStep(s string) {
	e.mu.Lock()
	e.coordRestart = s
	e.mu.Unlock()
	e.logf("coordinator restart: %s", s)
}

func (e *Engine) runCoordRestart(r coordRestart) {
	defer e.wg.Done()
	defer r.unlock()
	rec, cmd := r.rec, r.upgrade
	ctx, cancel := context.WithTimeout(context.Background(), restartIdleWait+restartExitWait+upgradeWait+10*time.Minute)
	defer cancel()
	stop := func(step string, err error, running bool) {
		tail := " The coordinator is NOT running: start it with `sup start` (it resumes in the same pane)."
		if running {
			tail = " The coordinator keeps running as it was."
			if r.afterHerdr {
				tail = " herdr restarted it without its role and permissions, and it keeps running like that: run `sup coordinator restart`."
			}
		}
		text := fmt.Sprintf("Coordinator restart stopped while %s: %v.%s", step, err, tail)
		e.mu.Lock()
		e.coordRestart = ""
		if r.afterHerdr { // not tried again by itself
			rec.Shell = ""
			e.St.Coord = rec
		}
		e.logf("%s", text)
		e.msg(state.MsgFailed, "supervisor", "", text, false)
		e.save()
		e.mu.Unlock()
		_ = e.notify(ctx, "["+e.Cfg.Team+"] coordinator restart failed", text)
		e.Kick()
	}

	if !e.quitCoordinator(ctx, r, stop) {
		return
	}

	samePane := func() error {
		p, err := e.Herdr.PaneGet(ctx, rec.Pane)
		if err != nil {
			return fmt.Errorf("pane %s: %v", rec.Pane, err)
		}
		if p.TerminalID != rec.Terminal {
			return fmt.Errorf("pane %s now holds another terminal (%s, recorded %s)", rec.Pane, p.TerminalID, rec.Terminal)
		}
		return nil
	}

	upgraded, upgradeFailed := "", false
	if cmd != "" {
		if err := samePane(); err != nil {
			stop("checking the coordinator's pane", err, false)
			return
		}
		e.setRestartStep("running `" + cmd + "`")
		nonce := state.NewID()[:8]
		done := regexp.MustCompile(`SUP-UPGRADE-` + nonce + `-(\d+)-DONE`)
		if err := e.Herdr.PaneRun(ctx, rec.Pane, fmt.Sprintf("cd %s && %s; echo SUP-UPGRADE-%s-$?-DONE", shellQuote(e.Cfg.Root), cmd, nonce)); err != nil {
			stop("starting the upgrade", err, false)
			return
		}
		code := -1
		if !waitUntil(ctx, upgradeWait, func() bool {
			out, _ := e.Herdr.PaneRead(ctx, rec.Pane, 400)
			if m := done.FindStringSubmatch(out); m != nil {
				code, _ = strconv.Atoi(m[1])
				return true
			}
			return false
		}) {
			stop("running `"+cmd+"`", fmt.Errorf("it did not finish within %s; it may still run in pane %s", upgradeWait, rec.Pane), false)
			return
		}
		upgraded = fmt.Sprintf(" after `%s` (exit %d)", cmd, code)
		if code != 0 {
			upgraded += ": the upgrade FAILED, the old version runs"
			upgradeFailed = true
		}
	}

	e.setRestartStep("starting the coordinator")
	if err := samePane(); err != nil {
		stop("checking the coordinator's pane", err, false)
		return
	}
	plan, err := e.coordPlan(ctx, rec)
	if err != nil {
		stop("preparing the coordinator", err, false)
		return
	}
	res, err := coord.Launch(ctx, e.Herdr, plan)
	if err != nil {
		stop("starting the coordinator", err, false)
		return
	}
	if res.Warn != "" {
		e.logf("coordinator restart: %s", res.Warn)
	}
	text := "You were restarted by `sup coordinator restart`" + upgraded + ". "
	if r.afterHerdr {
		text = "herdr was restarted, and you came back without your role and permissions, so the supervisor started you again. "
	}
	if res.Resumed {
		text += "Your conversation was resumed; carry on."
	} else {
		text += "This is a NEW session: the previous conversation could not be resumed (" + res.Note + "). Run `sup status` and `sup inbox` to catch up."
	}
	e.mu.Lock()
	e.St.Coord, e.coordRestart, e.coordStatus, e.coordSeen = res.Rec, "", "", false
	e.logf("coordinator restarted%s (resumed %v %s)", upgraded, res.Resumed, res.Note)
	e.msgNow("supervisor", "", text)
	e.save()
	e.mu.Unlock()
	if !res.Resumed || upgradeFailed {
		_ = e.notify(ctx, "["+e.Cfg.Team+"] coordinator restarted", text)
	}
	e.Kick()
}

// quitCoordinator waits until the coordinator is idle and ends it. When it cannot,
// it says so through stop and returns false.
func (e *Engine) quitCoordinator(ctx context.Context, r coordRestart, stop func(step string, err error, running bool)) bool {
	rec, exit := r.rec, r.kind.ExitCommand
	var moved, refused error
	if !waitUntil(ctx, restartIdleWait, func() bool {
		var idle bool
		if idle, moved = e.coordIdleAsRecorded(ctx, r); !idle {
			return moved != nil
		}
		if !e.coordQuietNow(ctx, rec.Pane) {
			return false
		}
		// Waiting for the lock and reading the screen took time. Nothing may come
		// between this look and the exit command.
		if idle, moved = e.coordIdleAsRecorded(ctx, r); !idle {
			return moved != nil
		}
		refused = e.Herdr.AgentPrompt(ctx, rec.Name, exit)
		return true
	}) {
		stop("waiting for the coordinator to be idle", fmt.Errorf("it stayed busy (or someone was typing to it) for %s", restartIdleWait), true)
		return false
	}
	if moved != nil {
		stop("checking the coordinator's terminal", moved, true)
		return false
	}
	if refused != nil {
		stop("asking the coordinator to quit", refused, true)
		return false
	}
	e.setRestartStep("waiting for the coordinator to quit")
	if !waitUntil(ctx, restartExitWait, func() bool {
		_, err1 := e.Herdr.AgentGet(ctx, rec.Name)
		_, err2 := e.Herdr.AgentGet(ctx, rec.Pane)
		return herdr.IsCode(err1, "agent_not_found") && herdr.IsCode(err2, "agent_not_found")
	}) {
		stop("waiting for the coordinator to quit", fmt.Errorf("it still runs %s after `%s`", restartExitWait, exit), true)
		return false
	}
	return true
}

// coordIdleAsRecorded also says when it is not the coordinator to restart any more.
func (e *Engine) coordIdleAsRecorded(ctx context.Context, r coordRestart) (idle bool, moved error) {
	rec := r.rec
	ag, err := e.Herdr.AgentGet(ctx, rec.Name)
	if err != nil {
		return false, nil
	}
	tid := ag.TerminalID
	if tid == "" && ag.PaneID == rec.Pane {
		p, err := e.Herdr.PaneGet(ctx, rec.Pane)
		if err != nil {
			return false, nil
		}
		tid = p.TerminalID
	}
	if ag.PaneID != rec.Pane || tid != rec.Terminal {
		return false, fmt.Errorf("%s now runs in pane %s, terminal %s (recorded: pane %s, terminal %s)", rec.Name, ag.PaneID, cmp.Or(tid, "unknown"), rec.Pane, rec.Terminal)
	}
	// Nobody asked for this one: a conversation the human changed to meanwhile is not ended.
	if r.afterHerdr && (ag.Agent != rec.Kind || !sameSession(rec.Session, ag)) {
		return false, errors.New("it is not in the session it had any more")
	}
	return ag.Status == "idle" || ag.Status == "done", nil
}

func (e *Engine) coordQuietNow(ctx context.Context, pane string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.coordPane = pane
	return e.coordQuiet(ctx, e.Now()) == ""
}

func (e *Engine) coordPlan(ctx context.Context, rec state.CoordRecord) (coord.Plan, error) {
	guide, err := coord.Guide(e.Cfg.Root, e.SupBin)
	if err != nil {
		return coord.Plan{}, err
	}
	pk, model, effort := e.pick("coordinator"), "", ""
	if pk.Agent == rec.Kind {
		model, effort = pk.Model, pk.Effort
	}
	return coord.Plan{Root: e.Cfg.Root, Workspace: e.teamWorkspace(ctx, rec.Name), Name: rec.Name, Kind: rec.Kind, Model: model, Effort: effort,
		Cfg: e.Cfg, Guide: guide, Allow: coord.Allowed(rec.Kind, filepath.Base(e.SupBin), e.Tracker.IssueCmd(), e.Tracker.PRCmd()),
		Pane: rec.Pane, Terminal: rec.Terminal, Resume: rec.Session, Log: e.logf}, nil
}

func waitUntil(ctx context.Context, d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(restartPoll):
		}
	}
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

const (
	markRemoved = "[removed]"
	markLeft    = "[left:"
	checkOwner  = "Before you stop a recorded PID, run `ps -p <pid> -o pid=,lstart=,command=` and compare with the record: " +
		"if it differs, that process is gone and the PID is someone else's now, so mark the line `" + markRemoved + "` and stop nothing. " +
		"A line is written before its resource is created, so it may name something that never came to exist: mark that `" + markRemoved + "` too. " +
		"A recorded name alone does not prove whose it is: remove a container, network or volume only when it carries the label `sup.agent=<the agent the record belongs to>`, belongs to a compose project named after that agent, or has the ID recorded for it, " +
		"and anything else only when its name holds that agent's name. Otherwise, and for a process recorded without its `ps` line, leave it and mark the line `" + markLeft + " not certainly ours]`. "
)

var (
	listMark = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])?\s*`)
	endsWork = map[string]bool{EvCleaned: true, EvDone: true, EvMerged: true, EvOptions: true}
)

func (e *Engine) resourceRecord(agent string) string {
	return filepath.Join(e.Cfg.RunDir(), agent+"-resources.md")
}
func (e *Engine) shotsDir(agent string) string { return filepath.Join(e.Cfg.RunDir(), agent+"-shots") }

func itemAgents(it *state.Item) []string {
	return slices.Compact(slices.Sorted(slices.Values(slices.Concat(it.WorkerNames, it.ReviewerNames))))
}

var readRecord = os.ReadFile // replaced in tests

func recordLines(path string) (open, left []string, err error) {
	b, err := readRecord(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	for _, l := range strings.Split(string(b), "\n") {
		bare := strings.TrimSpace(listMark.ReplaceAllString(l, ""))
		switch {
		case bare == "" || strings.HasPrefix(bare, "#") || strings.HasPrefix(bare, markRemoved):
		case strings.HasPrefix(bare, markLeft):
			left = append(left, bare)
		default:
			open = append(open, bare)
		}
	}
	return open, left, nil
}

func (e *Engine) resourceRecords(names []string, self string) []string {
	var found []string
	for _, n := range slices.Compact(slices.Sorted(slices.Values(names))) {
		if n != self && e.St.Agents[n] == nil {
			if _, err := os.Stat(e.resourceRecord(n)); err == nil {
				found = append(found, e.resourceRecord(n))
			}
		}
	}
	return found
}

func (e *Engine) resourceRecordsText(it *state.Item) string {
	const keep = "Screenshots under .supervisor/run/*-shots/ stay. "
	if found := e.resourceRecords(itemAgents(it), ""); len(found) > 0 {
		return "What the earlier agents created is recorded in " + strings.Join(found, ", ") + ": remove what is listed there and not marked, " +
			"by the PID or name it gives, and start each line you handled with `" + markRemoved + "` (or `" + markLeft + " <why>]` when you cannot remove it). " +
			checkOwner + "Don't stop or delete anything those records don't list, and never by a pattern or a port; name what you found unlisted in your report. " + keep
	}
	return "There is no record of what the earlier agents created. Remove only what is certainly this work's (named after its agent or branch, or inside its worktree), " +
		"never by a pattern or a port (other agents run on this machine), and name everything you were unsure of in your report instead of removing it. " + keep
}

func (e *Engine) earlierRecordsNote(found []string) string {
	if len(found) == 0 {
		return ""
	}
	return " Earlier workers on this item recorded what they created in " + strings.Join(found, ", ") +
		": what is not marked there is yours to clean up too, by the PID or name it gives (start each line you handled with `" + markRemoved + "`). " + checkOwner
}

func (e *Engine) unhandledRecord(agent string, it *state.Item, event string) error {
	if !endsWork[event] {
		return nil
	}
	predecessors := it.WorkerNames
	switch event {
	case EvMerged:
		predecessors = it.ReviewerNames
	case EvCleaned:
		predecessors = itemAgents(it)
	}
	for _, path := range append([]string{e.resourceRecord(agent)}, e.resourceRecords(predecessors, agent)...) {
		open, _, err := recordLines(path)
		if err != nil {
			return fmt.Errorf("the resource record cannot be read: %w. Make it readable, or `sup ask`; then report `%s` again", err, event)
		}
		if len(open) > 0 {
			return fmt.Errorf("%d line(s) of %s are not marked handled, e.g. %q. Remove each by the PID or name it gives and start its line with `%s`, "+
				"or with `%s <why>]` when you cannot remove it (the human is told). Then report `%s` again",
				len(open), path, oneLine(open[0], 80), markRemoved, markLeft, event)
		}
	}
	return nil
}

func (e *Engine) openRecords(it *state.Item) []string {
	var open []string
	for _, n := range itemAgents(it) {
		if lines, _, _ := recordLines(e.resourceRecord(n)); len(lines) > 0 {
			open = append(open, e.resourceRecord(n))
		}
	}
	return open
}

func (e *Engine) sweepLeftovers(ctx context.Context, it *state.Item) bool {
	if it.LeftoverSweep || it.Held || it.Foreign != nil || e.St.OwnerWait[it.ID] {
		return false
	}
	open := e.openRecords(it)
	if len(open) == 0 {
		return false
	}
	if rv := e.St.Agents[it.Reviewer]; rv != nil {
		e.release(ctx, rv, "item over; its leftovers are swept")
	}
	it.Reviewer, it.LeftoverSweep, it.WorkerParked, it.Phase, it.Updated = "", true, false, state.PhaseCleanup, e.Now()
	e.logf("%s: agents left resources not marked removed (%s): one agent removes them before it is done", it.ID, strings.Join(open, ", "))
	e.Kick()
	return true
}

func (e *Engine) sweepText(it *state.Item, ref string) string {
	why := fmt.Sprintf("The work on %s is over, but agents that worked on it exited without removing what they created. ", cmp.Or(ref, e.itemLabel(it)))
	if it.SweepOf != "" {
		why = fmt.Sprintf("Agents of ours that worked on %s were stopped before they removed what they created. "+
			"Others may be working on it now: leave its issue, PR and branch alone. ", it.SweepOf)
	}
	return why + fmt.Sprintf("Your only job is to remove that. Do not change the code. Your worktree is a detached checkout for this; leave it clean. %s"+
		"Then run `sup report cleaned -m \"<what you removed, and what you could not>\"`.", e.resourceRecordsText(it))
}

func (e *Engine) settleRecords(it *state.Item) {
	var notes []string
	for _, n := range itemAgents(it) {
		path := e.resourceRecord(n)
		if fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		open, left, err := recordLines(path)
		if err != nil {
			notes = append(notes, fmt.Sprintf("%s (cannot be read: %v)", path, err))
			continue
		}
		if len(open)+len(left) == 0 {
			if err := os.Remove(path); err != nil {
				e.logf("resource record %s: %v", path, err)
			}
			continue
		}
		notes = append(notes, fmt.Sprintf("%s (%d not removed, %d left on purpose)", path, len(open), len(left)))
	}
	if len(notes) > 0 {
		e.msg(state.MsgFYI, "supervisor", it.ID, fmt.Sprintf("%s is done, but its agents recorded resources that are still there: %s. "+
			"No agent comes back for them: tell the human, who removes them by the PID or name given "+
			"(check a PID with `ps -p <pid> -o pid=,lstart=,command=` first: it may belong to another process now).",
			e.itemLabel(it), strings.Join(notes, ", ")), false)
	}
}

func imageHome(it *state.Item) (issues []string, prs []int) {
	if it.Kind == state.KindIssue {
		issues = append(issues, it.Key)
	}
	for _, m := range issueRefRe.FindAllStringSubmatch(it.Summary, -1) {
		issues = append(issues, m[1])
	}
	if it.PR > 0 {
		prs = append(prs, it.PR)
	}
	return slices.Compact(slices.Sorted(slices.Values(issues))), prs
}

func (e *Engine) settleShots(ctx context.Context, it state.Item) (deleted, kept int) {
	at, ok := e.Tracker.(tracker.Attacher)
	if !ok {
		return 0, 0
	}
	var dirs []string
	for _, n := range itemAgents(&it) {
		if fi, err := os.Lstat(e.shotsDir(n)); err == nil && fi.IsDir() {
			dirs = append(dirs, e.shotsDir(n))
		}
	}
	if len(dirs) == 0 {
		return 0, 0
	}
	hosted := map[string]bool{}
	issues, prs := imageHome(&it)
	add := func(kind, key string) bool {
		as, err := at.Attachments(ctx, kind, key)
		if err != nil {
			e.logf("%s screenshots kept: %s %s attachments: %v", it.ID, kind, key, err)
			return false
		}
		for _, a := range as {
			hosted[a.Name+"\x00"+strconv.FormatInt(a.Size, 10)] = true
		}
		return true
	}
	for _, k := range issues {
		if !add("issue", k) {
			return 0, 0
		}
	}
	for _, n := range prs {
		if !add("pr", strconv.Itoa(n)) {
			return 0, 0
		}
	}
	for _, d := range dirs {
		deleted, kept = deleteHosted(d, hosted, deleted, kept)
		removeEmptyDirs(d)
	}
	e.logf("%s screenshots: %d deleted (the tracker holds them), %d kept", it.ID, deleted, kept)
	return deleted, kept
}

func deleteHosted(dir string, hosted map[string]bool, deleted, kept int) (int, int) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return deleted, kept
	}
	for _, en := range ents {
		p := filepath.Join(dir, en.Name())
		fi, err := os.Lstat(p)
		switch {
		case err != nil || !fi.Mode().IsRegular() && !fi.IsDir():
			kept++
		case fi.IsDir():
			deleted, kept = deleteHosted(p, hosted, deleted, kept)
		case hosted[en.Name()+"\x00"+strconv.FormatInt(fi.Size(), 10)] && os.Remove(p) == nil:
			deleted++
		default:
			kept++
		}
	}
	return deleted, kept
}

func removeEmptyDirs(dir string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return // what cannot be read is not known to be empty
	}
	for _, en := range ents {
		if p := filepath.Join(dir, en.Name()); func() bool { fi, err := os.Lstat(p); return err == nil && fi.IsDir() }() {
			removeEmptyDirs(p)
		}
	}
	_ = os.Remove(dir)
}
