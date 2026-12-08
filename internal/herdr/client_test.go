package herdr

import (
	"bufio"
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A request that cannot be encoded fails at once instead of waiting for an
// answer to nothing.
func TestCallFailsOnParamsItCannotEncode(t *testing.T) {
	dir, err := os.MkdirTemp("", "hc") // short: a unix socket path is limited
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", filepath.Join(dir, "h.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) { // answers a line, never an empty request
				defer c.Close()
				if line, _ := bufio.NewReader(c).ReadBytes('\n'); len(line) > 1 {
					_, _ = c.Write([]byte(`{"id":"1","result":{}}` + "\n"))
				}
			}(c)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	err = New(filepath.Join(dir, "h.sock")).Call(ctx, "x", map[string]any{"bad": make(chan int)}, nil)
	if err == nil || ctx.Err() != nil {
		t.Fatalf("Call = %v after %v, want an encoding error at once", err, time.Since(start))
	}
}
