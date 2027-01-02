// Package herdr is a minimal client for the herdr socket API (newline-delimited JSON).
package herdr

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return "herdr " + e.Code + ": " + e.Message }
func IsCode(err error, code string) bool {
	var he *Error
	return errors.As(err, &he) && he.Code == code
}

type Client struct {
	Socket string
	seq    atomic.Uint64
}

func DefaultSocket() string {
	if s := os.Getenv("HERDR_SOCKET_PATH"); s != "" {
		return s
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "herdr", "herdr.sock")
}

func New(socket string) *Client {
	if socket == "" {
		socket = DefaultSocket()
	}
	return &Client{Socket: socket}
}

type request struct {
	ID     string `json:"id"`
	Method string `json:"method"`
	Params any    `json:"params"`
}

var (
	readerPool = sync.Pool{New: func() any { return bufio.NewReaderSize(nil, 8192) }}
	bufPool    = sync.Pool{New: func() any { return new(bytes.Buffer) }}
	emptyMap   = map[string]any{}
)

func (c *Client) Call(ctx context.Context, method string, params, out any) error {
	if m, ok := params.(map[string]any); params == nil || ok && m == nil {
		params = emptyMap // herdr rejects "params":null
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.Socket)
	if err != nil {
		return fmt.Errorf("herdr dial %s: %w", c.Socket, err)
	}
	defer conn.Close()
	dl, ok := ctx.Deadline()
	if !ok {
		dl = time.Now().Add(5 * time.Minute)
	}
	_ = conn.SetDeadline(dl)
	id := "sup-" + strconv.FormatUint(c.seq.Add(1), 10)
	buf := bufPool.Get().(*bytes.Buffer)
	buf.Reset()
	werr := json.NewEncoder(buf).Encode(request{ID: id, Method: method, Params: params})
	if werr == nil {
		_, werr = conn.Write(buf.Bytes())
	}
	if buf.Cap() <= 64<<10 {
		bufPool.Put(buf)
	}
	if werr != nil {
		return fmt.Errorf("herdr %s: %w", method, werr)
	}
	r := readerPool.Get().(*bufio.Reader)
	r.Reset(conn)
	line, err := r.ReadBytes('\n')
	r.Reset(nil)
	readerPool.Put(r)
	if err != nil && len(line) == 0 {
		return fmt.Errorf("herdr %s: %w", method, err)
	}
	var resp struct {
		Result json.RawMessage `json:"result"`
		Error  *Error          `json:"error"`
	}
	if err := json.Unmarshal(line, &resp); err != nil {
		return fmt.Errorf("herdr %s: decode: %w", method, err)
	}
	if resp.Error != nil {
		return resp.Error
	}
	if out != nil {
		return json.Unmarshal(resp.Result, out)
	}
	return nil
}

func call[T any](c *Client, ctx context.Context, method string, p map[string]any) (T, error) {
	var out T
	err := c.Call(ctx, method, p, &out)
	return out, err
}

func opt(p map[string]any, kv ...any) map[string]any {
	for i := 0; i+1 < len(kv); i += 2 {
		switch v := kv[i+1].(type) {
		case string:
			if v != "" {
				p[kv[i].(string)] = v
			}
		case map[string]string:
			if len(v) > 0 {
				p[kv[i].(string)] = v
			}
		case int:
			if v > 0 {
				p[kv[i].(string)] = v
			}
		case int64:
			if v > 0 {
				p[kv[i].(string)] = v
			}
		case float64:
			if v > 0 {
				p[kv[i].(string)] = v
			}
		}
	}
	return p
}

type Agent struct {
	Name           string `json:"name"`
	Agent          string `json:"agent"`
	Status         string `json:"agent_status"`
	WorkspaceID    string `json:"workspace_id"`
	TabID          string `json:"tab_id"`
	PaneID         string `json:"pane_id"`
	TerminalID     string `json:"terminal_id"`
	Title          string `json:"terminal_title_stripped"`
	StateChangeSeq uint64 `json:"state_change_seq"`
	Cwd            string `json:"cwd"`
	AgentSession   *struct {
		Value string `json:"value"`
	} `json:"agent_session"`
	LaunchPending bool `json:"launch_pending"`
}

type Pane struct {
	PaneID        string `json:"pane_id"`
	WorkspaceID   string `json:"workspace_id"`
	TabID         string `json:"tab_id"`
	Cwd           string `json:"cwd"`
	ForegroundCwd string `json:"foreground_cwd"`
	TerminalID    string `json:"terminal_id"`
	AgentStatus   string `json:"agent_status"`
	Label         string `json:"label"`
}

type Tab struct {
	TabID       string `json:"tab_id"`
	WorkspaceID string `json:"workspace_id"`
	Label       string `json:"label"`
	PaneCount   int    `json:"pane_count"`
}

type Rect struct{ X, Y, Width, Height int }
type LayoutPane struct {
	PaneID string `json:"pane_id"`
	Rect   Rect   `json:"rect"`
}
type Layout struct {
	TabID string       `json:"tab_id"`
	Panes []LayoutPane `json:"panes"`
}

type readRes struct {
	Read struct {
		Text string `json:"text"`
	} `json:"read"`
}

func (c *Client) AgentList(ctx context.Context) ([]Agent, error) {
	r, err := call[struct{ Agents []Agent }](c, ctx, "agent.list", nil)
	return r.Agents, err
}
func (c *Client) AgentGet(ctx context.Context, target string) (Agent, error) {
	r, err := call[struct{ Agent Agent }](c, ctx, "agent.get", map[string]any{"target": target})
	return r.Agent, err
}
func (c *Client) AgentStart(ctx context.Context, name, kind, paneID string, args []string, timeout time.Duration) error {
	if args == nil {
		args = []string{} // herdr rejects "args":null
	}
	return c.Call(ctx, "agent.start", opt(map[string]any{"name": name, "kind": kind, "pane_id": paneID, "args": args}, "timeout_ms", timeout.Milliseconds()), nil)
}
func (c *Client) AgentPrompt(ctx context.Context, target, text string) error {
	return c.Call(ctx, "agent.prompt", map[string]any{"target": target, "text": text}, nil)
}
func (c *Client) AgentSendKeys(ctx context.Context, target string, keys []string) error {
	return c.Call(ctx, "agent.send_keys", map[string]any{"target": target, "keys": keys}, nil)
}
func (c *Client) AgentRename(ctx context.Context, target, name string) error {
	return c.Call(ctx, "agent.rename", map[string]any{"target": target, "name": name}, nil)
}
func (c *Client) PaneRead(ctx context.Context, paneID string, lines int) (string, error) {
	r, err := call[readRes](c, ctx, "pane.read", opt(map[string]any{"pane_id": paneID, "source": "recent_unwrapped"}, "lines", lines))
	return r.Read.Text, err
}
func (c *Client) PaneVisible(ctx context.Context, paneID string) (string, error) {
	r, err := call[readRes](c, ctx, "pane.read", map[string]any{"pane_id": paneID, "source": "visible"})
	return r.Read.Text, err
}

// ScreenTail returns the last n non-blank lines of a pane's screen.
func ScreenTail(s string, n int) string {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, strings.TrimRight(l, " "))
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
func (c *Client) PaneVisibleANSI(ctx context.Context, paneID string) (string, error) {
	r, err := call[readRes](c, ctx, "pane.read", map[string]any{"pane_id": paneID, "source": "visible", "format": "ansi", "strip_ansi": false})
	return r.Read.Text, err
}
func (c *Client) PaneShellPID(ctx context.Context, paneID string) (int, error) {
	r, err := call[struct {
		ProcessInfo struct {
			ShellPID int `json:"shell_pid"`
		} `json:"process_info"`
	}](c, ctx, "pane.process_info", map[string]any{"pane_id": paneID})
	return r.ProcessInfo.ShellPID, err
}
func (c *Client) PaneGet(ctx context.Context, paneID string) (Pane, error) {
	r, err := call[struct{ Pane Pane }](c, ctx, "pane.get", map[string]any{"pane_id": paneID})
	return r.Pane, err
}
func (c *Client) PaneList(ctx context.Context, ws string) ([]Pane, error) {
	r, err := call[struct{ Panes []Pane }](c, ctx, "pane.list", opt(map[string]any{}, "workspace_id", ws))
	return r.Panes, err
}
func (c *Client) PaneSplit(ctx context.Context, target, dir, cwd string, env map[string]string, ratio float64) (Pane, error) {
	r, err := call[struct{ Pane Pane }](c, ctx, "pane.split", opt(map[string]any{"target_pane_id": target, "direction": dir, "focus": false}, "cwd", cwd, "env", env, "ratio", ratio))
	return r.Pane, err
}
func (c *Client) PaneLayout(ctx context.Context, paneID string) (Layout, error) {
	r, err := call[struct{ Layout Layout }](c, ctx, "pane.layout", map[string]any{"pane_id": paneID})
	return r.Layout, err
}
func (c *Client) PaneClose(ctx context.Context, paneID string) error {
	return c.Call(ctx, "pane.close", map[string]any{"pane_id": paneID}, nil)
}
func (c *Client) PaneRun(ctx context.Context, paneID, command string) error {
	return c.Call(ctx, "pane.send_input", map[string]any{"pane_id": paneID, "text": command, "keys": []string{"enter"}}, nil)
}
func (c *Client) PaneSendKeys(ctx context.Context, paneID string, keys []string) error {
	return c.Call(ctx, "pane.send_keys", map[string]any{"pane_id": paneID, "keys": keys}, nil)
}
func (c *Client) PaneRename(ctx context.Context, paneID, label string) error {
	return c.Call(ctx, "pane.rename", map[string]any{"pane_id": paneID, "label": label}, nil)
}
func (c *Client) TabCreate(ctx context.Context, ws, label, cwd string, env map[string]string) (Tab, Pane, error) {
	r, err := call[struct {
		Tab      Tab  `json:"tab"`
		RootPane Pane `json:"root_pane"`
	}](c, ctx, "tab.create", opt(map[string]any{"focus": false}, "workspace_id", ws, "label", label, "cwd", cwd, "env", env))
	return r.Tab, r.RootPane, err
}
func (c *Client) TabList(ctx context.Context, ws string) ([]Tab, error) {
	r, err := call[struct{ Tabs []Tab }](c, ctx, "tab.list", opt(map[string]any{}, "workspace_id", ws))
	return r.Tabs, err
}
func (c *Client) Notify(ctx context.Context, title, body, sound string) error {
	r, err := call[struct {
		Shown  *bool  `json:"shown"`
		Reason string `json:"reason"`
	}](c, ctx, "notification.show", opt(map[string]any{"title": title}, "body", body, "sound", sound))
	if err == nil && r.Shown != nil && !*r.Shown {
		return fmt.Errorf("herdr notification not shown: %s", r.Reason)
	}
	return err
}
