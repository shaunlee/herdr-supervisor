// sup — supervisor for herdr agent teams.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/shaunlee/herdr-supervisor/internal/capacity"
	"github.com/shaunlee/herdr-supervisor/internal/config"
	"github.com/shaunlee/herdr-supervisor/internal/coord"
	"github.com/shaunlee/herdr-supervisor/internal/daemon"
	"github.com/shaunlee/herdr-supervisor/internal/engine"
	"github.com/shaunlee/herdr-supervisor/internal/herdr"
	"github.com/shaunlee/herdr-supervisor/internal/ipc"
	"github.com/shaunlee/herdr-supervisor/internal/proc"
	"github.com/shaunlee/herdr-supervisor/internal/registry"
	"github.com/shaunlee/herdr-supervisor/internal/roles"
	"github.com/shaunlee/herdr-supervisor/internal/state"
	"github.com/shaunlee/herdr-supervisor/internal/tracker"
	"github.com/shaunlee/herdr-supervisor/internal/upgrade"
)

var buildTag string

const usage = `sup — supervisor for herdr agent teams

Setup (run inside herdr, in the repository):
  sup init [--tracker auto|github|gitea|gitlab|jira|none]   write .supervisor/config.toml (--print-defaults: show all defaults)
  sup start            start the coordinator agent (own tab) + the daemon (supervisor tab)
  sup up               make the CURRENT pane's agent the coordinator, start the daemon, print the guide
  sup coordinator restart [--upgrade]
                       quit the coordinator when it is idle, optionally run [agents.<kind>] upgrade_cmd in
                       its pane, start it again there and resume its conversation (sup start coordinators)
  sup init --global    write the machine-wide ~/.config/sup/config.toml (total cap, repo priorities, limits)
  sup ls [--json]      list every team (repo) on this machine with agents, waits, decisions
  sup daemon           run the daemon in the foreground
  sup down             stop the daemon (workers keep running)
  sup guide            print the coordinator guide
  sup doctor           check tracker CLI output, herdr, capacity, PATH
  sup version          print the build fingerprint of this sup binary
  sup upgrade          make every running daemon re-exec on the current binary (auto by default)
  sup reload           re-exec this repo's daemon (reload config + role files)
  sup roles [export]   list roles / copy built-in role files to .supervisor/roles/ for editing

Coordinator:
  sup status [--json]           sup inbox [--json]
  sup answer <msg-id> "text"    sup tell <agent> "text"      sup keys <agent> <key>...
  sup read <agent> [--lines N]  sup ack <msg-id>             sup escalate <msg-id|item> "why"
  sup spawn <role> [--issue N | --pr N] [-m "task"] [--keep]
  sup spawn qa --milestone <title> | --all   acceptance of a milestone / of every issue (also starts by itself when they are done)
  sup assign <issue> <role>     sup hold <item> ["why"]      sup unhold <item>
  sup pick <item> "the human's choice" [--again]  pass on the design direction a human picked from the options
                                (--again: the human wants new options, or changes to the PR, instead); never pick yourself
  sup lessons                   the lessons agents get, and proposals waiting for the human
  sup lessons keep <n>... [-m "the human's wording"] | reject <n>... | remove <L-id>...
                                pass on the human's answer about proposals / a lesson they no longer want; never decide yourself
  sup release <agent>           sup pause | sup resume       sup kick
  sup close <task> ["why"]      end a task as it is, once no agent works on it (issues and PRs: close them on the tracker)
  sup offline | sup online [--force]  the machine leaves / rejoins the network (all teams; --repo DIR for one):
                                stops tracker, claims, sync, dispatch and nudges; online re-checks ownership, then lets agents continue
  sup takeover <item> ["reason"]  claim an item held by another sup instance/person (supersedes their claim)
  sup tests <item> full|incremental|auto ["why"]  test scope; full/incremental override the labels, auto follows them (default incremental; full-test labels set full)

Workers (identity from $SUP_AGENT):
  sup report pr --pr N [-m "text" | -F file]
  sup report <pushed|findings|merged|cleaned|done|options|progress|failed> [--pr N] [-m "text" | -F file]
  sup ask "question" | sup ask -F file
  (-F - reads stdin; use -F for multi-line text or text with backticks/$/quotes)
`

type args struct {
	pos   []string
	flags map[string]string
	bools map[string]bool
}

var (
	valueFlags = map[string]string{"--pr": "pr", "-m": "m", "--message": "m", "--issue": "issue", "--lines": "lines",
		"--repo": "repo", "--milestone": "milestone", "-F": "file", "--file": "file", "--tracker": "tracker", "--as": "as", "--kind": "kind"}
	boolFlags = map[string]string{"--json": "json", "--keep": "keep", "--force": "force", "-h": "help", "--help": "help",
		"--print-defaults": "print-defaults", "--global": "global", "--check": "check", "--upgrade": "upgrade", "--all": "all", "--again": "again"}
)

func parse(in []string) args {
	a := args{flags: map[string]string{}, bools: map[string]bool{}}
	for i := 0; i < len(in); i++ {
		s := in[i]
		if k, ok := valueFlags[s]; ok && i+1 < len(in) {
			a.flags[k], i = in[i+1], i+1
		} else if pre, val, ok := strings.Cut(s, "="); ok && valueFlags[pre] != "" {
			a.flags[valueFlags[pre]] = val
		} else if k, ok := boolFlags[s]; ok {
			a.bools[k] = true
		} else {
			a.pos = append(a.pos, s)
		}
	}
	return a
}

func die(format string, v ...any) { fmt.Fprintf(os.Stderr, "sup: "+format+"\n", v...); os.Exit(1) }
func check(err error) {
	if err != nil {
		die("%v", err)
	}
}
func must[T any](v T, err error) T { check(err); return v }

func repoRoot(a args) string {
	dir := cmp.Or(a.flags["repo"], os.Getenv("SUP_REPO"))
	if dir == "" {
		dir, _ = os.Getwd()
	}
	return must(config.RepoRoot(dir))
}

func socket(a args) string {
	if s := os.Getenv("SUP_SOCKET"); s != "" && a.flags["repo"] == "" {
		return s
	}
	return config.SocketPath(repoRoot(a))
}

func call(a args, req ipc.Request) ipc.Response {
	req.Caller, req.Token = os.Getenv("SUP_AGENT"), os.Getenv("SUP_TOKEN")
	return must(ipc.Call(socket(a), req, 5*time.Minute))
}

func printText(a args, req ipc.Request) {
	if r := call(a, req); r.Text != "" {
		fmt.Println(r.Text)
	}
}

func textArg(a args, from int) string {
	if f := a.flags["file"]; f != "" {
		var b []byte
		var err error
		if f == "-" {
			b, err = io.ReadAll(os.Stdin)
		} else {
			b, err = os.ReadFile(f)
		}
		if err != nil {
			die("read %s: %v", f, err)
		}
		return strings.TrimRight(string(b), "\n")
	}
	if m := a.flags["m"]; m != "" {
		return m
	}
	return joinRest(a.pos, from)
}

func joinRest(p []string, from int) string {
	if len(p) <= from {
		return ""
	}
	return strings.Join(p[from:], " ")
}

func need(a args, n int, msg string) {
	if len(a.pos) < n {
		die("usage: %s", msg)
	}
}

func atoiFlag(s string) int { n, _ := strconv.Atoi(strings.TrimPrefix(s, "#")); return n }

func parseMsgID(s string) int {
	id, err := strconv.Atoi(strings.TrimPrefix(s, "#"))
	if err != nil {
		die("bad message id %q", s)
	}
	return id
}

func table(hdr string, fn func(*tabwriter.Writer)) {
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, hdr)
	fn(w)
	w.Flush()
}

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(2)
	}
	cmd, a := os.Args[1], parse(os.Args[2:])
	self := cmp.Or(a.flags["as"], os.Getenv("SUP_AGENT"))
	switch cmd {
	case "help", "-h", "--help":
		fmt.Print(usage)
	case "init":
		if a.bools["global"] {
			if must(config.WriteGlobalTemplate()) {
				fmt.Println("wrote", config.GlobalPath())
			} else {
				fmt.Println("config exists:", config.GlobalPath())
			}
			fmt.Println("restart running daemons (sup down + sup up/start) to apply changes")
			return
		}
		cmdInit(a)
	case "ls":
		cmdLs(a)
	case "offline", "online":
		cmdNetwork(a, cmd)
	case "daemon":
		if a.bools["check"] {
			check(daemon.Check(repoRoot(a)))
			fmt.Println("ok")
			return
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		check(daemon.Run(ctx, repoRoot(a)))
	case "start":
		cmdStart(a)
	case "up":
		cmdUp(a)
	case "coordinator":
		if len(a.pos) < 1 || a.pos[0] != "restart" {
			die("usage: sup coordinator restart [--upgrade]")
		}
		key := ""
		if a.bools["upgrade"] {
			key = "upgrade"
		}
		printText(a, ipc.Request{Cmd: "coordinator-restart", Key: key})
	case "down":
		printText(a, ipc.Request{Cmd: "shutdown"})
	case "version":
		p := upgrade.SelfPath()
		fmt.Printf("sup %s %s%s\n", upgrade.Label(upgrade.StampOf(p), upgrade.Version(p)), p, buildTag)
		if os.Getenv("SUP_PRINT_CAPS") == "1" {
			fmt.Println("caps " + strings.Join(upgrade.Caps, " "))
		}
	case "upgrade", "reload":
		cmdUpgrade(a, cmd)
	case "doctor":
		cmdDoctor(a)
	case "guide":
		fmt.Println(guide(repoRoot(a)))
	case "roles":
		if len(a.pos) > 0 && a.pos[0] == "export" {
			for _, f := range must(roles.Export(filepath.Join(repoRoot(a), config.Dir, "roles"), a.bools["force"])) {
				fmt.Println("wrote", f)
			}
			return
		}
		printText(a, ipc.Request{Cmd: "roles"})
	case "status":
		cmdStatus(a)
	case "inbox":
		cmdInbox(a)
	case "report":
		need(a, 1, "sup report <event> -m \"text\" (pr needs --pr N)")
		if self == "" {
			die("SUP_AGENT is not set; only supervisor-spawned workers can report")
		}
		printText(a, ipc.Request{Cmd: "report", Agent: self, Event: a.pos[0], PR: atoiFlag(a.flags["pr"]), Text: textArg(a, 1)})
	case "ask":
		if a.flags["file"] == "" {
			need(a, 1, "sup ask \"question\" | sup ask -F file")
		}
		if self == "" {
			die("SUP_AGENT is not set; only supervisor-spawned workers can ask")
		}
		printText(a, ipc.Request{Cmd: "ask", Agent: self, Text: textArg(a, 0)})
	case "answer":
		need(a, 1, "sup answer <msg-id> \"text\" | -F file")
		printText(a, ipc.Request{Cmd: "answer", ID: parseMsgID(a.pos[0]), Text: textArg(a, 1)})
	case "ack":
		need(a, 1, "sup ack <msg-id>...")
		for _, p := range a.pos {
			printText(a, ipc.Request{Cmd: "ack", ID: parseMsgID(p)})
		}
	case "tell":
		need(a, 1, "sup tell <agent> \"text\" | -F file")
		printText(a, ipc.Request{Cmd: "tell", Agent: a.pos[0], Text: textArg(a, 1)})
	case "keys":
		need(a, 2, "sup keys <agent> <key>...")
		printText(a, ipc.Request{Cmd: "keys", Agent: a.pos[0], Keys: a.pos[1:]})
	case "read":
		need(a, 1, "sup read <agent> [--lines N]")
		printText(a, ipc.Request{Cmd: "read", Agent: a.pos[0], Lines: atoiFlag(a.flags["lines"])})
	case "spawn":
		need(a, 1, "sup spawn <role> [--issue N | --pr N | --milestone <title> | --all] [-m \"task\"] [--keep]")
		qa := ""
		switch {
		case a.flags["milestone"] != "" && a.bools["all"]:
			die("--milestone and --all exclude each other")
		case a.flags["milestone"] != "":
			qa = "milestone:" + a.flags["milestone"]
		case a.bools["all"]:
			qa = "all"
		}
		printText(a, ipc.Request{Cmd: "spawn", Role: a.pos[0], Issue: strings.TrimPrefix(a.flags["issue"], "#"), PR: atoiFlag(a.flags["pr"]), Text: textArg(a, 1), Keep: a.bools["keep"], Key: qa})
	case "assign":
		need(a, 2, "sup assign <issue> <role>")
		printText(a, ipc.Request{Cmd: "assign", Key: a.pos[0], Role: a.pos[1]})
	case "tests":
		need(a, 2, "sup tests <item> full|incremental|auto [why]")
		printText(a, ipc.Request{Cmd: "tests", Key: a.pos[0], Role: a.pos[1], Text: joinRest(a.pos, 2)})
	case "hold":
		need(a, 1, "sup hold <item> [why]")
		printText(a, ipc.Request{Cmd: "hold", Key: a.pos[0], Text: joinRest(a.pos, 1)})
	case "unhold":
		need(a, 1, "sup unhold <item>")
		printText(a, ipc.Request{Cmd: "unhold", Key: a.pos[0]})
	case "pick":
		need(a, 1, "sup pick <item> \"the human's choice\" [--again] | -F file")
		printText(a, ipc.Request{Cmd: "pick", Key: a.pos[0], Text: textArg(a, 1), Again: a.bools["again"]})
	case "lessons":
		op, rest := "", []string(nil)
		if len(a.pos) > 0 {
			op, rest = a.pos[0], a.pos[1:]
		}
		printText(a, ipc.Request{Cmd: "lessons", Key: op, Keys: rest, Text: a.flags["m"]})
	case "close":
		need(a, 1, "sup close <task> [\"why\"]")
		printText(a, ipc.Request{Cmd: "close", Key: a.pos[0], Text: joinRest(a.pos, 1)})
	case "release":
		need(a, 1, "sup release <agent>")
		printText(a, ipc.Request{Cmd: "release", Agent: a.pos[0]})
	case "takeover":
		need(a, 1, "sup takeover <item> [\"reason\"]")
		printText(a, ipc.Request{Cmd: "takeover", Key: a.pos[0], Text: textArg(a, 1)})
	case "escalate":
		need(a, 1, "sup escalate <msg-id|item> \"why a human is needed\"")
		printText(a, ipc.Request{Cmd: "escalate", Key: a.pos[0], Text: textArg(a, 1)})
	case "pause", "resume", "kick":
		printText(a, ipc.Request{Cmd: cmd})
	default:
		fmt.Fprintf(os.Stderr, "sup: unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
}

func cmdInit(a args) {
	root := repoRoot(a)
	cfg := must(config.Load(root))
	if a.bools["print-defaults"] {
		fmt.Print(config.DefaultsTOML(root))
		return
	}
	if k := a.flags["tracker"]; k != "" {
		cfg.Tracker.Kind = k
	}
	if must(config.WriteTemplate(root, cfg.Tracker.Kind)) {
		fmt.Println("wrote", config.Path(root))
	} else {
		fmt.Println("config exists:", config.Path(root))
	}
	check(config.EnsureGitExclude(root))
	kind := cfg.Tracker.Kind
	if kind == "auto" {
		kind = tracker.Detect(root) + " (auto-detected)"
	}
	fmt.Printf("team: %s\ntracker: %s\nsocket: %s\n", cfg.Team, kind, config.SocketPath(root))
}

func guide(root string) string {
	exe, _ := os.Executable()
	return must(coord.Guide(root, exe))
}

func cmdStatus(a args) {
	resp := call(a, ipc.Request{Cmd: "status"})
	if a.bools["json"] {
		fmt.Println(string(resp.Data))
		return
	}
	var s engine.Status
	check(json.Unmarshal(resp.Data, &s))
	paused := ""
	if s.Paused {
		paused = "  [PAUSED]"
	}
	if s.OfflineSince != nil {
		paused += fmt.Sprintf("  [OFFLINE since %s: `sup online` when the network is back]", s.OfflineSince.Local().Format("Jan 2 15:04"))
	}
	trk := s.Tracker
	if !s.TrackerOK {
		trk += " (ERROR)"
	}
	fmt.Printf("team %s  tracker=%s  coordinator=%s (%s)%s\n", s.Team, trk, s.Coordinator, s.CoordStatus, paused)
	c := s.Capacity
	fmt.Printf("capacity: %d free slot(s) for new items: %s  [load %.2f/%dcpu, mem %.0f%%]\n", c.Slots, c.Reason, c.Sample.Load1, c.Sample.NCPU, c.Sample.MemUsed*100)
	if line := roleUseLine(s.Roles); line != "" {
		fmt.Println("roles: " + line)
	}
	if s.GateReason != "" {
		fmt.Printf("last launch postponed by machine-wide check: %s\n", s.GateReason)
	}
	if s.DeliveryHold != "" && s.DeliveryHold != "settling" && s.DeliveryHoldSince != nil {
		fmt.Printf("messages to the coordinator held since %s: %s\n", s.DeliveryHoldSince.Local().Format("15:04:05"), s.DeliveryHold)
	}
	fmt.Println()
	table("AGENT\tROLE\tCLI\tMODEL\tTHINKING\tSTATUS\tFOR\tITEM\tPANE\tWAITING", func(w *tabwriter.Writer) {
		for _, ag := range s.Agents {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", ag.Name, ag.Role, ag.CLI, ag.Model, ag.Effort, ag.Status, ag.Since, ag.Item, ag.Pane, ag.Waiting)
		}
	})
	fmt.Println()
	table("ITEM\tPHASE\tROLE\tWORKER\tREVIEWER\tROUNDS\tHELD\tTITLE", func(w *tabwriter.Writer) {
		for _, it := range s.Items {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", it.ID, it.Phase, it.Role, it.Worker, it.Reviewer, it.Rounds, it.Held, trunc(it.Label, 60))
		}
	})
	if len(s.Unworked) > 0 {
		fmt.Println()
		table("OPEN ISSUE\tNOT WORKED ON\tSINCE\tWHY", func(w *tabwriter.Writer) {
			for _, o := range s.Unworked {
				fmt.Fprintf(w, "#%s\t%s\t%s\t%s: %s\n", o.Key, o.Class, o.Since.Local().Format("Jan 2 15:04"), trunc(o.Title, 40), trunc(o.Why+o.Detail, 80))
			}
		})
	}
	fmt.Printf("\ndone items: %d\n", s.Counts[state.PhaseDone])
	if n := len(s.Open); n > 0 {
		fmt.Printf("open messages: %d (sup inbox)\n", n)
	}
	for _, w := range s.ConfigWarn {
		fmt.Printf("WARNING: %s\n", w)
	}
	if s.NotifyError != "" {
		fmt.Printf("WARNING: human notifications are failing: %s\n  enable herdr toasts: [ui.toast] delivery = \"system\" (or \"herdr\") in ~/.config/herdr/config.toml\n", s.NotifyError)
	}
}

func roleUseLine(rs []engine.RoleUse) string {
	parts := make([]string, 0, len(rs))
	for _, r := range rs {
		p := fmt.Sprintf("%s %d (no cap)", r.Role, r.Running)
		if r.Max > 0 {
			p = fmt.Sprintf("%s %d/%d", r.Role, r.Running, r.Max)
		}
		if r.Waiting > 0 {
			p += fmt.Sprintf(" (%d waiting)", r.Waiting)
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, " · ")
}

// inboxFlag marks what a message waits for. An FYI not delivered yet says
// so, escalated or not.
func inboxFlag(m *state.Message) string {
	switch {
	case !m.NeedsReply && m.Delivered.IsZero():
		return " (FYI, not delivered yet: goes out with the next batch)"
	case m.Escalated:
		return " ⏳ escalated to human"
	case m.NeedsReply:
		return " ⚠ needs decision"
	}
	return ""
}

func cmdInbox(a args) {
	resp := call(a, ipc.Request{Cmd: "inbox"})
	if a.bools["json"] {
		fmt.Println(string(resp.Data))
		return
	}
	var ms []*state.Message
	_ = json.Unmarshal(resp.Data, &ms)
	if len(ms) == 0 {
		fmt.Println("inbox empty")
		return
	}
	for _, m := range ms {
		fmt.Printf("#%d %s from %s %s%s  (%s ago)\n  %s\n\n", m.ID, m.Kind, m.From, m.ItemID, inboxFlag(m),
			time.Since(m.Created).Round(time.Second), strings.ReplaceAll(strings.TrimRight(m.Text, "\n"), "\n", "\n  "))
	}
}

func trunc(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func requireHerdr() {
	if os.Getenv("HERDR_ENV") != "1" {
		die("not running inside a herdr pane (HERDR_ENV != 1)")
	}
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func ensureDaemon(ctx context.Context, hc *herdr.Client, root string, rec *state.CoordRecord) {
	sock := config.SocketPath(root)
	if ipc.Ping(sock) == nil {
		fmt.Println("daemon already running:", sock)
		check(switchCoordinator(sock, rec))
		return
	}
	exe, _ := os.Executable()
	_, pane, err := hc.TabCreate(ctx, os.Getenv("HERDR_WORKSPACE_ID"), "supervisor", root, nil)
	if err != nil {
		die("create supervisor tab: %v", err)
	}
	_ = hc.PaneRename(ctx, pane.PaneID, "sup-daemon")
	time.Sleep(700 * time.Millisecond)
	if err := hc.PaneRun(ctx, pane.PaneID, shellQuote(exe)+" daemon --repo "+shellQuote(root)); err != nil {
		die("start daemon: %v", err)
	}
	for range 40 {
		if ipc.Ping(sock) == nil {
			fmt.Printf("daemon started in pane %s\n", pane.PaneID)
			check(switchCoordinator(sock, rec))
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	die("daemon did not come up; check pane %s and %s", pane.PaneID, filepath.Join(root, config.Dir, "daemon.log"))
}

func switchCoordinator(sock string, rec *state.CoordRecord) error {
	if rec == nil {
		_, _ = ipc.Call(sock, ipc.Request{Cmd: "kick"}, 5*time.Second)
		return nil
	}
	b, _ := json.Marshal(rec)
	r, err := ipc.Call(sock, ipc.Request{Cmd: "coordinator", Text: string(b)}, 5*time.Second)
	if err != nil {
		return fmt.Errorf("could not switch the running daemon to coordinator %s: %v (run `sup reload`)", rec.Name, err)
	}
	if r.Text != "" {
		fmt.Println(r.Text)
	}
	for range 60 {
		if st := daemonStatus(sock); st != nil && st.Coordinator == rec.Name {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("the running daemon still does not use coordinator %s; check `sup status` and its log", rec.Name)
}

func loadOrInit(root string) *config.Config {
	cfg := must(config.Load(root))
	if must(config.WriteTemplate(root, cfg.Tracker.Kind)) {
		fmt.Println("wrote", config.Path(root))
	}
	_ = config.EnsureGitExclude(root)
	return cfg
}

func cmdUp(a args) {
	requireHerdr()
	root := repoRoot(a)
	cfg, ctx, hc := loadOrInit(root), context.Background(), herdr.New("")
	pane := os.Getenv("HERDR_PANE_ID")
	ag, err := hc.AgentGet(ctx, pane)
	if err != nil || ag.Agent == "" {
		die("no agent found in this pane (%s): run `sup up` from the agent that is to coordinate, or `sup start` to open one", pane)
	}
	name := cfg.Team + "-coord"
	for _, n := range []string{lastCoord(cfg).Name, name} {
		if other, ok := runningAgent(ctx, hc.AgentGet, n); ok && other.PaneID != pane {
			die("coordinator %s already runs in pane %s; quit it first, or talk to it there", n, other.PaneID)
		}
	}
	if ag.Name != name {
		if err := hc.AgentRename(ctx, pane, name); err != nil {
			die("name the agent in this pane %s: %v", name, err)
		}
	}
	rec := &state.CoordRecord{Name: name, Pane: pane, Terminal: ag.TerminalID, Kind: ag.Agent}
	if ag.AgentSession != nil {
		rec.Session = ag.AgentSession.Value
	}
	ensureDaemon(ctx, hc, root, rec)
	fmt.Printf("coordinator = %s (this pane)\n\n%s\n", name, guide(root))
}

func cmdStart(a args) {
	requireHerdr()
	root := repoRoot(a)
	cfg, ctx, hc := loadOrInit(root), context.Background(), herdr.New("")
	if st := daemonStatus(config.SocketPath(root)); st != nil && st.CoordRestart != "" {
		die("a coordinator restart is in progress (%s); wait for it (`sup status`)", st.CoordRestart)
	}
	lock, err := ipc.Lock(config.CoordLockPath(root)) // until the daemon knows about it
	if err != nil {
		die("the coordinator is being started or restarted already (%v); wait for it (`sup status`)", err)
	}
	defer lock.Close()
	ensureDaemon(ctx, hc, root, startCoordinator(ctx, hc, cfg, root, a))
	fmt.Println("team is up. Talk to the coordinator; watch workers in the role tabs; `sup status` for an overview.")
}

func runningAgent(ctx context.Context, get func(context.Context, string) (herdr.Agent, error), name string) (herdr.Agent, bool) {
	if name == "" {
		return herdr.Agent{}, false
	}
	ag, err := get(ctx, name)
	return ag, err == nil && ag.Status != "" && ag.Name == name
}

func startCoordinator(ctx context.Context, hc *herdr.Client, cfg *config.Config, root string, a args) *state.CoordRecord {
	name, old := cfg.Team+"-coord", lastCoord(cfg)
	if _, ok := runningAgent(ctx, hc.AgentGet, old.Name); ok {
		fmt.Println("coordinator already running:", old.Name)
		return nil
	}
	if ag, ok := runningAgent(ctx, hc.AgentGet, name); ok {
		fmt.Println("coordinator already running:", name)
		return &state.CoordRecord{Name: name, Pane: ag.PaneID, Terminal: ag.TerminalID, Kind: ag.Agent}
	}
	reuse, reuseTerm := "", ""
	if old.Launched && old.Pane != "" && old.Terminal != "" {
		if pn, err := hc.PaneGet(ctx, old.Pane); err == nil && coordPaneBack(old, pn) {
			ag, err := hc.AgentGet(ctx, old.Pane)
			switch {
			case err == nil && ag.Name == "" && pn.TerminalID == old.Terminal:
				if err := hc.AgentRename(ctx, old.Pane, name); err != nil {
					die("re-attach the coordinator in pane %s: %v", old.Pane, err)
				}
				fmt.Printf("coordinator re-attached: the %s restarted by hand in pane %s is %s again (no second coordinator started)\n", ag.Agent, old.Pane, name)
				r := old
				r.Name, r.Kind, r.Terminal = name, ag.Agent, ag.TerminalID
				if ag.AgentSession != nil && ag.AgentSession.Value != "" {
					r.Session = ag.AgentSession.Value
				}
				return &r
			case err == nil:
				fmt.Printf("pane %s now runs %s (%s); leaving it alone\n", old.Pane, cmp.Or(ag.Name, "another agent"), ag.Agent)
			case paneBusy(ctx, hc, old.Pane):
				fmt.Printf("pane %s is busy with another command; opening a new coordinator tab\n", old.Pane)
			default:
				reuse, reuseTerm = old.Pane, pn.TerminalID
			}
		}
	}
	roleKind := ""
	if rs, err := roles.Load(root); err == nil && rs["coordinator"] != nil {
		roleKind = rs["coordinator"].Kind
	}
	if k := a.flags["kind"]; k != "" && cfg.Roles["coordinator"].Agent != k {
		cfg.Roles["coordinator"] = config.RoleConf{Agent: k}
	}
	pk := cfg.Resolve("coordinator", roleKind)
	resume := ""
	if reuse != "" && old.Kind == pk.Agent {
		resume = old.Session
	}
	fmt.Printf("coordinator: agent %s, model %s, effort %s\n", pk.Agent, cmp.Or(pk.Model, "default"), cmp.Or(pk.Effort, "default"))
	issueCmd, prCmd := "", ""
	if tr, err := tracker.New(cfg.Tracker.Kind, root, cfg.Tracker.Repo, tracker.JiraConfig{CodeHost: cfg.Tracker.CodeHost}); err == nil {
		issueCmd, prCmd = tr.IssueCmd(), tr.PRCmd()
	}
	res := must(coord.Launch(ctx, hc, coord.Plan{
		Root: root, Workspace: os.Getenv("HERDR_WORKSPACE_ID"), Name: name, Kind: pk.Agent, Model: pk.Model, Effort: pk.Effort,
		Cfg: cfg, Guide: guide(root), Allow: coord.Allowed(pk.Agent, filepath.Base(os.Args[0]), issueCmd, prCmd),
		Pane: reuse, Terminal: reuseTerm, Resume: resume, ShowScreen: true, Log: func(f string, v ...any) { fmt.Fprintf(os.Stderr, f+"\n", v...) },
	}))
	if res.Warn != "" {
		fmt.Fprintf(os.Stderr, "warning: %s\n", res.Warn)
	}
	switch {
	case res.Resumed:
		fmt.Printf("coordinator %s back in pane %s, conversation resumed (session %s)\n", name, res.Rec.Pane, res.Rec.Session)
	case reuse != "":
		note := ""
		if res.Note != "" {
			note = " (" + res.Note + ")"
		}
		fmt.Printf("coordinator %s started again in pane %s with a fresh session%s\n", name, res.Rec.Pane, note)
	default:
		fmt.Printf("coordinator %s started in pane %s\n", name, res.Rec.Pane)
	}
	return &res.Rec
}

// coordPaneBack: the coordinator's pane, also after a herdr restart, which gives
// it a new terminal but keeps the label sup gave it.
func coordPaneBack(old state.CoordRecord, pn herdr.Pane) bool {
	return pn.TerminalID == old.Terminal || pn.TerminalID != "" && old.Name != "" && pn.Label == old.Name
}

func lastCoord(cfg *config.Config) state.CoordRecord {
	if st, err := state.Load(cfg.Team, filepath.Join(cfg.StateDir(), "state.json")); err == nil {
		return st.Coord
	}
	return state.CoordRecord{}
}

func paneBusy(ctx context.Context, hc *herdr.Client, pane string) bool {
	pid, err := hc.PaneShellPID(ctx, pane)
	if err != nil {
		return true
	}
	busy, err := proc.HasChildren(pid)
	return err != nil || busy
}

func daemonStatus(sock string) *engine.Status {
	r, err := ipc.Call(sock, ipc.Request{Cmd: "status"}, 5*time.Second)
	var st engine.Status
	if err != nil || json.Unmarshal(r.Data, &st) != nil {
		return nil
	}
	return &st
}

func cmdDoctor(a args) {
	root := repoRoot(a)
	cfg, ctx := must(config.Load(root)), context.Background()
	fmt.Printf("repo:      %s\nteam:      %s\nsocket:    %s\n", root, cfg.Team, config.SocketPath(root))
	if p, err := exec.LookPath("sup"); err == nil {
		fmt.Printf("sup:       %s\n", p)
	} else {
		fmt.Println("sup:       NOT ON PATH (workers call `sup`; install it into PATH)")
	}
	hc := herdr.New("")
	if _, err := hc.AgentList(ctx); err != nil {
		fmt.Printf("herdr:     ERROR %v\n", err)
	} else {
		fmt.Printf("herdr:     ok (%s)\n", hc.Socket)
	}
	status := "not running"
	if ipc.Ping(config.SocketPath(root)) == nil {
		status = "running"
	}
	fmt.Println("daemon:   ", status)
	s, err := capacity.Now()
	l := cfg.Limits
	d := capacity.Decide(s, capacity.Limits{MaxAgents: l.MaxAgents, MaxLoad: l.MaxLoad, MaxMem: l.MaxMem, AgentMemMB: l.AgentMemMB}, 0)
	errStr := ""
	if err != nil {
		errStr = "(" + err.Error() + ")"
	}
	fmt.Printf("capacity:  load %.2f / %d cpu (ratio %.2f), mem %.0f%% used, %d MB avail -> %d slot(s) from idle: %s %s\n",
		s.Load1, s.NCPU, s.LoadRatio, s.MemUsed*100, s.MemAvailMB, d.Slots, d.Reason, errStr)
	tr, err := tracker.New(cfg.Tracker.Kind, root, cfg.Tracker.Repo, tracker.JiraConfig{Project: cfg.Tracker.JiraProject, JQL: cfg.Tracker.JiraJQL, CodeHost: cfg.Tracker.CodeHost})
	if err != nil {
		fmt.Printf("tracker:   ERROR %v\n", err)
		return
	}
	fmt.Printf("tracker:   %s\n", tr.Name())
	if is, err := tr.ListOpenIssues(ctx); err != nil {
		fmt.Printf("  issues:  ERROR %v\n", err)
	} else {
		fmt.Printf("  issues:  %d open\n", len(is))
		for _, x := range is[:min(len(is), 5)] {
			fmt.Printf("    #%s %q labels=%v author=%q\n", x.Key, x.Title, x.Labels, x.Author)
		}
	}
	if prs, err := tr.ListOpenPRs(ctx); err != nil {
		fmt.Printf("  prs:     ERROR %v\n", err)
	} else {
		fmt.Printf("  prs:     %d open\n", len(prs))
		for _, p := range prs[:min(len(prs), 5)] {
			fmt.Printf("    #%d %q head=%q base=%q state=%s\n", p.Number, p.Title, p.HeadRef, p.BaseRef, p.State)
			if p.HeadRef == "" {
				fmt.Println("    WARNING: head branch not parsed; reviewers cannot be spawned")
			}
		}
	}
}

func cmdNetwork(a args, cmd string) {
	req := ipc.Request{Cmd: cmd}
	if a.bools["force"] {
		req.Text = "force"
	}
	if a.flags["repo"] != "" {
		printText(a, req)
		return
	}
	req.Caller, req.Token = os.Getenv("SUP_AGENT"), os.Getenv("SUP_TOKEN")
	failed, n := false, 0
	for _, t := range must(registry.List(time.Now())) {
		if t.Socket == "" {
			continue
		}
		n++
		resp, err := ipc.Call(t.Socket, req, 5*time.Minute)
		switch {
		case resp.Error != "":
			failed = true
			fmt.Fprintln(os.Stderr, resp.Error)
		case err != nil:
			failed = true
			fmt.Fprintf(os.Stderr, "%s: %v\n", t.Team, err)
		default:
			fmt.Println(resp.Text)
		}
	}
	if n == 0 {
		fmt.Println("no sup daemons running")
	}
	if failed {
		os.Exit(1)
	}
}

func cmdLs(a args) {
	now := time.Now()
	teams := must(registry.List(now))
	if a.bools["json"] {
		b, _ := json.MarshalIndent(teams, "", "  ")
		fmt.Println(string(b))
		return
	}
	gcfg, _ := config.LoadGlobal()
	if len(teams) == 0 {
		fmt.Println("no sup daemons running")
	} else {
		table("TEAM\tPRIO\tAGENTS\tWAITING\tOPEN ITEMS\tDECIDE\tCOORDINATOR\tTRACKER\tREPO", func(w *tabwriter.Writer) {
			for _, t := range teams {
				open := 0
				for _, n := range t.Items {
					open += n
				}
				decide := fmt.Sprint(t.NeedsReply)
				if t.Escalated > 0 {
					decide += fmt.Sprintf(" +%d human", t.Escalated)
				}
				trk := t.Tracker
				if !t.TrackerOK {
					trk += " (ERR)"
				}
				crd := cmp.Or(t.CoordStatus, "?")
				if t.Coordinator == "" {
					crd = "-"
				}
				name := t.Team
				for _, s := range []struct {
					on  bool
					tag string
				}{{t.Paused, " (paused)"}, {t.Offline, " (offline)"}, {!t.Alive, " (stale)"}} {
					if s.on {
						name += s.tag
					}
				}
				fmt.Fprintf(w, "%s\t%d\t%d\t%d\t%d\t%s\t%s\t%s\t%s\n", name, t.Priority, t.Agents, t.Pending, open, decide, crd, trk, t.Repo)
			}
		})
	}
	total := 0
	for _, t := range teams {
		if t.Alive {
			total += t.Agents
		}
	}
	capStr := "no total cap"
	if gcfg != nil && gcfg.Machine.MaxAgentsTotal > 0 {
		capStr = fmt.Sprintf("max_agents_total %d", gcfg.Machine.MaxAgentsTotal)
	}
	s, _ := capacity.Now()
	recent := capacity.RecentLaunches(filepath.Join(filepath.Dir(registry.Dir()), "capacity.json"), 90*time.Second, now)
	fmt.Printf("\nmachine: %d agent(s) (%s) · load %.2f/%d cpu · mem %.0f%% used, %d MB free · %d launch(es) in the last 90s\n",
		total, capStr, s.Load1, s.NCPU, s.MemUsed*100, s.MemAvailMB, recent)
	for _, t := range teams {
		if t.GateReason != "" && t.Alive {
			fmt.Printf("%s: last launch postponed: %s\n", t.Team, t.GateReason)
		}
	}
}

func cmdUpgrade(a args, cmd string) {
	if cmd == "reload" {
		printText(a, ipc.Request{Cmd: "reexec", Text: "reload requested"})
		return
	}
	teams := must(registry.List(time.Now()))
	if len(teams) == 0 {
		fmt.Println("no sup daemons running")
		return
	}
	self := upgrade.SelfPath()
	want := upgrade.Version(self)
	wantLabel := upgrade.Label(upgrade.StampOf(self), want)
	for _, t := range teams {
		cur, curLabel := "?", "?"
		if r, err := ipc.Call(t.Socket, ipc.Request{Cmd: "version"}, 5*time.Second); err == nil {
			if f := strings.Fields(r.Text); len(f) > 0 {
				cur, curLabel = f[len(f)-1], f[0]
			}
		}
		if cur == want && !a.bools["force"] {
			fmt.Printf("%-16s already on %s\n", t.Team, curLabel)
			continue
		}
		if r, err := ipc.Call(t.Socket, ipc.Request{Cmd: "reexec", Text: "sup upgrade"}, 10*time.Second); err != nil {
			fmt.Printf("%-16s ERROR %v\n", t.Team, err)
		} else {
			fmt.Printf("%-16s %s -> %s: %s\n", t.Team, curLabel, wantLabel, r.Text)
		}
	}
}
