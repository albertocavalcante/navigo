package pipe

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

// A canceled write on Windows can report 0 bytes although the peer received
// some, so any interrupted write must close the connection.
func TestInterruptedSendClosesTheConnection(t *testing.T) {
	for _, tc := range []struct {
		name  string
		taken int // bytes the peer reads before it stops
	}{
		{name: "the peer took part of the message", taken: 256 << 10},
		{name: "the peer took nothing", taken: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, fromConn, _ := newTestConn(t, 0)
			taken := make(chan error, 1)
			go func() {
				_, err := io.CopyN(io.Discard, fromConn, int64(tc.taken))
				taken <- err
			}()

			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			if err := conn.Send(ctx, make([]byte, 0)); err != nil {
				t.Fatalf("Send() of an empty message error = %v", err)
			}
			large := make([]byte, 8<<20)
			for i := range large {
				large[i] = 'a'
			}
			if err := conn.Send(ctx, large); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Send() error = %v, want context.DeadlineExceeded", err)
			}
			if err := <-taken; err != nil {
				t.Fatalf("peer CopyN() error = %v", err)
			}
			next, cancelNext := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancelNext()
			if err := conn.Send(next, []byte("next")); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("next Send() error = %v, want the first failure", err)
			}
		})
	}
}
