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
	"sync"
	"sync/atomic"
	"time"
)

// Error is a herdr API error response.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return "herdr " + e.Code + ": " + e.Message }

// IsCode reports whether err is a herdr API error with the given code.
func IsCode(err error, code string) bool {
	var he *Error
	return errors.As(err, &he) && he.Code == code
}

// Client talks to one herdr server.
type Client struct {
	Socket string
	seq    atomic.Uint64
}

// DefaultSocket resolves the socket from HERDR_SOCKET_PATH or the default session.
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

type response struct {
	ID     string          `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *Error          `json:"error"`
}

var (
	readerPool = sync.Pool{New: func() any { return bufio.NewReaderSize(nil, 8192) }}
	bufPool    = sync.Pool{New: func() any { return new(bytes.Buffer) }}
	emptyMap   = map[string]any{}
)

// Call performs one request on a fresh connection and decodes the result into out.
func (c *Client) Call(ctx context.Context, method string, params any, out any) error {
	if params == nil {
		params = emptyMap
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.Socket)
	if err != nil {
		return fmt.Errorf("herdr dial %s: %w", c.Socket, err)
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(5 * time.Minute))
	}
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
	var resp response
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

// ---- types ----

type Agent struct {
	Name           string `json:"name"`
	Agent          string `json:"agent"`
	Status         string `json:"agent_status"`
	WorkspaceID    string `json:"workspace_id"`
	TabID          string `json:"tab_id"`
	PaneID         string `json:"pane_id"`
	TerminalID     string `json:"terminal_id"` // the terminal in the pane: pane ids are reused, this is not
	Title          string `json:"terminal_title_stripped"`
	StateChangeSeq uint64 `json:"state_change_seq"`
	Cwd            string `json:"cwd"`
	AgentSession   *struct {
		Value string `json:"value"`
	} `json:"agent_session"`
	// LaunchPending: agent.start was accepted but the agent is not up yet
	// (e.g. the pane's shell was still starting). It cannot take prompts.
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
}

type Tab struct {
	TabID       string `json:"tab_id"`
	WorkspaceID string `json:"workspace_id"`
	Label       string `json:"label"`
	PaneCount   int    `json:"pane_count"`
}

type Rect struct {
	X, Y, Width, Height int
}

type LayoutPane struct {
	PaneID string `json:"pane_id"`
	Rect   Rect   `json:"rect"`
}

type Layout struct {
	TabID string       `json:"tab_id"`
	Panes []LayoutPane `json:"panes"`
}

// ---- methods ----

func (c *Client) AgentList(ctx context.Context) ([]Agent, error) {
	var out struct {
		Agents []Agent `json:"agents"`
	}
	err := c.Call(ctx, "agent.list", nil, &out)
	return out.Agents, err
}

func (c *Client) AgentGet(ctx context.Context, target string) (Agent, error) {
	var out struct {
		Agent Agent `json:"agent"`
	}
	err := c.Call(ctx, "agent.get", map[string]any{"target": target}, &out)
	return out.Agent, err
}

func (c *Client) AgentStart(ctx context.Context, name, kind, paneID string, args []string, timeout time.Duration) error {
	p := map[string]any{"name": name, "kind": kind, "pane_id": paneID, "args": args}
	if timeout > 0 {
		p["timeout_ms"] = timeout.Milliseconds()
	}
	return c.Call(ctx, "agent.start", p, nil)
}

// AgentPrompt submits text to an agent without waiting for the turn.
func (c *Client) AgentPrompt(ctx context.Context, target, text string) error {
	return c.Call(ctx, "agent.prompt", map[string]any{"target": target, "text": text}, nil)
}

func (c *Client) AgentSendKeys(ctx context.Context, target string, keys []string) error {
	return c.Call(ctx, "agent.send_keys", map[string]any{"target": target, "keys": keys}, nil)
}

func (c *Client) AgentRename(ctx context.Context, target, name string) error {
	return c.Call(ctx, "agent.rename", map[string]any{"target": target, "name": name}, nil)
}

type readResult struct {
	Read struct {
		Text     string `json:"text"`
		Revision uint64 `json:"revision"`
	} `json:"read"`
}

// PaneRead returns recent unwrapped text of a pane.
func (c *Client) PaneRead(ctx context.Context, paneID string, lines int) (string, error) {
	var out readResult
	p := map[string]any{"pane_id": paneID, "source": "recent_unwrapped"}
	if lines > 0 {
		p["lines"] = lines
	}
	err := c.Call(ctx, "pane.read", p, &out)
	return out.Read.Text, err
}

// PaneVisible returns the currently rendered viewport of a pane.
func (c *Client) PaneVisible(ctx context.Context, paneID string) (string, error) {
	var out readResult
	err := c.Call(ctx, "pane.read", map[string]any{"pane_id": paneID, "source": "visible"}, &out)
	return out.Read.Text, err
}

// PaneVisibleANSI returns the viewport with SGR styling (to tell dim ghost text from input).
func (c *Client) PaneVisibleANSI(ctx context.Context, paneID string) (string, error) {
	var out readResult
	err := c.Call(ctx, "pane.read", map[string]any{"pane_id": paneID, "source": "visible", "format": "ansi", "strip_ansi": false}, &out)
	return out.Read.Text, err
}

// PaneShellPID returns the pid of the pane's shell (root of its process tree).
func (c *Client) PaneShellPID(ctx context.Context, paneID string) (int, error) {
	var out struct {
		ProcessInfo struct {
			ShellPID int `json:"shell_pid"`
		} `json:"process_info"`
	}
	err := c.Call(ctx, "pane.process_info", map[string]any{"pane_id": paneID}, &out)
	return out.ProcessInfo.ShellPID, err
}

func (c *Client) PaneGet(ctx context.Context, paneID string) (Pane, error) {
	var out struct {
		Pane Pane `json:"pane"`
	}
	err := c.Call(ctx, "pane.get", map[string]any{"pane_id": paneID}, &out)
	return out.Pane, err
}

func (c *Client) PaneList(ctx context.Context, workspaceID string) ([]Pane, error) {
	var out struct {
		Panes []Pane `json:"panes"`
	}
	p := map[string]any{}
	if workspaceID != "" {
		p["workspace_id"] = workspaceID
	}
	err := c.Call(ctx, "pane.list", p, &out)
	return out.Panes, err
}

func (c *Client) PaneSplit(ctx context.Context, target, direction, cwd string, env map[string]string, ratio float64) (Pane, error) {
	p := map[string]any{"target_pane_id": target, "direction": direction, "focus": false}
	if cwd != "" {
		p["cwd"] = cwd
	}
	if len(env) > 0 {
		p["env"] = env
	}
	if ratio > 0 {
		p["ratio"] = ratio
	}
	var out struct {
		Pane Pane `json:"pane"`
	}
	err := c.Call(ctx, "pane.split", p, &out)
	return out.Pane, err
}

func (c *Client) PaneLayout(ctx context.Context, paneID string) (Layout, error) {
	var out struct {
		Layout Layout `json:"layout"`
	}
	err := c.Call(ctx, "pane.layout", map[string]any{"pane_id": paneID}, &out)
	return out.Layout, err
}

func (c *Client) PaneClose(ctx context.Context, paneID string) error {
	return c.Call(ctx, "pane.close", map[string]any{"pane_id": paneID}, nil)
}

// PaneRun types a command line followed by Enter into a shell pane.
func (c *Client) PaneRun(ctx context.Context, paneID, command string) error {
	return c.Call(ctx, "pane.send_input", map[string]any{"pane_id": paneID, "text": command, "keys": []string{"enter"}}, nil)
}

func (c *Client) PaneSendKeys(ctx context.Context, paneID string, keys []string) error {
	return c.Call(ctx, "pane.send_keys", map[string]any{"pane_id": paneID, "keys": keys}, nil)
}

func (c *Client) PaneRename(ctx context.Context, paneID, label string) error {
	return c.Call(ctx, "pane.rename", map[string]any{"pane_id": paneID, "label": label}, nil)
}

func (c *Client) TabCreate(ctx context.Context, workspaceID, label, cwd string, env map[string]string) (Tab, Pane, error) {
	p := map[string]any{"focus": false}
	if workspaceID != "" {
		p["workspace_id"] = workspaceID
	}
	if label != "" {
		p["label"] = label
	}
	if cwd != "" {
		p["cwd"] = cwd
	}
	if len(env) > 0 {
		p["env"] = env
	}
	var out struct {
		Tab      Tab  `json:"tab"`
		RootPane Pane `json:"root_pane"`
	}
	err := c.Call(ctx, "tab.create", p, &out)
	return out.Tab, out.RootPane, err
}

func (c *Client) TabList(ctx context.Context, workspaceID string) ([]Tab, error) {
	var out struct {
		Tabs []Tab `json:"tabs"`
	}
	p := map[string]any{}
	if workspaceID != "" {
		p["workspace_id"] = workspaceID
	}
	err := c.Call(ctx, "tab.list", p, &out)
	return out.Tabs, err
}

// Notify shows a herdr toast notification. sound: none|done|request.
func (c *Client) Notify(ctx context.Context, title, body, sound string) error {
	p := map[string]any{"title": title}
	if body != "" {
		p["body"] = body
	}
	if sound != "" {
		p["sound"] = sound
	}
	var out struct {
		Shown  *bool  `json:"shown"`
		Reason string `json:"reason"`
	}
	if err := c.Call(ctx, "notification.show", p, &out); err != nil {
		return err
	}
	if out.Shown != nil && !*out.Shown {
		return fmt.Errorf("herdr notification not shown: %s", out.Reason)
	}
	return nil
}
