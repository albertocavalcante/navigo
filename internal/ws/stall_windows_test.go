package ws

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"time"
)

// Winsock reports 0 bytes for a canceled send even when the data goes out, so a
// timed out write must end the connection whatever its count says. The peer
// never reads, so sooner or later a frame has to wait and time out.
func TestSendTimeoutWithStalledPeerClosesConn(t *testing.T) {
	t.Parallel()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = listener.Close() }()

	for attempt := range 8 {
		accepted := make(chan net.Conn, 1)
		go func() {
			defer close(accepted)

			peer, acceptErr := listener.Accept()
			if acceptErr == nil {
				accepted <- peer
			}
		}()

		client, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", listener.Addr().String())
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		peer := <-accepted
		if peer == nil {
			t.Fatal("accept failed")
		}

		conn := newConn(client, bufio.NewReader(client), defaultLimits())

		var first error
		payload := make([]byte, 64<<10)
		for sent := 0; first == nil; sent++ {
			if sent == 4096 {
				t.Fatal("no send ever timed out")
			}

			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			first = conn.Send(ctx, payload)
			cancel()
		}

		if !errors.Is(first, os.ErrDeadlineExceeded) {
			t.Errorf("attempt %d: Send() error = %v, want a write timeout", attempt, first)
		}

		second := conn.Send(context.Background(), []byte("x"))
		if second == nil || second.Error() != first.Error() {
			t.Errorf("attempt %d: next Send() error = %v, want %v", attempt, second, first)
		}

		_ = client.Close()
		_ = peer.Close()
	}
}
