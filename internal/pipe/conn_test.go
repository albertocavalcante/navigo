//go:build !windows

// Anonymous pipes on Windows take no deadlines, so Conn refuses them there.

package pipe

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"
	"time"
)

// newTestConn returns a Conn and the browser's ends of its two pipes.
func newTestConn(t *testing.T, maxMessage int64) (conn *Conn, fromConn, toConn *os.File) {
	t.Helper()
	fromConn, connOut, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe() error = %v", err)
	}
	connIn, toConn, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe() error = %v", err)
	}
	conn, err = New(connIn, connOut, maxMessage)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		_ = fromConn.Close()
		_ = toConn.Close()
	})
	return conn, fromConn, toConn
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func write(t *testing.T, w io.Writer, data string) {
	t.Helper()
	if _, err := io.WriteString(w, data); err != nil {
		t.Errorf("WriteString() error = %v", err)
	}
}

func requireRead(t *testing.T, conn *Conn, want string) {
	t.Helper()
	got, err := conn.Read(testContext(t))
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if string(got) != want {
		t.Fatalf("Read() = %d bytes %.40q, want %d bytes %.40q", len(got), got, len(want), want)
	}
}

func TestSendEndsMessageWithNUL(t *testing.T) {
	conn, fromConn, _ := newTestConn(t, 0)
	for _, message := range []string{`{"id":1}`, `{"id":2}`} {
		if err := conn.Send(testContext(t), []byte(message)); err != nil {
			t.Fatalf("Send() error = %v", err)
		}
	}
	reader := bufio.NewReader(fromConn)
	for _, want := range []string{"{\"id\":1}\x00", "{\"id\":2}\x00"} {
		if got, err := reader.ReadString(0); err != nil || got != want {
			t.Fatalf("ReadString() = (%q, %v), want %q", got, err, want)
		}
	}
}

func TestReadSeparatesMessagesSentTogether(t *testing.T) {
	conn, _, toConn := newTestConn(t, 0)
	write(t, toConn, "one\x00two\x00")
	requireRead(t, conn, "one")
	requireRead(t, conn, "two")
}

func TestReadJoinsAMessageSplitOverReads(t *testing.T) {
	conn, _, toConn := newTestConn(t, 0)
	go func() {
		for _, part := range []string{`{"me`, `thod":`, `"x"}`, "\x00next\x00"} {
			write(t, toConn, part)
			time.Sleep(20 * time.Millisecond)
		}
	}()
	requireRead(t, conn, `{"method":"x"}`)
	requireRead(t, conn, "next")
}

func TestLargeMessagesBothWays(t *testing.T) {
	conn, fromConn, toConn := newTestConn(t, 0)
	large := bytes.Repeat([]byte("a"), 8<<20)

	go write(t, toConn, string(large)+"\x00")
	requireRead(t, conn, string(large))

	received := make(chan []byte, 1)
	go func() {
		data, _ := bufio.NewReader(fromConn).ReadBytes(0)
		received <- data
	}()
	if err := conn.Send(testContext(t), large); err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	if got := <-received; !bytes.Equal(got, append(bytes.Clone(large), 0)) {
		t.Fatalf("peer received %d bytes, want %d and a NUL", len(got), len(large))
	}
}

func TestReadRefusesAMessageAboveTheLimit(t *testing.T) {
	for _, tc := range []struct{ name, data string }{
		{name: "ended", data: "123456789\x00"},
		{name: "never ended", data: string(bytes.Repeat([]byte("a"), 200<<10))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, _, toConn := newTestConn(t, 8)
			go func() { _, _ = io.WriteString(toConn, tc.data) }()
			for range 2 {
				if _, err := conn.Read(testContext(t)); !errors.Is(err, ErrMessageTooLarge) {
					t.Fatalf("Read() error = %v, want ErrMessageTooLarge", err)
				}
			}
		})
	}
}

func TestMessageAtTheLimit(t *testing.T) {
	conn, _, toConn := newTestConn(t, 8)
	write(t, toConn, "12345678\x00")
	requireRead(t, conn, "12345678")
	if err := conn.Send(testContext(t), []byte("12345678")); err != nil {
		t.Fatalf("Send() error = %v", err)
	}
}

// A refused message never reaches the pipe, so the stream stays usable.
func TestSendRefusesWhatItCannotFrame(t *testing.T) {
	conn, fromConn, _ := newTestConn(t, 8)
	if err := conn.Send(testContext(t), []byte("123456789")); !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("Send() error = %v, want ErrMessageTooLarge", err)
	}
	if err := conn.Send(testContext(t), []byte("a\x00b")); err == nil {
		t.Fatal("Send() of a NUL byte error = nil")
	}
	if err := conn.Send(testContext(t), []byte("ok")); err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	if got, err := bufio.NewReader(fromConn).ReadString(0); err != nil || got != "ok\x00" {
		t.Fatalf("peer read (%q, %v), want only ok", got, err)
	}
}

func TestPeerClosing(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		want       error
	}{
		{name: "between messages", data: "", want: io.EOF},
		{name: "in the middle of a message", data: `{"id":`, want: io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, fromConn, toConn := newTestConn(t, 0)
			write(t, toConn, "whole\x00"+tc.data)
			_ = toConn.Close()
			requireRead(t, conn, "whole")
			for range 2 {
				_, err := conn.Read(testContext(t))
				if !errors.Is(err, tc.want) {
					t.Fatalf("Read() error = %v, want %v", err, tc.want)
				}
			}
			// The connection closed itself, so the peer sees the end as well.
			if _, err := fromConn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Fatalf("peer Read() error = %v, want io.EOF", err)
			}
		})
	}
}

func TestReadHonoursContextAndKeepsThePartialMessage(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  func(context.Context) (context.Context, context.CancelFunc)
		want error
	}{
		{name: "deadline", want: context.DeadlineExceeded, ctx: func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, 50*time.Millisecond)
		}},
		{name: "cancel", want: context.Canceled, ctx: func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			time.AfterFunc(50*time.Millisecond, cancel)
			return ctx, cancel
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, _, toConn := newTestConn(t, 0)
			write(t, toConn, "hal")
			ctx, cancel := tc.ctx(t.Context())
			defer cancel()
			if _, err := conn.Read(ctx); !errors.Is(err, tc.want) {
				t.Fatalf("Read() error = %v, want %v", err, tc.want)
			}
			write(t, toConn, "f\x00")
			requireRead(t, conn, "half")
		})
	}
}

func TestSendWithEndedContextLeavesTheStreamUsable(t *testing.T) {
	conn, fromConn, _ := newTestConn(t, 0)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := conn.Send(ctx, []byte("no")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Send() error = %v, want context.Canceled", err)
	}
	if err := conn.Send(testContext(t), []byte("yes")); err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	if got, err := bufio.NewReader(fromConn).ReadString(0); err != nil || got != "yes\x00" {
		t.Fatalf("peer read (%q, %v), want only yes", got, err)
	}
}

// The peer reads nothing, so the pipe fills and the write is cut off part way.
func TestFailedSendMakesReadFail(t *testing.T) {
	conn, fromConn, _ := newTestConn(t, 0)
	readErr := make(chan error, 1)
	// No deadline: only the failed Send may end this Read.
	go func() {
		_, err := conn.Read(context.Background())
		readErr <- err
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	large := bytes.Repeat([]byte("a"), 8<<20)
	if err := conn.Send(ctx, large); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Send() error = %v, want context.DeadlineExceeded", err)
	}
	select {
	case err := <-readErr:
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) {
			t.Fatalf("Read() error = %v, want the send failure", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Read() did not fail after the failed Send")
	}
	if err := fromConn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline() error = %v", err)
	}
	if _, err := io.Copy(io.Discard, fromConn); err != nil {
		t.Fatalf("peer did not see the end of the stream: %v", err)
	}
	if err := conn.Send(testContext(t), []byte("later")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Send() after a failed send error = %v, want the first failure", err)
	}
}

// Contexts that end at any moment around a small write, which the pipe takes
// whole or not at all, must not close a connection whose peer keeps reading.
func TestCancelledSendsLeaveAHealthyConnectionOpen(t *testing.T) {
	conn, fromConn, _ := newTestConn(t, 0)
	const message = `{"id":1,"method":"Runtime.evaluate"}`
	peer := make(chan error, 1)
	go func() {
		reader := bufio.NewReader(fromConn)
		for {
			got, err := reader.ReadString(0)
			switch {
			case err != nil:
				peer <- fmt.Errorf("read: %w", err)
				return
			case got == "last\x00":
				peer <- nil
				return
			case got != message+"\x00":
				peer <- fmt.Errorf("broken message %q", got)
				return
			}
		}
	}()

	var senders sync.WaitGroup
	for range 16 {
		senders.Add(1)
		go func() {
			defer senders.Done()
			for i := range 1500 {
				ctx, cancel := context.WithTimeout(t.Context(), time.Duration(i%60)*10*time.Microsecond)
				err := conn.Send(ctx, []byte(message))
				cancel()
				if err != nil && !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("Send() error = %v", err)
					return
				}
			}
		}()
	}
	senders.Wait()

	if err := conn.Send(testContext(t), []byte("last")); err != nil {
		t.Fatalf("Send() after the storm error = %v", err)
	}
	if err := <-peer; err != nil {
		t.Fatalf("peer %v", err)
	}
}

// A context that ends while a large message is going into the pipe must not
// cost a connection whose peer is still reading.
func TestContextEndingMidWriteLeavesASlowPeerConnected(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  func(context.Context) (context.Context, context.CancelFunc)
	}{
		{name: "cancel", ctx: func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			time.AfterFunc(20*time.Millisecond, cancel)
			return ctx, cancel
		}},
		{name: "deadline", ctx: func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, 20*time.Millisecond)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, fromConn, _ := newTestConn(t, 0)
			large := bytes.Repeat([]byte("a"), 1<<20)

			received := make(chan []byte, 1)
			go func() {
				var all []byte
				chunk := make([]byte, 16<<10)
				for !bytes.HasSuffix(all, []byte("next\x00")) {
					n, err := fromConn.Read(chunk)
					if err != nil {
						break
					}
					all = append(all, chunk[:n]...)
					time.Sleep(2 * time.Millisecond) // over 100ms for the message
				}
				received <- all
			}()

			ctx, cancel := tc.ctx(t.Context())
			defer cancel()
			if err := conn.Send(ctx, large); err != nil {
				t.Fatalf("Send() error = %v, want the message written", err)
			}
			if ctx.Err() == nil {
				t.Fatal("the write ended before its context, so nothing was tested")
			}
			if err := conn.Send(testContext(t), []byte("next")); err != nil {
				t.Fatalf("next Send() error = %v", err)
			}
			want := append(bytes.Clone(large), "\x00next\x00"...)
			if got := <-received; !bytes.Equal(got, want) {
				t.Fatalf("peer received %d bytes, want %d in two whole messages", len(got), len(want))
			}
		})
	}
}

// With the pipe already full nothing of the message gets in, so the stream is
// intact however long the peer stays away.
func TestSendThatWritesNothingLeavesTheConnectionOpen(t *testing.T) {
	conn, fromConn, _ := newTestConn(t, 0)
	if err := conn.out.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatalf("SetWriteDeadline() error = %v", err)
	}
	filled, err := conn.out.Write(make([]byte, 8<<20))
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("filling the pipe: %v", err)
	}
	if err := conn.out.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatalf("SetWriteDeadline() error = %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := conn.Send(ctx, []byte("no")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Send() error = %v, want context.DeadlineExceeded", err)
	}

	reader := bufio.NewReader(fromConn)
	if _, err := reader.Discard(filled); err != nil {
		t.Fatalf("Discard() error = %v", err)
	}
	if err := conn.Send(testContext(t), []byte("yes")); err != nil {
		t.Fatalf("next Send() error = %v", err)
	}
	if got, err := reader.ReadString(0); err != nil || got != "yes\x00" {
		t.Fatalf("peer read (%q, %v), want only yes", got, err)
	}
}

// A sender waiting for another to finish must still notice its context.
func TestQueuedSendHonoursContext(t *testing.T) {
	conn, _, _ := newTestConn(t, 0)
	first := make(chan error, 1)
	go func() { first <- conn.Send(context.Background(), bytes.Repeat([]byte("a"), 8<<20)) }()
	time.Sleep(50 * time.Millisecond)

	queued := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		queued <- conn.Send(ctx, []byte("b"))
	}()
	select {
	case err := <-queued:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("queued Send() error = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queued Send() ignored its context")
	}
	select {
	case err := <-first:
		t.Fatalf("the first Send() ended early: %v", err)
	default:
	}
	_ = conn.Close()
	if err := <-first; err == nil {
		t.Fatal("blocked Send() after Close error = nil")
	}
}

// A message already buffered is not handed out once the connection is closed.
func TestReadAfterCloseDropsBufferedMessages(t *testing.T) {
	conn, _, toConn := newTestConn(t, 0)
	write(t, toConn, "one\x00two\x00")
	requireRead(t, conn, "one")
	_ = conn.Close()
	if got, err := conn.Read(testContext(t)); !errors.Is(err, io.EOF) {
		t.Fatalf("Read() = (%q, %v), want the closed error", got, err)
	}
}

func TestCloseUnblocksRead(t *testing.T) {
	conn, _, _ := newTestConn(t, 0)
	readErr := make(chan error, 1)
	go func() {
		_, err := conn.Read(context.Background())
		readErr <- err
	}()
	time.Sleep(50 * time.Millisecond)
	if err := conn.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	select {
	case err := <-readErr:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("Read() error = %v, want one matching io.EOF", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close() did not unblock Read()")
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
}

func TestNewRefusesFilesWithoutDeadlines(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "plain")
	if err != nil {
		t.Fatalf("CreateTemp() error = %v", err)
	}
	defer func() { _ = file.Close() }()
	if _, err := New(file, file, 0); err == nil {
		t.Fatal("New() over a plain file error = nil")
	}
}
