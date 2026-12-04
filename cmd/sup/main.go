// sup — supervisor for herdr agent teams.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/shaun/supervisor/internal/capacity"
	"github.com/shaun/supervisor/internal/config"
	"github.com/shaun/supervisor/internal/coord"
	"github.com/shaun/supervisor/internal/daemon"
	"github.com/shaun/supervisor/internal/engine"
	"github.com/shaun/supervisor/internal/herdr"
	"github.com/shaun/supervisor/internal/ipc"
	"github.com/shaun/supervisor/internal/proc"
	"github.com/shaun/supervisor/internal/registry"
	"github.com/shaun/supervisor/internal/roles"
	"github.com/shaun/supervisor/internal/state"
	"github.com/shaun/supervisor/internal/tracker"
	"github.com/shaun/supervisor/internal/upgrade"
)

// buildTag can be set with -ldflags "-X main.buildTag= (note)".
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

var valueFlags = map[string]string{"--pr": "pr", "-m": "m", "--message": "m", "--issue": "issue", "--lines": "lines",
	"--repo": "repo", "--milestone": "milestone", "-F": "file", "--file": "file", "--tracker": "tracker", "--as": "as", "--kind": "kind"}
var boolFlags = map[string]string{"--json": "json", "--keep": "keep", "--force": "force", "-h": "help", "--help": "help", "--print-defaults": "print-defaults", "--global": "global", "--check": "check", "--upgrade": "upgrade", "--all": "all", "--again": "again"}

func parse(in []string) args {
	a := args{flags: map[string]string{}, bools: map[string]bool{}}
	for i := 0; i < len(in); i++ {
		s := in[i]
		if k, ok := valueFlags[s]; ok && i+1 < len(in) {
			a.flags[k] = in[i+1]
			i++
			continue
		}
		if eq := strings.Index(s, "="); eq > 0 {
			if k, ok := valueFlags[s[:eq]]; ok {
				a.flags[k] = s[eq+1:]
				continue
			}
		}
		if k, ok := boolFlags[s]; ok {
			a.bools[k] = true
			continue
		}
		a.pos = append(a.pos, s)
	}
	return a
}

func die(format string, v ...any) {
	fmt.Fprintf(os.Stderr, "sup: "+format+"\n", v...)
	os.Exit(1)
}

func repoRoot(a args) string {
	dir := a.flags["repo"]
	if dir == "" {
		dir = os.Getenv("SUP_REPO")
	}
	if dir == "" {
		dir, _ = os.Getwd()
	}
	root, err := config.RepoRoot(dir)
	if err != nil {
		die("%v", err)
	}
	return root
}

func socket(a args) string {
	if s := os.Getenv("SUP_SOCKET"); s != "" && a.flags["repo"] == "" {
		return s
	}
	return config.SocketPath(repoRoot(a))
}

func call(a args, req ipc.Request) ipc.Response {
	// who is asking: the daemon checks workers' reports against their token
	// and keeps workers away from coordinator commands
	req.Caller, req.Token = os.Getenv("SUP_AGENT"), os.Getenv("SUP_TOKEN")
	resp, err := ipc.Call(socket(a), req, 5*time.Minute)
	if err != nil {
		die("%v", err)
	}
	return resp
}

func printText(a args, req ipc.Request) {
	resp := call(a, req)
	if resp.Text != "" {
		fmt.Println(resp.Text)
	}
}

// textArg returns the message body from -F file (- = stdin), -m, or positional args.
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

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(2)
	}
	cmd := os.Args[1]
	a := parse(os.Args[2:])
	self := a.flags["as"]
	if self == "" {
		self = os.Getenv("SUP_AGENT")
	}
	switch cmd {
	case "help", "-h", "--help":
		fmt.Print(usage)
	case "init":
		if a.bools["global"] {
			cmdInitGlobal()
			return
		}
		cmdInit(a)
	case "ls":
		cmdLs(a)
	case "offline", "online":
		cmdNetwork(a, cmd)
	case "daemon":
		if a.bools["check"] { // used by a running daemon before a hot upgrade
			if err := daemon.Check(repoRoot(a)); err != nil {
				die("%v", err)
			}
			fmt.Println("ok")
			return
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := daemon.Run(ctx, repoRoot(a)); err != nil {
			die("%v", err)
		}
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
			files, err := roles.Export(filepath.Join(repoRoot(a), config.Dir, "roles"), a.bools["force"])
			if err != nil {
				die("%v", err)
			}
			for _, f := range files {
				fmt.Println("wrote", f)
			}
			return
		}
		printText(a, ipc.Request{Cmd: "roles"})
	case "status":
		cmdStatus(a)
	case "inbox":
		cmdInbox(a)

	// worker commands
	case "report":
		need(a, 1, "sup report <event> -m \"text\" (pr needs --pr N)")
		if self == "" {
			die("SUP_AGENT is not set; only supervisor-spawned workers can report")
		}
		pr, _ := strconv.Atoi(strings.TrimPrefix(a.flags["pr"], "#"))
		text := textArg(a, 1)
		printText(a, ipc.Request{Cmd: "report", Agent: self, Event: a.pos[0], PR: pr, Text: text})
	case "ask":
		if a.flags["file"] == "" {
			need(a, 1, "sup ask \"question\" | sup ask -F file")
		}
		if self == "" {
			die("SUP_AGENT is not set; only supervisor-spawned workers can ask")
		}
		printText(a, ipc.Request{Cmd: "ask", Agent: self, Text: textArg(a, 0)})

	// coordinator commands
	case "answer":
		need(a, 1, "sup answer <msg-id> \"text\" | -F file")
		id, err := strconv.Atoi(strings.TrimPrefix(a.pos[0], "#"))
		if err != nil {
			die("bad message id %q", a.pos[0])
		}
		printText(a, ipc.Request{Cmd: "answer", ID: id, Text: textArg(a, 1)})
	case "ack":
		need(a, 1, "sup ack <msg-id>...")
		for _, p := range a.pos {
			id, err := strconv.Atoi(strings.TrimPrefix(p, "#"))
			if err != nil {
				die("bad message id %q", p)
			}
			printText(a, ipc.Request{Cmd: "ack", ID: id})
		}
	case "tell":
		need(a, 1, "sup tell <agent> \"text\" | -F file")
		printText(a, ipc.Request{Cmd: "tell", Agent: a.pos[0], Text: textArg(a, 1)})
	case "keys":
		need(a, 2, "sup keys <agent> <key>...")
		printText(a, ipc.Request{Cmd: "keys", Agent: a.pos[0], Keys: a.pos[1:]})
	case "read":
		need(a, 1, "sup read <agent> [--lines N]")
		n, _ := strconv.Atoi(a.flags["lines"])
		printText(a, ipc.Request{Cmd: "read", Agent: a.pos[0], Lines: n})
	case "spawn":
		need(a, 1, "sup spawn <role> [--issue N | --pr N | --milestone <title> | --all] [-m \"task\"] [--keep]")
		pr, _ := strconv.Atoi(strings.TrimPrefix(a.flags["pr"], "#"))
		text := textArg(a, 1)
		qa := ""
		switch {
		case a.flags["milestone"] != "" && a.bools["all"]:
			die("--milestone and --all exclude each other")
		case a.flags["milestone"] != "":
			qa = "milestone:" + a.flags["milestone"]
		case a.bools["all"]:
			qa = "all"
		}
		printText(a, ipc.Request{Cmd: "spawn", Role: a.pos[0], Issue: strings.TrimPrefix(a.flags["issue"], "#"), PR: pr, Text: text, Keep: a.bools["keep"], Key: qa})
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
	cfg, err := config.Load(root)
	if err != nil {
		die("%v", err)
	}
	if a.bools["print-defaults"] {
		fmt.Print(config.DefaultsTOML(root))
		return
	}
	if k := a.flags["tracker"]; k != "" {
		cfg.Tracker.Kind = k
	}
	if wrote, err := config.WriteTemplate(root, cfg.Tracker.Kind); err != nil {
		die("%v", err)
	} else if wrote {
		fmt.Println("wrote", config.Path(root))
	} else {
		fmt.Println("config exists:", config.Path(root))
	}
	if err := config.EnsureGitExclude(root); err != nil {
		die("%v", err)
	}
	kind := cfg.Tracker.Kind
	if kind == "auto" {
		kind = tracker.Detect(root) + " (auto-detected)"
	}
	fmt.Printf("team: %s\ntracker: %s\nsocket: %s\n", cfg.Team, kind, config.SocketPath(root))
}

func guide(root string) string {
	exe, _ := os.Executable()
	text, err := coord.Guide(root, exe)
	if err != nil {
		die("%v", err)
	}
	return text
}

// ---- status / inbox ----

func cmdStatus(a args) {
	resp := call(a, ipc.Request{Cmd: "status"})
	if a.bools["json"] {
		fmt.Println(string(resp.Data))
		return
	}
	var s engine.Status
	if err := json.Unmarshal(resp.Data, &s); err != nil {
		die("%v", err)
	}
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
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "AGENT\tROLE\tCLI\tMODEL\tTHINKING\tSTATUS\tFOR\tITEM\tPANE\tWAITING")
	for _, ag := range s.Agents {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", ag.Name, ag.Role, ag.CLI, ag.Model, ag.Effort, ag.Status, ag.Since, ag.Item, ag.Pane, ag.Waiting)
	}
	w.Flush()
	fmt.Println()
	w = tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "ITEM\tPHASE\tROLE\tWORKER\tREVIEWER\tROUNDS\tHELD\tTITLE")
	for _, it := range s.Items {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", it.ID, it.Phase, it.Role, it.Worker, it.Reviewer, it.Rounds, it.Held, trunc(it.Label, 60))
	}
	w.Flush()
	if len(s.Unworked) > 0 {
		fmt.Println()
		w = tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(w, "OPEN ISSUE\tNOT WORKED ON\tSINCE\tWHY")
		for _, o := range s.Unworked {
			fmt.Fprintf(w, "#%s\t%s\t%s\t%s: %s\n", o.Key, o.Class, o.Since.Local().Format("Jan 2 15:04"), trunc(o.Title, 40), trunc(o.Why+o.Detail, 80))
		}
		w.Flush()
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

// roleUseLine: "coder 2/2 (1 waiting) · reviewer 1/2 · writer 1 (no cap)".
func roleUseLine(roles []engine.RoleUse) string {
	parts := make([]string, 0, len(roles))
	for _, r := range roles {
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
		flag := ""
		if m.NeedsReply {
			flag = " ⚠ needs decision"
		}
		if m.Escalated {
			flag = " ⏳ escalated to human"
		}
		if !m.NeedsReply && m.Delivered.IsZero() {
			flag = " (FYI, not delivered yet: goes out with the next batch)"
		}
		fmt.Printf("#%d %s from %s %s%s  (%s ago)\n%s\n\n", m.ID, m.Kind, m.From, m.ItemID, flag,
			time.Since(m.Created).Round(time.Second), indentText(m.Text))
	}
}

func indentText(s string) string {
	return "  " + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n  ")
}

func trunc(s string, n int) string {
	if len([]rune(s)) > n {
		return string([]rune(s)[:n]) + "…"
	}
	return s
}

// ---- start / up ----

func requireHerdr() {
	if os.Getenv("HERDR_ENV") != "1" {
		die("not running inside a herdr pane (HERDR_ENV != 1)")
	}
}

// ensureDaemon starts `sup daemon` in a "supervisor" tab of the workspace
// sup runs in, if not already running. rec (nil: the daemon keeps what it
// knows) is the coordinator: a running daemon is switched to it, and the
// switch confirmed before this returns.
func ensureDaemon(ctx context.Context, hc *herdr.Client, root string, rec *state.CoordRecord) {
	sock := config.SocketPath(root)
	if ipc.Ping(sock) == nil {
		fmt.Println("daemon already running:", sock)
		if err := switchCoordinator(sock, rec); err != nil {
			die("%v", err)
		}
		return
	}
	exe, _ := os.Executable()
	_, pane, err := hc.TabCreate(ctx, os.Getenv("HERDR_WORKSPACE_ID"), "supervisor", root, nil)
	if err != nil {
		die("create supervisor tab: %v", err)
	}
	_ = hc.PaneRename(ctx, pane.PaneID, "sup-daemon")
	time.Sleep(700 * time.Millisecond) // let the shell print its prompt
	if err := hc.PaneRun(ctx, pane.PaneID, shellQuote(exe)+" daemon --repo "+shellQuote(root)); err != nil {
		die("start daemon: %v", err)
	}
	for i := 0; i < 40; i++ {
		if ipc.Ping(sock) == nil {
			fmt.Printf("daemon started in pane %s\n", pane.PaneID)
			if err := switchCoordinator(sock, rec); err != nil {
				die("%v", err)
			}
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	die("daemon did not come up; check pane %s and %s", pane.PaneID, filepath.Join(root, config.Dir, "daemon.log"))
}

// switchCoordinator makes a running daemon use rec's coordinator, and
// confirms it (nil: nothing changes; the daemon is only woken).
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
	for i := 0; i < 60; i++ {
		if s, err := ipc.Call(sock, ipc.Request{Cmd: "status"}, 5*time.Second); err == nil {
			var st engine.Status
			if json.Unmarshal(s.Data, &st) == nil && st.Coordinator == rec.Name {
				return nil
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("the running daemon still does not use coordinator %s; check `sup status` and its log", rec.Name)
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func loadOrInit(root string) *config.Config {
	cfg, err := config.Load(root)
	if err != nil {
		die("%v", err)
	}
	if wrote, err := config.WriteTemplate(root, cfg.Tracker.Kind); err != nil {
		die("%v", err)
	} else if wrote {
		fmt.Println("wrote", config.Path(root))
	}
	_ = config.EnsureGitExclude(root)
	return cfg
}

func cmdUp(a args) {
	requireHerdr()
	root := repoRoot(a)
	cfg := loadOrInit(root)
	ctx := context.Background()
	hc := herdr.New("")
	// the agent in this pane, started by hand, becomes the coordinator
	pane := os.Getenv("HERDR_PANE_ID")
	ag, err := hc.AgentGet(ctx, pane)
	if err != nil || ag.Agent == "" {
		die("no agent found in this pane (%s): run `sup up` from the agent that is to coordinate, or `sup start` to open one", pane)
	}
	name := coordName(cfg)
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
	fmt.Printf("coordinator = %s (this pane)\n\n", name)
	fmt.Println(guide(root))
}

func cmdStart(a args) {
	requireHerdr()
	root := repoRoot(a)
	cfg := loadOrInit(root)
	ctx := context.Background()
	hc := herdr.New("")
	if st := daemonStatus(config.SocketPath(root)); st != nil && st.CoordRestart != "" {
		die("a coordinator restart is in progress (%s); wait for it (`sup status`)", st.CoordRestart)
	}
	ensureDaemon(ctx, hc, root, startCoordinator(ctx, hc, cfg, root, a))
	fmt.Println("team is up. Talk to the coordinator; watch workers in the role tabs; `sup status` for an overview.")
}

// runningAgent finds the live agent named name. herdr also takes a pane id
// for a name, and hands pane ids out again: only an agent that carries the
// name counts.
func runningAgent(ctx context.Context, get func(context.Context, string) (herdr.Agent, error), name string) (herdr.Agent, bool) {
	if name == "" {
		return herdr.Agent{}, false
	}
	ag, err := get(ctx, name)
	return ag, err == nil && ag.Status != "" && ag.Name == name
}

// coordName is the herdr name of the team's coordinator.
func coordName(cfg *config.Config) string { return cfg.Team + "-coord" }

// startCoordinator makes sure exactly one coordinator runs. A live one is kept
// (nil record: the daemon keeps what it knows). Otherwise the pane sup last
// started it in is reused when it is still the same terminal: an agent
// restarted there by hand is adopted (named), an idle shell gets the
// coordinator again with its old conversation resumed. Only then a new tab.
func startCoordinator(ctx context.Context, hc *herdr.Client, cfg *config.Config, root string, a args) *state.CoordRecord {
	name := coordName(cfg)
	old := lastCoord(cfg)
	// a live one is kept: the one the daemon knows (it may carry an older
	// name), or one under this team's name
	if _, ok := runningAgent(ctx, hc.AgentGet, old.Name); ok {
		fmt.Println("coordinator already running:", old.Name)
		return nil
	}
	if ag, ok := runningAgent(ctx, hc.AgentGet, name); ok {
		fmt.Println("coordinator already running:", name)
		return &state.CoordRecord{Name: name, Pane: ag.PaneID, Terminal: ag.TerminalID, Kind: ag.Agent}
	}
	reuse := ""
	if old.Launched && old.Pane != "" && old.Terminal != "" {
		if pn, err := hc.PaneGet(ctx, old.Pane); err == nil && pn.TerminalID == old.Terminal {
			ag, err := hc.AgentGet(ctx, old.Pane)
			switch {
			case err == nil && ag.Name == "":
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
				fmt.Printf("pane %s now runs %s (%s); leaving it alone\n", old.Pane, ag.Name, ag.Agent)
			case paneBusy(ctx, hc, old.Pane):
				fmt.Printf("pane %s is busy with another command; opening a new coordinator tab\n", old.Pane)
			default:
				reuse = old.Pane
			}
		}
	}
	roleKind := ""
	if rs, err := roles.Load(root); err == nil && rs["coordinator"] != nil {
		roleKind = rs["coordinator"].Kind
	}
	if k := a.flags["kind"]; k != "" { // --kind overrides; its model/effort only if set for that agent
		if rc := cfg.Roles["coordinator"]; rc.Agent != k {
			cfg.Roles["coordinator"] = config.RoleConf{Agent: k}
		}
	}
	pk := cfg.Resolve("coordinator", roleKind)
	kind := pk.Agent
	resume := ""
	if reuse != "" && old.Kind == kind {
		resume = old.Session
	}
	fmt.Printf("coordinator: agent %s, model %s, effort %s\n", kind, orDefault(pk.Model), orDefault(pk.Effort))
	issueCmd, prCmd := "", ""
	if tr, err := tracker.New(cfg.Tracker.Kind, root, cfg.Tracker.Repo, tracker.JiraConfig{CodeHost: cfg.Tracker.CodeHost}); err == nil {
		issueCmd, prCmd = tr.IssueCmd(), tr.PRCmd()
	}
	res, err := coord.Launch(ctx, hc, coord.Plan{Root: root, Workspace: os.Getenv("HERDR_WORKSPACE_ID"), Name: name, Kind: kind, Model: pk.Model, Effort: pk.Effort,
		Cfg: cfg, Guide: guide(root), Allow: coord.Allowed(kind, filepath.Base(os.Args[0]), issueCmd, prCmd), Pane: reuse, Terminal: reuseTerminal(reuse, old), Resume: resume,
		Log: func(f string, v ...any) { fmt.Fprintf(os.Stderr, f+"\n", v...) }})
	if err != nil {
		die("%v", err)
	}
	if res.Warn != "" {
		fmt.Fprintf(os.Stderr, "warning: %s\n", res.Warn)
	}
	switch {
	case res.Resumed:
		fmt.Printf("coordinator %s back in pane %s, conversation resumed (session %s)\n", name, res.Rec.Pane, res.Rec.Session)
	case reuse != "":
		fmt.Printf("coordinator %s started again in pane %s with a fresh session", name, res.Rec.Pane)
		if res.Note != "" {
			fmt.Printf(" (%s)", res.Note)
		}
		fmt.Println()
	default:
		fmt.Printf("coordinator %s started in pane %s\n", name, res.Rec.Pane)
	}
	return &res.Rec
}

func reuseTerminal(reuse string, old state.CoordRecord) string {
	if reuse == "" {
		return ""
	}
	return old.Terminal
}

// lastCoord reads what the daemon recorded about the coordinator (read only:
// the daemon owns the state file).
func lastCoord(cfg *config.Config) state.CoordRecord {
	st, err := state.Load(cfg.Team, filepath.Join(cfg.StateDir(), "state.json"))
	if err != nil {
		return state.CoordRecord{}
	}
	return st.Coord
}

// paneBusy: the pane's shell runs some command (not at its prompt).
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
	if err != nil {
		return nil
	}
	var st engine.Status
	if json.Unmarshal(r.Data, &st) != nil {
		return nil
	}
	return &st
}

func matched(pattern, s string) bool {
	re, err := regexp.Compile(pattern)
	return err == nil && re.MatchString(s)
}

func cmdDoctor(a args) {
	root := repoRoot(a)
	cfg, err := config.Load(root)
	if err != nil {
		die("%v", err)
	}
	ctx := context.Background()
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
	if ipc.Ping(config.SocketPath(root)) == nil {
		fmt.Println("daemon:    running")
	} else {
		fmt.Println("daemon:    not running")
	}
	s, err := capacity.Now()
	l := cfg.Limits
	d := capacity.Decide(s, capacity.Limits{MaxAgents: l.MaxAgents, MaxLoad: l.MaxLoad, MaxMem: l.MaxMem, AgentMemMB: l.AgentMemMB}, 0)
	fmt.Printf("capacity:  load %.2f / %d cpu (ratio %.2f), mem %.0f%% used, %d MB avail -> %d slot(s) from idle: %s %v\n",
		s.Load1, s.NCPU, s.LoadRatio, s.MemUsed*100, s.MemAvailMB, d.Slots, d.Reason, errOrEmpty(err))
	tr, err := tracker.New(cfg.Tracker.Kind, root, cfg.Tracker.Repo, tracker.JiraConfig{Project: cfg.Tracker.JiraProject, JQL: cfg.Tracker.JiraJQL, CodeHost: cfg.Tracker.CodeHost})
	if err != nil {
		fmt.Printf("tracker:   ERROR %v\n", err)
		return
	}
	fmt.Printf("tracker:   %s\n", tr.Name())
	is, err := tr.ListOpenIssues(ctx)
	if err != nil {
		fmt.Printf("  issues:  ERROR %v\n", err)
	} else {
		fmt.Printf("  issues:  %d open\n", len(is))
		for i, x := range is {
			if i >= 5 {
				break
			}
			fmt.Printf("    #%s %q labels=%v author=%q\n", x.Key, x.Title, x.Labels, x.Author)
		}
	}
	prs, err := tr.ListOpenPRs(ctx)
	if err != nil {
		fmt.Printf("  prs:     ERROR %v\n", err)
	} else {
		fmt.Printf("  prs:     %d open\n", len(prs))
		for i, p := range prs {
			if i >= 5 {
				break
			}
			fmt.Printf("    #%d %q head=%q base=%q state=%s\n", p.Number, p.Title, p.HeadRef, p.BaseRef, p.State)
			if p.HeadRef == "" {
				fmt.Println("    WARNING: head branch not parsed; reviewers cannot be spawned")
			}
		}
	}
}

func errOrEmpty(err error) string {
	if err != nil {
		return "(" + err.Error() + ")"
	}
	return ""
}

func cmdInitGlobal() {
	wrote, err := config.WriteGlobalTemplate()
	if err != nil {
		die("%v", err)
	}
	if wrote {
		fmt.Println("wrote", config.GlobalPath())
	} else {
		fmt.Println("config exists:", config.GlobalPath())
	}
	fmt.Println("restart running daemons (sup down + sup up/start) to apply changes")
}

// cmdNetwork sends offline/online to every running team of this user (the
// network is machine-wide), or to one with --repo.
func cmdNetwork(a args, cmd string) {
	req := ipc.Request{Cmd: cmd}
	if a.bools["force"] {
		req.Text = "force"
	}
	if a.flags["repo"] != "" {
		printText(a, req)
		return
	}
	teams, err := registry.List(time.Now())
	if err != nil {
		die("%v", err)
	}
	req.Caller, req.Token = os.Getenv("SUP_AGENT"), os.Getenv("SUP_TOKEN")
	failed, n := false, 0
	for _, t := range teams {
		if t.Socket == "" {
			continue // (List drops dead daemons; a stale entry may just have slept)
		}
		n++
		resp, err := ipc.Call(t.Socket, req, 5*time.Minute)
		switch {
		case resp.Error != "": // the daemon's answer names the team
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
	teams, err := registry.List(now)
	if err != nil {
		die("%v", err)
	}
	if a.bools["json"] {
		b, _ := json.MarshalIndent(teams, "", "  ")
		fmt.Println(string(b))
		return
	}
	gcfg, _ := config.LoadGlobal()
	if len(teams) == 0 {
		fmt.Println("no sup daemons running")
	} else {
		w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(w, "TEAM\tPRIO\tAGENTS\tWAITING\tOPEN ITEMS\tDECIDE\tCOORDINATOR\tTRACKER\tREPO")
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
			coord := t.CoordStatus
			if t.Coordinator == "" {
				coord = "-"
			} else if coord == "" {
				coord = "?"
			}
			name := t.Team
			if t.Paused {
				name += " (paused)"
			}
			if t.Offline {
				name += " (offline)"
			}
			if !t.Alive {
				name += " (stale)"
			}
			fmt.Fprintf(w, "%s\t%d\t%d\t%d\t%d\t%s\t%s\t%s\t%s\n", name, t.Priority, t.Agents, t.Pending, open, decide,
				coord, trk, t.Repo)
		}
		w.Flush()
	}
	total := 0
	for _, t := range teams {
		if t.Alive {
			total += t.Agents
		}
	}
	cap := "no total cap"
	if gcfg != nil && gcfg.Machine.MaxAgentsTotal > 0 {
		cap = fmt.Sprintf("max_agents_total %d", gcfg.Machine.MaxAgentsTotal)
	}
	s, _ := capacity.Now()
	recent := capacity.RecentLaunches(filepath.Join(filepath.Dir(registry.Dir()), "capacity.json"), 90*time.Second, now)
	fmt.Printf("\nmachine: %d agent(s) (%s) · load %.2f/%d cpu · mem %.0f%% used, %d MB free · %d launch(es) in the last 90s\n",
		total, cap, s.Load1, s.NCPU, s.MemUsed*100, s.MemAvailMB, recent)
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
	teams, err := registry.List(time.Now())
	if err != nil {
		die("%v", err)
	}
	if len(teams) == 0 {
		fmt.Println("no sup daemons running")
		return
	}
	want := upgrade.Version(upgrade.SelfPath())
	wantLabel := upgrade.Label(upgrade.StampOf(upgrade.SelfPath()), want)
	for _, t := range teams {
		cur, curLabel := "?", "?"
		if r, err := ipc.Call(t.Socket, ipc.Request{Cmd: "version"}, 5*time.Second); err == nil {
			f := strings.Fields(r.Text) // "<label> <hash>"; older daemons: "<hash>"
			if len(f) > 0 {
				cur, curLabel = f[len(f)-1], f[0]
			}
		}
		if cur == want && !a.bools["force"] {
			fmt.Printf("%-16s already on %s\n", t.Team, curLabel)
			continue
		}
		r, err := ipc.Call(t.Socket, ipc.Request{Cmd: "reexec", Text: "sup upgrade"}, 10*time.Second)
		if err != nil {
			fmt.Printf("%-16s ERROR %v\n", t.Team, err)
			continue
		}
		fmt.Printf("%-16s %s -> %s: %s\n", t.Team, curLabel, wantLabel, r.Text)
	}
}

func orDefault(s string) string {
	if s == "" {
		return "default"
	}
	return s
}

func labelList(xs []string) string {
	var out []string
	for _, x := range xs {
		out = append(out, "`"+x+"`")
	}
	if len(out) == 0 {
		return "(none configured)"
	}
	return strings.Join(out, ", ")
}
