//go:build !windows

package pipe

import (
	"bufio"
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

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
