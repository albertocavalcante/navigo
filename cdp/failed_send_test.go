package cdp

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/albertocavalcante/navigo/internal/ws"
)

// failingTransport follows the Transport contract: the send it is told to fail
// leaves it unusable, so it closes and Read reports why.
type failingTransport struct {
	sent   chan struct{}
	broken chan struct{}
	sends  int
	err    error
}

func (f *failingTransport) Send(context.Context, []byte) error {
	f.sends++
	if f.sends == 1 {
		f.sent <- struct{}{}
		return nil
	}

	close(f.broken)

	return f.err
}

func (f *failingTransport) Read(ctx context.Context) ([]byte, error) {
	select {
	case <-f.broken:
		return nil, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (f *failingTransport) Close() error { return nil }

func TestFailedSendFailsPendingCommands(t *testing.T) {
	t.Parallel()

	boom := errors.New("cut mid-frame")
	transport := &failingTransport{sent: make(chan struct{}, 1), broken: make(chan struct{}), err: boom}
	conn := NewConn(transport)
	go func() { _ = conn.Run(t.Context()) }()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	pending := make(chan error, 1)
	go func() { pending <- conn.RootSession().Call(ctx, "First.pending", nil, nil) }()
	<-transport.sent

	if err := conn.RootSession().Call(ctx, "Second.fails", nil, nil); !errors.Is(err, boom) {
		t.Fatalf("failing Call() error = %v, want %v", err, boom)
	}

	if err := <-pending; !errors.Is(err, boom) {
		t.Fatalf("pending Call() error = %v, want %v", err, boom)
	}
}

// The same with the real WebSocket transport: a command whose send times out
// mid-frame must end the connection, failing the commands already waiting.
func TestSendTimeoutOverWebSocketFailsPendingCommands(t *testing.T) {
	t.Parallel()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	release := make(chan struct{})
	t.Cleanup(func() {
		close(release)
		_ = listener.Close()
	})

	// The peer upgrades, then never reads again, so a large send stalls.
	go func() {
		server, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = server.Close() }()

		req, readErr := http.ReadRequest(bufio.NewReader(server))
		if readErr != nil {
			return
		}
		_, _ = io.WriteString(server, upgradeResponse(req.Header.Get("Sec-WebSocket-Key")))
		<-release
	}()

	transport, err := ws.Dial(t.Context(), "ws://"+listener.Addr().String()+"/devtools")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = transport.Close() })

	conn := NewConn(transport)
	go func() { _ = conn.Run(t.Context()) }()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	pending := make(chan error, 1)
	go func() { pending <- conn.RootSession().Call(ctx, "First.pending", nil, nil) }()
	for pendingCount(conn) == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // let the small command reach the socket

	short, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()

	big := map[string]string{"source": strings.Repeat("a", 16<<20)}
	if err := conn.RootSession().Call(short, "Second.times_out", big, nil); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("large Call() error = %v, want a write timeout", err)
	}

	if err := <-pending; !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("pending Call() error = %v, want the send failure", err)
	}
}

func pendingCount(c *Conn) int {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()

	return len(c.pending)
}

func upgradeResponse(key string) string {
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))

	return "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " +
		base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n"
}
