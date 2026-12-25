package ws

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"
)

// pipeConn returns a Conn over an in-memory pipe and the peer's end. net.Pipe
// does not buffer, so the peer decides exactly how much of a write gets through.
func pipeConn(t *testing.T) (*Conn, net.Conn) {
	t.Helper()

	client, server := net.Pipe()
	// A Send that gives up before writing anything must not hang the peer's read.
	if err := server.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("set peer read deadline: %v", err)
	}
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})

	return newConn(client, bufio.NewReader(client), defaultLimits()), server
}

// within fails the test instead of hanging it when a call never returns.
func within(t *testing.T, what string, ch <-chan error) error {
	t.Helper()

	select {
	case err := <-ch:
		return err
	case <-time.After(3 * time.Second):
		t.Fatalf("%s did not return", what)
		return nil
	}
}

func async(call func() error) <-chan error {
	ch := make(chan error, 1)
	go func() { ch <- call() }()

	return ch
}

func readN(t *testing.T, r io.Reader, n int) {
	t.Helper()

	if _, err := io.ReadFull(r, make([]byte, n)); err != nil {
		t.Errorf("peer read: %v", err)
	}
}

func TestSendCutMidFramePoisonsConn(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
		stop bool // cancel once the peer holds part of the frame
	}{
		{"deadline", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 100*time.Millisecond)
		}, false},
		{"cancel", func() (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			conn, server := pipeConn(t)
			ctx, cancel := tt.ctx()
			defer cancel()

			first := async(func() error { return conn.Send(ctx, bytes.Repeat([]byte("a"), 4096)) })
			readN(t, server, 100)
			if tt.stop {
				cancel()
			}

			err1 := within(t, "first Send", first)
			if !errors.Is(err1, os.ErrDeadlineExceeded) {
				t.Fatalf("first Send() error = %v, want a write timeout", err1)
			}

			rest := make(chan []byte, 1)
			go func() {
				b, _ := io.ReadAll(server)
				rest <- b
			}()

			err2 := within(t, "second Send", async(func() error {
				return conn.Send(context.Background(), []byte(`{"id":2}`))
			}))
			if err2 == nil || err2.Error() != err1.Error() {
				t.Errorf("second Send() error = %v, want %v", err2, err1)
			}

			readErr := within(t, "Read", async(func() error {
				_, err := conn.Read(context.Background())
				return err
			}))
			if !errors.Is(readErr, os.ErrDeadlineExceeded) {
				t.Errorf("Read() error = %v, want the send failure", readErr)
			}

			if err := conn.Close(); err != nil {
				t.Errorf("Close() error = %v", err)
			}

			select {
			case b := <-rest:
				if len(b) != 0 {
					t.Errorf("peer got %d bytes after the cut-off frame", len(b))
				}
			case <-time.After(3 * time.Second):
				t.Fatal("connection was not closed")
			}
		})
	}
}

func TestSendFailureReachesConcurrentRead(t *testing.T) {
	t.Parallel()

	conn, server := pipeConn(t)

	read := async(func() error {
		_, err := conn.Read(context.Background())
		return err
	})

	ctx, cancel := context.WithCancel(t.Context())
	send := async(func() error { return conn.Send(ctx, []byte("hello")) })
	readN(t, server, 3)
	cancel()

	sendErr := within(t, "Send", send)
	readErr := within(t, "Read", read)
	if !errors.Is(readErr, os.ErrDeadlineExceeded) {
		t.Fatalf("Read() error = %v, want the send failure %v", readErr, sendErr)
	}
}

func TestPongCutMidFrameHonoursReadContextAndPoisonsConn(t *testing.T) {
	t.Parallel()

	conn, server := pipeConn(t)

	ctx, cancel := context.WithCancel(t.Context())
	read := async(func() error {
		_, err := conn.Read(ctx)
		return err
	})

	if _, err := server.Write(serverFrame(true, opcodePing, []byte("ping"))); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	readN(t, server, 3)
	cancel()

	if err := within(t, "Read", read); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Read() error = %v, want a write timeout", err)
	}

	err := within(t, "Send", async(func() error { return conn.Send(context.Background(), []byte("x")) }))
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Send() error = %v, want the pong failure", err)
	}
}

func TestSendWithDoneContextLeavesConnUsable(t *testing.T) {
	t.Parallel()

	conn, server := pipeConn(t)
	go func() { _, _ = io.Copy(io.Discard, server) }()

	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()

	if err := conn.Send(canceled, []byte("x")); !errors.Is(err, context.Canceled) {
		t.Errorf("Send(canceled) error = %v, want context.Canceled", err)
	}

	if err := conn.Send(expired, []byte("x")); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Send(expired) error = %v, want context.DeadlineExceeded", err)
	}

	if err := conn.Send(context.Background(), []byte("x")); err != nil {
		t.Fatalf("Send() error = %v, want a usable connection", err)
	}
}

// A sender waiting its turn must time out alone, without cutting the frame
// another sender is writing.
func TestWaitingSendDoesNotCutInFlightFrame(t *testing.T) {
	t.Parallel()

	conn, server := pipeConn(t)

	payload := bytes.Repeat([]byte("a"), 4096)
	first := async(func() error { return conn.Send(context.Background(), payload) })
	readN(t, server, 100)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	if err := within(t, "waiting Send", async(func() error { return conn.Send(ctx, []byte("b")) })); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waiting Send() error = %v, want context.DeadlineExceeded", err)
	}

	// header (8 bytes with the mask) + payload, less what was already read.
	go readN(t, server, 8+len(payload)-100)

	if err := within(t, "first Send", first); err != nil {
		t.Fatalf("first Send() error = %v", err)
	}
}

// A cancellation that races the end of a write must not leave an expired
// deadline behind, which would fail the next write.
func TestRestoreLeavesNoDeadlineAfterCancel(t *testing.T) {
	t.Parallel()

	var (
		mu   sync.Mutex
		last time.Time
	)

	set := func(d time.Time) error {
		mu.Lock()
		defer mu.Unlock()
		last = d

		return nil
	}

	for i := range 2000 {
		ctx, cancel := context.WithCancel(t.Context())

		restore, err := prepareDeadline(ctx, set)
		if err != nil {
			t.Fatalf("prepareDeadline() error = %v", err)
		}

		cancel()
		restore()
		time.Sleep(10 * time.Microsecond)

		mu.Lock()
		got := last
		mu.Unlock()

		if !got.IsZero() {
			t.Fatalf("iteration %d: deadline %v left set after restore", i, got)
		}
	}
}

// Close lands while senders and a reader, with its pongs, are using a healthy
// connection.
func TestConcurrentSendReadClose(t *testing.T) {
	t.Parallel()

	for range 20 {
		conn, server := pipeConn(t)
		go func() { _, _ = io.Copy(io.Discard, server) }()
		go func() {
			for {
				if _, err := server.Write(serverFrame(true, opcodePing, []byte("p"))); err != nil {
					return
				}
				if _, err := server.Write(serverFrame(true, opcodeText, []byte("m"))); err != nil {
					return
				}
			}
		}()

		done, cancel := context.WithCancel(t.Context())
		cancel()

		var wg sync.WaitGroup
		sent := make(chan struct{}, 1)
		for range 4 {
			wg.Go(func() {
				for i := 0; ; i++ {
					ctx := context.Background()
					if i%3 == 2 {
						ctx = done // gives up without harming the connection
					}

					err := conn.Send(ctx, []byte("x"))
					switch {
					case err == nil:
						select {
						case sent <- struct{}{}:
						default:
						}
					case !errors.Is(err, context.Canceled):
						return
					}
				}
			})
		}
		wg.Go(func() {
			for {
				if _, err := conn.Read(context.Background()); err != nil {
					return
				}
			}
		})

		select {
		case <-sent:
		case <-time.After(3 * time.Second):
			t.Fatal("nothing was sent")
		}
		if err := conn.failure(); err != nil {
			t.Fatalf("connection failed before Close: %v", err)
		}

		_ = within(t, "Close", async(conn.Close))
		_ = within(t, "senders and reader", async(func() error {
			wg.Wait()
			return nil
		}))
	}
}

// Over TLS, closing sends close_notify. A failed write must not wait for that to
// get through a socket the peer has stopped reading.
func TestSendCancelOverTLSReturnsPromptly(t *testing.T) {
	t.Parallel()

	// Borrowed for its certificate and a client config that trusts it.
	certs := httptest.NewTLSServer(http.NotFoundHandler())
	defer certs.Close()

	clientConfig := certs.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	clientConfig.ServerName = "example.com"

	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: certs.TLS.Certificates, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = listener.Close() }()

	payload := bytes.Repeat([]byte("a"), 16<<20)

	for i := range 8 {
		release := make(chan struct{})
		receiving := make(chan struct{})

		// The peer takes the first bytes of the frame, then stops reading.
		go func() {
			peer, err := listener.Accept()
			if err != nil {
				return
			}
			defer func() { _ = peer.Close() }()

			if _, err := io.ReadFull(peer, make([]byte, 100)); err != nil {
				return
			}
			close(receiving)
			<-release
		}()

		raw, err := tls.Dial("tcp", listener.Addr().String(), clientConfig)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		conn := newConn(raw, bufio.NewReader(raw), defaultLimits())

		ctx, cancel := context.WithCancel(t.Context())
		send := async(func() error { return conn.Send(ctx, payload) })

		select {
		case <-receiving:
		case <-time.After(5 * time.Second):
			t.Fatal("peer received nothing")
		}
		time.Sleep(50 * time.Millisecond) // let the socket buffers fill

		start := time.Now()
		cancel()

		select {
		case err = <-send:
		case <-time.After(10 * time.Second):
			t.Fatal("Send did not return")
		}
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("Send() error = %v, want a write timeout", err)
		}
		if err := conn.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
		if took := time.Since(start); took > 2*time.Second {
			t.Fatalf("iteration %d: Send and Close took %v after cancel", i, took)
		}

		close(release)
	}
}
