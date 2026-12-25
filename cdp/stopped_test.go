package cdp

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

// endedTransport fails its first Read, and accepts every Send without anyone
// left to read the response.
type endedTransport struct {
	payload []byte
	err     error
	sends   int
}

func (e *endedTransport) Send(context.Context, []byte) error {
	e.sends++
	return nil
}

func (e *endedTransport) Read(context.Context) ([]byte, error) { return e.payload, e.err }
func (e *endedTransport) Close() error                         { return nil }

func TestCallAfterRunReturnedFailsAtOnce(t *testing.T) {
	t.Parallel()

	boom := errors.New("read failed")

	tests := []struct {
		name      string
		transport *endedTransport
	}{
		{"read error", &endedTransport{err: boom}},
		{"end of stream", &endedTransport{err: io.EOF}},
		{"invalid message", &endedTransport{payload: []byte("not json")}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			conn := NewConn(tt.transport)
			runErr := conn.Run(t.Context())
			if runErr == nil {
				t.Fatal("Run() = nil, want an error")
			}

			// Both a session that existed and one attached afterwards.
			for _, session := range []*Session{conn.RootSession(), conn.Session("late")} {
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				err := session.Call(ctx, "Page.enable", nil, nil)
				cancel()

				if !errors.Is(err, runErr) {
					t.Errorf("Call() on session %q error = %v, want %v", session.ID(), err, runErr)
				}
			}

			if tt.transport.sends != 0 {
				t.Errorf("transport got %d sends after Run returned", tt.transport.sends)
			}
		})
	}
}
