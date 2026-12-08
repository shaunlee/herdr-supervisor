// Package ipc is the line-delimited JSON protocol between `sup` CLI calls and the daemon.
package ipc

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
	"syscall"
	"time"
)

var (
	readerPool = sync.Pool{New: func() any { return bufio.NewReaderSize(nil, 8192) }}
	bufPool    = sync.Pool{New: func() any { return new(bytes.Buffer) }}
)

func readLine(c net.Conn) ([]byte, error) {
	r := readerPool.Get().(*bufio.Reader)
	r.Reset(c)
	line, err := r.ReadBytes('\n')
	r.Reset(nil)
	readerPool.Put(r)
	return line, err
}

func writeJSONLine(c net.Conn, v any) error {
	buf := bufPool.Get().(*bytes.Buffer)
	buf.Reset()
	err := json.NewEncoder(buf).Encode(v)
	if err == nil {
		_, err = c.Write(buf.Bytes())
	}
	if buf.Cap() <= 64<<10 {
		bufPool.Put(buf)
	}
	return err
}

type Request struct {
	Cmd   string   `json:"cmd"`
	Agent string   `json:"agent,omitempty"` // caller identity (SUP_AGENT) or target agent
	Event string   `json:"event,omitempty"`
	PR    int      `json:"pr,omitempty"`
	Text  string   `json:"text,omitempty"`
	ID    int      `json:"id,omitempty"`
	Key   string   `json:"key,omitempty"`
	Role  string   `json:"role,omitempty"`
	Issue string   `json:"issue,omitempty"`
	Keys  []string `json:"keys,omitempty"`
	Lines int      `json:"lines,omitempty"`
	Keep  bool     `json:"keep,omitempty"`
	Again bool     `json:"again,omitempty"` // sup pick --again
	// Caller and Token identify the process making the request: a worker's
	// SUP_AGENT and SUP_TOKEN (empty for the coordinator and humans).
	Caller string `json:"caller,omitempty"`
	Token  string `json:"token,omitempty"`
}

type Response struct {
	OK    bool            `json:"ok"`
	Text  string          `json:"text,omitempty"`
	Data  json.RawMessage `json:"data,omitempty"`
	Error string          `json:"error,omitempty"`
}

type Handler func(ctx context.Context, r Request) Response

// Serve listens on a unix socket until ctx is done.
func Serve(ctx context.Context, path string, h Handler) error {
	ln, err := Listen(path)
	if err != nil {
		return err
	}
	return ServeListener(ctx, ln, path, h)
}

// Listen binds the control socket. It fails if another daemon answers on it.
// Callers that must not run twice should hold the daemon lock (see Lock)
// first: ping-then-listen alone is racy.
func Listen(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if Ping(path) == nil {
		return nil, fmt.Errorf("a supervisor daemon is already running on %s", path)
	}
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(path, 0o600)
	return ln, nil
}

// ErrLocked means another daemon holds the lock.
var ErrLocked = errors.New("another supervisor daemon is already running for this repo")

// LockEnv carries the lock's fd across a hot-upgrade re-exec, so the lock is
// held without a gap (another daemon could start in one).
const LockEnv = "SUP_LOCK_FD"

// Lock takes the exclusive per-repo daemon lock (path+".lock") for the life
// of the process. After a re-exec it adopts the lock the old image passed in
// LockEnv. The file is close-on-exec unless KeepAcrossExec is called.
func Lock(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if f := inheritLock(path); f != nil {
		inherited = true
		return f, nil
	}
	f, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return f, nil
}

// inherited records whether Lock adopted a handed-over fd (for the log).
var inherited bool

// Inherited reports whether the last Lock call adopted the lock from the
// process image this one replaced, instead of taking it again.
func Inherited() bool { return inherited }

// inheritLock adopts the lock fd named in LockEnv if it is the lock file of
// path and still locked by this process (the same open file description:
// flock succeeds again). Anything else is ignored, never closed.
func inheritLock(path string) *os.File {
	v := os.Getenv(LockEnv)
	os.Unsetenv(LockEnv) // not for child processes
	fd, err := strconv.Atoi(v)
	if err != nil || fd < 3 {
		return nil
	}
	var st syscall.Stat_t
	if syscall.Fstat(fd, &st) != nil {
		return nil
	}
	want, err := os.Stat(path + ".lock")
	if err != nil {
		return nil
	}
	ws, ok := want.Sys().(*syscall.Stat_t)
	if !ok || ws.Ino != st.Ino || ws.Dev != st.Dev {
		return nil
	}
	if syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return nil
	}
	syscall.CloseOnExec(fd)
	return os.NewFile(uintptr(fd), path+".lock")
}

// KeepAcrossExec makes the lock survive the next exec and returns the
// environment entry that tells the new image where it is.
func KeepAcrossExec(f *os.File) (string, error) {
	fd := int(f.Fd())
	if _, _, e := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_SETFD, 0); e != 0 {
		return "", e
	}
	return LockEnv + "=" + strconv.Itoa(fd), nil
}

// ServeListener serves requests on ln until ctx ends.
func ServeListener(ctx context.Context, ln net.Listener, path string, h Handler) error {
	go func() {
		<-ctx.Done()
		ln.Close()
		os.Remove(path)
	}()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go func(c net.Conn) {
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(5 * time.Minute))
			line, err := readLine(c)
			if err != nil && len(line) == 0 {
				return
			}
			var req Request
			var resp Response
			if err := json.Unmarshal(line, &req); err != nil {
				resp = Response{Error: "bad request: " + err.Error()}
			} else {
				resp = h(ctx, req)
			}
			_ = writeJSONLine(c, resp)
		}(c)
	}
}

// Call sends one request to the daemon.
func Call(path string, req Request, timeout time.Duration) (Response, error) {
	c, err := net.DialTimeout("unix", path, 3*time.Second)
	if err != nil {
		return Response{}, fmt.Errorf("supervisor daemon not reachable at %s (run `sup start` or `sup daemon`): %w", path, err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(timeout))
	if err := writeJSONLine(c, req); err != nil {
		return Response{}, err
	}
	line, err := readLine(c)
	if err != nil && len(line) == 0 {
		return Response{}, err
	}
	var resp Response
	if err := json.Unmarshal(line, &resp); err != nil {
		return Response{}, err
	}
	if !resp.OK && resp.Error != "" {
		return resp, errors.New(resp.Error)
	}
	return resp, nil
}

func Ping(path string) error {
	_, err := Call(path, Request{Cmd: "ping"}, 3*time.Second)
	return err
}
