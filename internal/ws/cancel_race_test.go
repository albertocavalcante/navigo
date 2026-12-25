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
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// lateWrite ends a context just as a write reaches the socket, after the checks
// made before it, and lets the reaction to that run first.
type lateWrite struct {
	net.Conn

	end     atomic.Pointer[func()] // run by the next Write, once
	bounded chan struct{}          // gets a value when a write deadline is set
}

func (l *lateWrite) SetWriteDeadline(d time.Time) error {
	err := l.Conn.SetWriteDeadline(d)
	if !d.IsZero() {
		select {
		case l.bounded <- struct{}{}:
		default:
		}
	}

	return err
}

func (l *lateWrite) Write(b []byte) (int, error) {
	if end := l.end.Swap(nil); end != nil {
		(*end)()
		<-l.bounded
	}

	return l.Conn.Write(b)
}

// endable is a context that reports its deadline as passed when the test says
// so, however long the test takes to get there.
type endable struct {
	context.Context

	done chan struct{}
}

func (e endable) Done() <-chan struct{} { return e.done }

func (e endable) Err() error {
	select {
	case <-e.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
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
			ctx := endable{Context: parent, done: make(chan struct{})}
			return ctx, func() { close(ctx.done) }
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

				late := &lateWrite{bounded: make(chan struct{}, 1)}
				client, peer := socketPair(t, secure, func(raw net.Conn) net.Conn {
					late.Conn = raw
					return late
				})
				go func() { _, _ = io.Copy(io.Discard, peer) }()
				conn := newConn(client, bufio.NewReader(client), defaultLimits())
				conn.writeGrace = time.Minute // the peer is healthy, however slow the host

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
		conn.writeGrace = time.Minute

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

// entering announces each write before making it.
type entering struct {
	net.Conn

	entered chan struct{}
}

func (e *entering) Write(b []byte) (int, error) {
	select {
	case e.entered <- struct{}{}:
	default:
	}

	return e.Conn.Write(b)
}

// cancelOnceWriting sends data and cancels the Send once its write has started.
func cancelOnceWriting(t *testing.T, conn *Conn, entered <-chan struct{}, data []byte) error {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sent := async(func() error { return conn.Send(ctx, data) })
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("Send never wrote")
	}
	cancel()

	return within(t, "Send", sent)
}

// With nothing of the frame on a plain socket, the stream is intact, however
// long the peer stays away. Windows cannot tell, so there the connection goes.
func TestSendWithNothingWrittenKeepsConn(t *testing.T) {
	t.Parallel()

	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	writes := &entering{Conn: client, entered: make(chan struct{}, 1)}
	conn := newConn(writes, bufio.NewReader(client), defaultLimits())

	first := cancelOnceWriting(t, conn, writes.entered, []byte("x"))

	go func() { _, _ = io.Copy(io.Discard, server) }()
	next := within(t, "next Send", async(func() error { return conn.Send(context.Background(), []byte("y")) }))

	if runtime.GOOS == "windows" {
		if !errors.Is(first, os.ErrDeadlineExceeded) || next == nil || next.Error() != first.Error() {
			t.Fatalf("Send() errors = %v then %v, want the connection closed", first, next)
		}

		return
	}

	if !errors.Is(first, context.Canceled) {
		t.Errorf("Send() error = %v, want context.Canceled", first)
	}
	if next != nil {
		t.Fatalf("next Send() error = %v, want a usable connection", next)
	}
}

// stall writes nothing once stalled, and times out at the write deadline.
type stall struct {
	net.Conn

	stalled atomic.Bool
	closed  atomic.Bool
	entered chan struct{} // gets a value once a stalled write waits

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

	select {
	case s.entered <- struct{}{}:
	default:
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

	gate := &stall{entered: make(chan struct{}, 1)}

	client, _ := socketPair(t, true, func(raw net.Conn) net.Conn {
		gate.Conn = raw
		return gate
	})
	conn := newConn(client, bufio.NewReader(client), defaultLimits())
	gate.stalled.Store(true)

	first := cancelOnceWriting(t, conn, gate.entered, []byte("x"))
	if !errors.Is(first, os.ErrDeadlineExceeded) {
		t.Fatalf("Send() error = %v, want a write timeout", first)
	}

	second := conn.Send(context.Background(), []byte("y"))
	if second == nil || second.Error() != first.Error() {
		t.Fatalf("next Send() error = %v, want %v", second, first)
	}
}
