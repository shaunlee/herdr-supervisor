package herdr

import (
	"bufio"
	"context"
	"net"
	"path/filepath"
	"testing"
)

func BenchmarkHerdrCall(b *testing.B) {
	sock := filepath.Join(b.TempDir(), "herdr.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		b.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				_, _ = r.ReadBytes('\n')
				_, _ = c.Write([]byte(`{"id":"1","result":{"agents":[]}}` + "\n"))
			}(c)
		}
	}()

	cl := New(sock)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := cl.AgentList(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
