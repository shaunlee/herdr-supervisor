package ipc

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func BenchmarkIPCCall(b *testing.B) {
	sock := filepath.Join(b.TempDir(), "sup.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := Listen(sock)
	if err != nil {
		b.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = ServeListener(ctx, ln, sock, func(_ context.Context, _ Request) Response {
			return Response{OK: true, Text: "pong"}
		})
	}()
	defer func() {
		cancel()
		<-done
	}()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Call(sock, Request{Cmd: "ping"}, 3*time.Second); err != nil {
			b.Fatal(err)
		}
	}
}
