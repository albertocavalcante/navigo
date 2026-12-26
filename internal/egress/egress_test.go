package egress

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func openGate(t *testing.T) *Gate {
	t.Helper()
	gate, err := Open(false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gate.Close)

	return gate
}

func allow(t *testing.T, gate *Gate, address string) {
	t.Helper()
	if err := gate.Allow(address); err != nil {
		t.Fatal(err)
	}
}

func (g *Gate) proxyFor(scheme string) *url.URL {
	return &url.URL{Scheme: "socks5", Host: g.listeners[scheme].Addr().String()}
}

// throughGate returns an HTTP client that picks the way Chrome picks it.
func throughGate(t *testing.T, gate *Gate, server *httptest.Server) *http.Client {
	t.Helper()
	transport := &http.Transport{
		Proxy: func(r *http.Request) (*url.URL, error) { return gate.proxyFor(r.URL.Scheme), nil },
	}
	if server.TLS != nil {
		transport.TLSClientConfig = &tls.Config{
			RootCAs: server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs, MinVersion: tls.VersionTLS12,
			NextProtos: []string{"http/1.1"},
		}
	}
	t.Cleanup(transport.CloseIdleConnections)

	return &http.Client{Transport: transport, Timeout: 10 * time.Second}
}

func get(t *testing.T, client *http.Client, address string) error {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, resp.Body)

	return errors.Join(err, resp.Body.Close())
}

func TestGateConnectsOnlyToAllowedServers(t *testing.T) {
	t.Parallel()

	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			t.Parallel()
			gate := openGate(t)
			handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello") })
			server := httptest.NewServer(handler)
			if scheme == "https" {
				server.Close()
				server = httptest.NewTLSServer(handler)
			}
			defer server.Close()
			client := throughGate(t, gate, server)

			otherScheme := map[string]string{"http": "https", "https": "http"}[scheme]
			allow(t, gate, strings.Replace(server.URL, scheme, otherScheme, 1))
			allow(t, gate, "ws"+strings.TrimPrefix(server.URL, "http"))
			allow(t, gate, scheme+"://127.0.0.1:1/")
			if err := get(t, client, server.URL); err == nil {
				t.Fatal("it connected to a server that was not allowed")
			}
			allow(t, gate, server.URL+"/any?path")
			if err := get(t, client, server.URL); err != nil {
				t.Fatalf("an allowed server: %v", err)
			}
			gate.Close()
			if err := get(t, client, server.URL); err == nil {
				t.Fatal("it still works after Close")
			}
		})
	}
}

// ask sends the question of a SOCKS5 client and returns the reply code.
func ask(t *testing.T, gate *Gate, scheme string, kind byte, host []byte, port uint16) (net.Conn, byte) {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", gate.listeners[scheme].Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

	question := []byte{5, 1, 0, 5, 1, 0, kind}
	if kind == 3 {
		question = append(question, byte(len(host)))
	}
	question = binary.BigEndian.AppendUint16(append(question, host...), port)
	if _, err = conn.Write(question); err != nil {
		t.Fatal(err)
	}
	var answer [12]byte
	if _, err = io.ReadFull(conn, answer[:]); err != nil {
		t.Fatal(err)
	}

	return conn, answer[3]
}

func TestGateReadsAddresses(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name, allow string
		kind        byte
		host        []byte
		port        uint16
		dials       string
	}{
		{"name", "https://Example.test/x", 3, []byte("example.TEST"), 443, "example.test:443"},
		{"http port", "http://example.test", 3, []byte("example.test"), 80, "example.test:80"},
		{"IPv4", "http://127.0.0.1:8080", 1, []byte{127, 0, 0, 1}, 8080, "127.0.0.1:8080"},
		{"IPv6", "http://[::1]:8080", 4, net.IPv6loopback, 8080, "[::1]:8080"},
		{"IPv6 as a name", "http://[::1]:8080", 3, []byte("::1"), 8080, "[::1]:8080"},
		{"IPv6 with brackets", "http://[::1]:8080", 3, []byte("[::1]"), 8080, "[::1]:8080"},
		{"path that Go refuses", "https://example.test/100%", 3, []byte("example.test"), 443, "example.test:443"},
		{"fragment that Go refuses", "https://example.test#%zz", 3, []byte("example.test"), 443, "example.test:443"},
		{"at sign in the path", "https://example.test/@other.test", 3, []byte("other.test"), 443, ""},
		{"localhost", "http://app.localhost:3000", 3, []byte("app.localhost"), 3000, "localhost:3000"},
		{"another port", "http://example.test:81", 3, []byte("example.test"), 80, ""},
		{"a subdomain", "http://example.test", 3, []byte("data.example.test"), 80, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gate := openGate(t)
			dialed := make(chan string, 1)
			gate.SetDial(func(_ context.Context, _, address string) (net.Conn, error) {
				dialed <- address
				return nil, io.ErrUnexpectedEOF
			})
			allow(t, gate, tt.allow)
			scheme, _, _ := strings.Cut(tt.allow, ":")
			_, code := ask(t, gate, scheme, tt.kind, tt.host, tt.port)
			if tt.dials == "" {
				if code != replyNotAllowed || len(dialed) != 0 {
					t.Errorf("reply = %d after %d dials, want a refusal", code, len(dialed))
				}
				return
			}
			if got := <-dialed; got != tt.dials || code != replyUnreachable {
				t.Errorf("dialed %q with reply %d, want %q and a failure", got, code, tt.dials)
			}
		})
	}
}

func TestGateRefusesSockets(t *testing.T) {
	t.Parallel()

	gate := openGate(t)
	refused := make(chan string, 1)
	gate.OnRefusedSocket(func(address string) { refused <- address })
	allow(t, gate, "http://example.test")
	allow(t, gate, "https://example.test")
	if _, code := ask(t, gate, other, 3, []byte("example.test"), 443); code != replyNotAllowed {
		t.Errorf("reply = %d, want a refusal", code)
	}
	if got := <-refused; got != "example.test:443" {
		t.Errorf("reported %q", got)
	}
}

// A page can use WebRTC to reach a server by TCP, with or without TLS.
func TestGateLetsOnlyHTTPSThrough(t *testing.T) {
	t.Parallel()

	for name, tt := range map[string]struct {
		protocols []string
		plain     bool
		arrives   bool
	}{
		"HTTPS":           {protocols: []string{"http/1.1"}, arrives: true},
		"TLS for another": {protocols: []string{"stun.turn"}},
		"TLS for unknown": {},
		"no TLS":          {plain: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			gate := openGate(t)
			arrived := make(chan []byte, 1)
			gate.SetDial(func(context.Context, string, string) (net.Conn, error) {
				near, far := net.Pipe()
				go func() {
					buf := make([]byte, 4096)
					n, _ := far.Read(buf)
					arrived <- buf[:n]
					_ = far.Close()
				}()
				return near, nil
			})
			allow(t, gate, "https://example.test")
			conn, code := ask(t, gate, "https", 3, []byte("example.test"), 443)
			if code != replyOK {
				t.Fatalf("reply = %d", code)
			}
			if tt.plain {
				// The start of a STUN message in TCP framing.
				_, _ = conn.Write([]byte("\x00\x64\x00\x01\x00\x50\x21\x12\xa4\x42 and more"))
			} else {
				client := tls.Client(conn, &tls.Config{ServerName: "example.test", NextProtos: tt.protocols, MinVersion: tls.VersionTLS12})
				_ = client.HandshakeContext(t.Context())
			}
			if got := <-arrived; (len(got) > 0) != tt.arrives {
				t.Errorf("%d bytes arrived, want some = %t", len(got), tt.arrives)
			}
		})
	}
}

func TestAllowReportsUnreadableServer(t *testing.T) {
	t.Parallel()

	gate := openGate(t)
	for _, address := range []string{"https://", "https://bad host/", "http://[::1/"} {
		if err := gate.Allow(address); err == nil {
			t.Errorf("Allow(%q) worked", address)
		}
	}
	allow(t, gate, "blob:https://example.test/1")
	if len(gate.allowed) != 0 {
		t.Errorf("allowed %v, want nothing", gate.allowed)
	}
}

// connected returns both ends of a connection through a gate.
func connected(t *testing.T, set ...func(*Gate)) (gate *Gate, browser net.Conn, server *net.TCPConn) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	gate = openGate(t)
	for _, f := range set {
		f(gate)
	}
	allow(t, gate, "http://"+listener.Addr().String())
	browser, code := ask(t, gate, "http", 1, []byte{127, 0, 0, 1}, uint16(listener.Addr().(*net.TCPAddr).Port)) //nolint:gosec // A port.
	if code != replyOK {
		t.Fatalf("reply = %d", code)
	}
	accepted, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = accepted.Close() })

	return gate, browser, accepted.(*net.TCPConn)
}

// ends fails unless the gate lets go of all connections soon.
func ends(t *testing.T, gate *Gate) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		gate.mu.Lock()
		left := len(gate.conns)
		gate.mu.Unlock()
		if left == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d connections are left", left)
		}
	}
}

func TestGateEndsWithTheBrowser(t *testing.T) {
	t.Parallel()

	gate, browser, _ := connected(t) // the server never closes
	_ = browser.Close()
	ends(t, gate)
}

// upload sends more than the buffers on the way can take from a server that does
// not read.
func upload(t *testing.T, browser net.Conn) {
	t.Helper()
	_ = browser.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
	if _, err := browser.Write(make([]byte, 64<<20)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Write() error = %v, want the upload to be stuck", err)
	}
}

// The end of the browser cannot be seen behind an upload that is stuck.
func TestGateEndsWhenTheServerStopsReading(t *testing.T) {
	t.Parallel()

	gate, browser, _ := connected(t, func(g *Gate) { g.stall = time.Second })
	upload(t, browser)
	_ = browser.Close()
	ends(t, gate)
}

// An answer that cannot be passed on shows that the browser is gone.
func TestGateEndsAStuckUploadWithAnAnswer(t *testing.T) {
	t.Parallel()

	gate, browser, server := connected(t)
	upload(t, browser)
	_ = browser.Close()
	go func() {
		for {
			if _, err := server.Write([]byte("more")); err != nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	ends(t, gate)
}

// The browser has sent all and closed its side, and the server takes longer for
// it than it may take nothing.
func TestGatePassesOnSlowUpload(t *testing.T) {
	t.Parallel()

	_, browser, server := connected(t, func(g *Gate) { g.stall = time.Second })
	_ = server.SetReadBuffer(64 << 10)
	const size = 16 << 20
	sent := make(chan error, 1)
	go func() {
		_, err := browser.Write(make([]byte, size))
		sent <- errors.Join(err, browser.(*net.TCPConn).CloseWrite())
	}()

	_ = server.SetReadDeadline(time.Now().Add(30 * time.Second))
	buf := make([]byte, 1<<20)
	got := 0
	for {
		time.Sleep(150 * time.Millisecond)
		n, err := io.ReadFull(server, buf)
		got += n
		if err != nil {
			if got != size || (!errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF)) {
				t.Errorf("the server read %d bytes, then %v, want %d", got, err, size)
			}
			break
		}
	}
	if err := <-sent; err != nil {
		t.Error(err)
	}
}

func TestGatePassesOnEarlyAnswer(t *testing.T) {
	t.Parallel()

	_, browser, server := connected(t)
	if _, err := server.Write([]byte("answer")); err != nil {
		t.Fatal(err)
	}
	_ = server.CloseWrite()
	// Part of an upload that nobody has read yet.
	if _, err := browser.Write(make([]byte, 1<<20)); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(browser); err != nil || string(got) != "answer" {
		t.Errorf("ReadAll() = %q, %v, want the answer", got, err)
	}
}

func TestGatePassesOnReset(t *testing.T) {
	t.Parallel()

	_, browser, server := connected(t)
	if _, err := server.Write([]byte("partial")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(browser, make([]byte, len("partial"))); err != nil {
		t.Fatal(err)
	}
	_ = server.SetLinger(0)
	_ = server.Close()
	if _, err := browser.Read(make([]byte, 1)); err == nil || errors.Is(err, io.EOF) {
		t.Errorf("Read() error = %v, want a reset", err)
	}
}

func TestStallWriter(t *testing.T) {
	t.Parallel()

	const limit = time.Second
	for name, reads := range map[string]int{"slow": 8, "stopped": 2} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			near, far := net.Pipe()
			t.Cleanup(func() { _, _ = near.Close(), far.Close() })
			go func() {
				for range reads {
					time.Sleep(limit / 4)
					_, _ = far.Read(make([]byte, 1))
				}
			}()
			n, err := stallWriter{near, limit}.Write(make([]byte, 8))
			if n != reads || (reads == 8) != (err == nil) || (err != nil && !errors.Is(err, os.ErrDeadlineExceeded)) {
				t.Errorf("Write() = %d, %v after %d reads of a byte", n, err, reads)
			}
		})
	}
}

func TestFindOnlyOpenGates(t *testing.T) {
	t.Parallel()

	gate, second := openGate(t), openGate(t)
	line := "/opt/chrome " + strings.Join(gate.Switches(), " ") + " --other"
	if got := Find(line); got != gate || got == second {
		t.Errorf("Find() = %p, want %p", got, gate)
	}
	gate.Close()
	if got := Find(line); got != nil {
		t.Error("Find() returned a closed gate")
	}
	if !slices.ContainsFunc(second.Switches(), func(s string) bool { return strings.HasPrefix(s, "--proxy-server=http=socks5://127.0.0.1:") }) {
		t.Errorf("switches = %q", second.Switches())
	}
}
