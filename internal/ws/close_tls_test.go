package ws

import (
	"bufio"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

// tlsPair returns a Conn over TLS on a real TCP socket and the peer's end.
func tlsPair(t *testing.T) (*Conn, *tls.Conn) {
	t.Helper()

	// Borrowed for its certificate and a client config that trusts it.
	certs := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(certs.Close)

	clientConfig := certs.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	clientConfig.ServerName = "example.com"

	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: certs.TLS.Certificates, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	accepted := make(chan *tls.Conn, 1)
	go func() {
		defer close(accepted)

		peer, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		tlsPeer, ok := peer.(*tls.Conn)
		if !ok || tlsPeer.Handshake() != nil {
			_ = peer.Close()
			return
		}
		accepted <- tlsPeer
	}()

	client, err := tls.Dial("tcp", listener.Addr().String(), clientConfig)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	peer := <-accepted
	if peer == nil {
		t.Fatal("peer handshake failed")
	}
	t.Cleanup(func() {
		_ = peer.NetConn().Close()
		_ = client.NetConn().Close()
	})

	return newConn(client, bufio.NewReader(client), defaultLimits()), peer
}

// Over TLS, closing sends close_notify, which must not be waited for when the
// peer has stopped reading.
func TestCloseOverTLSWithFullSocketReturnsPromptly(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		closeSent bool // the close frame already went out, as after an echo
	}{
		{"close frame cannot be written", false},
		{"close frame already sent", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			conn, _ := tlsPair(t)
			if tt.closeSent {
				if err := conn.sendClose(nil); err != nil {
					t.Fatalf("sendClose() error = %v", err)
				}
			}

			// Fill the socket beneath TLS; the peer never reads.
			raw := conn.conn.(*tls.Conn).NetConn()
			if err := raw.SetWriteDeadline(time.Now().Add(500 * time.Millisecond)); err != nil {
				t.Fatalf("set deadline: %v", err)
			}
			// In pieces, because Windows accepts one send of any size.
			var full error
			for chunk, i := make([]byte, 64<<10), 0; full == nil && i < 4096; i++ {
				_, full = raw.Write(chunk)
			}
			if !errors.Is(full, os.ErrDeadlineExceeded) {
				t.Fatalf("filling the socket: %v, want a timeout", full)
			}
			if err := raw.SetWriteDeadline(time.Time{}); err != nil {
				t.Fatalf("clear deadline: %v", err)
			}

			start := time.Now()
			err := conn.Close()
			if took := time.Since(start); took > time.Second {
				t.Errorf("Close() took %v", took)
			}
			if err != nil {
				t.Errorf("Close() error = %v", err)
			}
		})
	}
}

func TestCloseOverTLSDeliversCloseFrameAndCloseNotify(t *testing.T) {
	t.Parallel()

	conn, peer := tlsPair(t)

	received := make(chan []byte, 1)
	readErr := async(func() error {
		// ReadAll ends without error only on close_notify; a bare TCP close
		// is an unexpected EOF.
		wire, err := io.ReadAll(peer)
		received <- wire
		return err
	})

	if err := conn.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	if err := within(t, "peer read", readErr); err != nil {
		t.Fatalf("peer read error = %v, want close_notify", err)
	}

	// A masked, empty close frame: two header bytes and the four-byte key.
	if wire := <-received; len(wire) != 6 || wire[0] != finalBit|opcodeClose {
		t.Fatalf("peer got %x, want one close frame", wire)
	}
}
