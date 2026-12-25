package cdp

import (
	"context"
	"errors"
	"testing"
	"time"
)

// stallingTransport holds every Send until released, like a socket the peer
// has stopped reading.
type stallingTransport struct {
	sending chan struct{}
	release chan struct{}
}

func (s *stallingTransport) Send(context.Context, []byte) error {
	s.sending <- struct{}{}
	<-s.release
	return nil
}

func (s *stallingTransport) Read(ctx context.Context) ([]byte, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (s *stallingTransport) Close() error { return nil }

func TestQueuedCallHonoursItsContext(t *testing.T) {
	t.Parallel()

	transport := &stallingTransport{sending: make(chan struct{}, 2), release: make(chan struct{})}
	conn := NewConn(transport)

	firstCtx, cancelFirst := context.WithCancel(t.Context())
	first := make(chan error, 1)
	go func() { first <- conn.RootSession().Call(firstCtx, "First.stalls", nil, nil) }()
	<-transport.sending

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	queued := make(chan error, 1)
	go func() { queued <- conn.RootSession().Call(ctx, "Second.queued", nil, nil) }()

	select {
	case err := <-queued:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("queued Call() error = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(3 * time.Second):
		t.Error("queued Call did not return when its context ended")
	}

	// The connection stays usable: once the stalled send returns, a new call
	// gets its turn.
	close(transport.release)
	cancelFirst()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("first Call() error = %v, want context.Canceled", err)
	}

	next, cancelNext := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancelNext()

	third := make(chan error, 1)
	go func() { third <- conn.RootSession().Call(next, "Third.sends", nil, nil) }()

	select {
	case <-transport.sending:
	case <-time.After(3 * time.Second):
		t.Fatal("a later Call never reached the transport")
	}
	if err := <-third; !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("third Call() error = %v, want to be waiting for its response", err)
	}
}
