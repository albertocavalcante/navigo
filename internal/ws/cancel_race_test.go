package ws

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// lateWrite ends a context just as a write reaches the socket, after the checks
// made before it, and lets the reaction to that run first.
type lateWrite struct {
	net.Conn

	end atomic.Pointer[func()] // run by the next Write, once
}

func (l *lateWrite) Write(b []byte) (int, error) {
	if end := l.end.Swap(nil); end != nil {
		(*end)()
		time.Sleep(20 * time.Millisecond)
	}

	return l.Conn.Write(b)
}

// socketPair returns both ends of a TCP connection, optionally under TLS, with
// the client's socket wrapped by wrap.
func socketPair(t *testing.T, secure bool, wrap func(net.Conn) net.Conn) (client, peer net.Conn) {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	accepted := make(chan net.Conn, 1)
	go func() {
		defer close(accepted)

		conn, acceptErr := listener.Accept()
		if acceptErr == nil {
			accepted <- conn
		}
	}()

	raw, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	peer = <-accepted
	if peer == nil {
		t.Fatal("accept failed")
	}
	t.Cleanup(func() {
		_ = raw.Close()
		_ = peer.Close()
	})

	client = wrap(raw)
	if !secure {
		return client, peer
	}

	// Borrowed for its certificate and a client config that trusts it.
	certs := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(certs.Close)

	config := certs.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	config.ServerName = "example.com"

	tlsClient := tls.Client(client, config)
	tlsPeer := tls.Server(peer, &tls.Config{Certificates: certs.TLS.Certificates, MinVersion: tls.VersionTLS12})

	handshake := async(tlsPeer.Handshake)
	if err := tlsClient.HandshakeContext(t.Context()); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if err := within(t, "peer handshake", handshake); err != nil {
		t.Fatalf("peer handshake: %v", err)
	}

	return tlsClient, tlsPeer
}

// A context that ends as its frame is written must not cost a healthy
// connection.
func TestContextEndingAsFrameIsWrittenKeepsConn(t *testing.T) {
	t.Parallel()

	contexts := []struct {
		name string
		make func(parent context.Context) (context.Context, func())
	}{
		{"cancel", func(parent context.Context) (context.Context, func()) {
			ctx, cancel := context.WithCancel(parent)
			return ctx, cancel
		}},
		{"deadline", func(parent context.Context) (context.Context, func()) {
			ctx, cancel := context.WithTimeout(parent, 50*time.Millisecond)
			return ctx, func() {
				<-ctx.Done()
				cancel()
			}
		}},
	}

	for _, secure := range []bool{false, true} {
		for _, tt := range contexts {
			name := "ws " + tt.name
			if secure {
				name = "wss " + tt.name
			}

			t.Run(name, func(t *testing.T) {
				t.Parallel()

				late := &lateWrite{}
				client, peer := socketPair(t, secure, func(raw net.Conn) net.Conn {
					late.Conn = raw
					return late
				})
				go func() { _, _ = io.Copy(io.Discard, peer) }()
				conn := newConn(client, bufio.NewReader(client), defaultLimits())

				ctx, end := tt.make(t.Context())
				late.end.Store(&end)

				if err := conn.Send(ctx, []byte("x")); err != nil {
					t.Errorf("Send() error = %v, want the frame written", err)
				}
				if err := conn.Send(context.Background(), []byte("y")); err != nil {
					t.Fatalf("next Send() error = %v, want a usable connection", err)
				}
			})
		}
	}
}

func TestShortTimeoutStormKeepsConn(t *testing.T) {
	t.Parallel()

	for _, secure := range []bool{false, true} {
		client, peer := socketPair(t, secure, func(raw net.Conn) net.Conn { return raw })
		go func() { _, _ = io.Copy(io.Discard, peer) }()
		conn := newConn(client, bufio.NewReader(client), defaultLimits())

		var wg sync.WaitGroup
		for range 16 {
			wg.Go(func() {
				for range 500 {
					ctx, cancel := context.WithTimeout(context.Background(), rand.N(600*time.Microsecond))
					err := conn.Send(ctx, []byte(`{"id":1,"method":"Runtime.evaluate"}`))
					cancel()
					if err != nil && !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("secure %v: Send() error = %v", secure, err)
						return
					}
				}
			})
		}
		wg.Wait()

		if err := conn.Send(context.Background(), []byte("after")); err != nil {
			t.Fatalf("secure %v: Send() after the storm error = %v", secure, err)
		}
	}
}

// With nothing of the frame on a plain socket, the stream is intact, however
// long the peer stays away.
func TestSendWithNothingWrittenKeepsConn(t *testing.T) {
	t.Parallel()

	conn, server := pipeConn(t)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	err := within(t, "Send", async(func() error { return conn.Send(ctx, []byte("x")) }))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Send() error = %v, want context.DeadlineExceeded", err)
	}

	go func() { _, _ = io.Copy(io.Discard, server) }()

	next := async(func() error { return conn.Send(context.Background(), []byte("y")) })
	if err := within(t, "next Send", next); err != nil {
		t.Fatalf("next Send() error = %v, want a usable connection", err)
	}
}

// stall writes nothing once stalled, and times out at the write deadline.
type stall struct {
	net.Conn

	stalled atomic.Bool
	closed  atomic.Bool

	mu       sync.Mutex
	deadline time.Time
}

func (s *stall) SetWriteDeadline(d time.Time) error {
	s.mu.Lock()
	s.deadline = d
	s.mu.Unlock()

	return s.Conn.SetWriteDeadline(d)
}

func (s *stall) Close() error {
	s.closed.Store(true)

	return s.Conn.Close()
}

func (s *stall) Write(b []byte) (int, error) {
	if !s.stalled.Load() {
		return s.Conn.Write(b)
	}

	for {
		s.mu.Lock()
		d := s.deadline
		s.mu.Unlock()

		if !d.IsZero() && !time.Now().Before(d) {
			return 0, os.ErrDeadlineExceeded
		}

		if s.closed.Load() {
			return 0, net.ErrClosed
		}
		time.Sleep(time.Millisecond)
	}
}

// TLS cannot say whether part of a record left, and refuses every write after a
// timed out one, so that connection is closed.
func TestSendTimeoutOverTLSWithNothingWrittenClosesConn(t *testing.T) {
	t.Parallel()

	gate := &stall{}

	client, _ := socketPair(t, true, func(raw net.Conn) net.Conn {
		gate.Conn = raw
		return gate
	})
	conn := newConn(client, bufio.NewReader(client), defaultLimits())
	gate.stalled.Store(true)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	first := within(t, "Send", async(func() error { return conn.Send(ctx, []byte("x")) }))
	if !errors.Is(first, os.ErrDeadlineExceeded) {
		t.Fatalf("Send() error = %v, want a write timeout", first)
	}

	second := conn.Send(context.Background(), []byte("y"))
	if second == nil || second.Error() != first.Error() {
		t.Fatalf("next Send() error = %v, want %v", second, first)
	}
}
