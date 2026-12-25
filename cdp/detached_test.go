package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

func sentMessage(t *testing.T, transport *fakeTransport) message {
	t.Helper()

	select {
	case sent := <-transport.sends:
		var msg message
		if err := json.Unmarshal(sent, &msg); err != nil {
			t.Fatalf("decode sent message: %v", err)
		}
		return msg
	case <-time.After(3 * time.Second):
		t.Fatal("nothing was sent")
		return message{}
	}
}

func callResult(t *testing.T, result <-chan error) error {
	t.Helper()

	select {
	case err := <-result:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("Call did not return")
		return nil
	}
}

// Chrome answers nothing on a session once it is detached, whether it was
// detached by the client or on Chrome's side.
func TestDetachFailsPendingAndLaterCalls(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		detach func(t *testing.T, conn *Conn, transport *fakeTransport)
	}{
		{"detached event", func(_ *testing.T, _ *Conn, transport *fakeTransport) {
			transport.reads <- []byte(`{"method":"Target.detachedFromTarget","params":{"sessionId":"gone"}}`)
		}},
		{"client detach", func(t *testing.T, conn *Conn, transport *fakeTransport) {
			done := make(chan error, 1)
			go func() {
				done <- conn.RootSession().Call(context.Background(), methodDetachFromTarget,
					map[string]string{"sessionId": "gone"}, nil)
			}()
			transport.reads <- fmt.Appendf(nil, `{"id":%d,"result":{}}`, sentMessage(t, transport).ID)
			if err := callResult(t, done); err != nil {
				t.Fatalf("detach: %v", err)
			}
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			transport := newFakeTransport()
			conn := NewConn(transport)
			runErr := make(chan error, 1)
			go func() { runErr <- conn.Run(context.Background()) }()

			session := conn.Session("gone")
			kept := conn.Session("kept")

			pending := make(chan error, 1)
			go func() { pending <- session.Call(context.Background(), "Page.enable", nil, nil) }()
			sentMessage(t, transport)

			other := make(chan error, 1)
			go func() { other <- kept.Call(context.Background(), "Page.enable", nil, nil) }()
			otherID := sentMessage(t, transport).ID

			tt.detach(t, conn, transport)

			if err := callResult(t, pending); !errors.Is(err, ErrSessionDetached) {
				t.Errorf("pending Call() error = %v, want ErrSessionDetached", err)
			}

			later := make(chan error, 1)
			go func() { later <- session.Call(context.Background(), "Page.enable", nil, nil) }()
			if err := callResult(t, later); !errors.Is(err, ErrSessionDetached) {
				t.Errorf("later Call() error = %v, want ErrSessionDetached", err)
			}
			if n := len(transport.sends); n != 0 {
				t.Errorf("%d commands sent on the detached session", n)
			}

			// Other sessions are untouched.
			transport.reads <- fmt.Appendf(nil, `{"id":%d,"sessionId":"kept","result":{}}`, otherID)
			if err := callResult(t, other); err != nil {
				t.Errorf("other session Call() error = %v", err)
			}

			_ = conn.Close()
			awaitRunEnd(t, runErr)
		})
	}
}
