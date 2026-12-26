package egress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type sendFunc = func(*http.Request) (*http.Response, error)

func passAll(_ string, req *http.Request, send sendFunc) (*http.Response, error) { return send(req) }

// decrypting returns a gate that trusts server, is allowed to connect to it, and
// has handler answer.
func decrypting(t *testing.T, server *httptest.Server, handler Handler) *Gate {
	t.Helper()
	gate, err := Open(true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gate.Close)
	if server.TLS != nil {
		roots := x509.NewCertPool()
		roots.AddCert(server.Certificate())
		gate.SetRoots(roots)
	}
	allow(t, gate, server.URL)
	gate.Handle(handler)

	return gate
}

// trusting accepts what Chrome is told to accept: the key of the gate.
func trusting(gate *Gate, name string) *tls.Config {
	return &tls.Config{
		ServerName: name, NextProtos: []string{"http/1.1"}, MinVersion: tls.VersionTLS12,
		InsecureSkipVerify: true, //nolint:gosec // The next line verifies.
		VerifyConnection: func(state tls.ConnectionState) error {
			sum := sha256.Sum256(state.PeerCertificates[0].RawSubjectPublicKeyInfo)
			if base64.StdEncoding.EncodeToString(sum[:]) != gate.identity.fingerprint {
				return errors.New("not the key of the gate")
			}
			return nil
		},
	}
}

func clientOf(t *testing.T, gate *Gate, server *httptest.Server) *http.Client {
	t.Helper()
	client := throughGate(t, gate, server)
	transport := client.Transport.(*http.Transport)
	transport.TLSClientConfig = trusting(gate, "")
	transport.DisableCompression = true

	return client
}

// rawConn returns a connection of a browser to server, before any request.
func rawConn(t *testing.T, gate *Gate, server *httptest.Server) net.Conn {
	t.Helper()
	address := server.Listener.Addr().(*net.TCPAddr)
	scheme, _, _ := strings.Cut(server.URL, ":")
	conn, code := ask(t, gate, scheme, 3, []byte("127.0.0.1"), uint16(address.Port)) //nolint:gosec // A port.
	if code != replyOK {
		t.Fatalf("reply = %d", code)
	}
	if scheme == "http" {
		return conn
	}

	return tls.Client(conn, trusting(gate, "127.0.0.1"))
}

func newServer(t *testing.T, scheme string, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	if scheme == "https" {
		server.StartTLS()
	} else {
		server.Start()
	}
	t.Cleanup(server.Close)

	return server
}

func TestDecryptPassesOnRequests(t *testing.T) {
	t.Parallel()

	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			t.Parallel()
			server := newServer(t, scheme, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				w.Header().Add("Set-Cookie", "a=1")
				w.Header().Add("Set-Cookie", "b=2")
				w.Header().Set("Trailer", "X-After")
				if r.URL.Path == "/redirect" {
					w.Header().Set("Location", "/elsewhere")
					w.WriteHeader(http.StatusFound)
				}
				_, _ = fmt.Fprintf(w, "%s %s %s %q %q %d %s", r.Method, r.Host, r.RequestURI, r.UserAgent(), r.Header.Get("X-Forwarded-For"), r.ContentLength, body)
				w.Header().Set("X-After", "trailer")
			})
			var mu sync.Mutex
			var asked []string
			gate := decrypting(t, server, func(address string, req *http.Request, send sendFunc) (*http.Response, error) {
				mu.Lock()
				asked = append(asked, req.Method+" "+address)
				mu.Unlock()
				return send(req)
			})
			client := clientOf(t, gate, server)
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

			host := server.Listener.Addr().String()
			for _, tt := range []struct {
				method, path, body string
				chunked            bool
				status             int
			}{
				{"GET", "/a%2Fb?q=%zz&x;y", "", false, 200},
				{"GET", "//double//slash?", "", false, 200},
				{"POST", "/post", "body", false, 200},
				{"PUT", "/chunked", "body", true, 200},
				{"DELETE", "/redirect", "", false, 302},
			} {
				req, err := http.NewRequestWithContext(t.Context(), tt.method, server.URL, strings.NewReader(tt.body))
				if err != nil {
					t.Fatal(err)
				}
				req.URL = sendable(scheme, host, tt.path)
				req.Header.Set("User-Agent", "")
				req.Header.Set("X-Forwarded-For", "mine")
				length := len(tt.body)
				if tt.chunked {
					length, req.ContentLength = -1, -1
				}
				resp, err := client.Do(req)
				if err != nil {
					t.Fatalf("%s: %v", tt.path, err)
				}
				got, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				want := fmt.Sprintf("%s %s %s %q %q %d %s", tt.method, host, tt.path, "", "mine", length, tt.body)
				if err != nil || string(got) != want || resp.StatusCode != tt.status {
					t.Errorf("%d %q, %v, want %d %q", resp.StatusCode, got, err, tt.status, want)
				}
				if cookies := resp.Header.Values("Set-Cookie"); len(cookies) != 2 || resp.Trailer.Get("X-After") != "trailer" {
					t.Errorf("%s: cookies = %q, trailers = %v", tt.path, cookies, resp.Trailer)
				}
				mu.Lock()
				if last := asked[len(asked)-1]; last != tt.method+" "+server.URL+tt.path {
					t.Errorf("asked about %q, want %q", last, tt.method+" "+server.URL+tt.path)
				}
				mu.Unlock()
			}
		})
	}
}

// Without a body in the answer, its headers still have to be right for the next
// request on the connection to work.
func TestDecryptPassesOnBodilessAnswers(t *testing.T) {
	t.Parallel()

	server := newServer(t, "https", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/head":
			w.Header().Set("Content-Length", "1234")
		case "/304":
			w.Header().Set("ETag", `"x"`)
			w.WriteHeader(http.StatusNotModified)
		case "/204":
			w.WriteHeader(http.StatusNoContent)
		}
	})
	gate := decrypting(t, server, passAll)
	client := clientOf(t, gate, server)
	for i, tt := range []struct {
		method, path string
		status       int
		length       int64
	}{{"HEAD", "/head", 200, 1234}, {"GET", "/304", 304, 0}, {"GET", "/204", 204, 0}, {"GET", "/empty", 200, 0}} {
		reused := false
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }})
		req, err := http.NewRequestWithContext(ctx, tt.method, server.URL+tt.path, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tt.status || resp.ContentLength != tt.length || reused != (i > 0) {
			t.Errorf("%s: status %d, length %d, reused %t", tt.path, resp.StatusCode, resp.ContentLength, reused)
		}
	}
}

func TestDecryptRefusesBadCertificates(t *testing.T) {
	t.Parallel()

	arrived := make(chan string, 10)
	server := newServer(t, "https", func(_ http.ResponseWriter, r *http.Request) { arrived <- r.URL.Path })
	gate := decrypting(t, server, passAll)
	reported := make(chan string, 10)
	gate.OnBadCertificate(func(server string, err error) { reported <- server + " " + err.Error() })
	gate.SetDial(func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	})
	expectRefusal := func(name string) {
		t.Helper()
		allow(t, gate, "https://"+name)
		if _, code := ask(t, gate, "https", 3, []byte(name), 443); code != replyUnreachable {
			t.Errorf("reply for %s = %d, want a failure", name, code)
		}
		if got := <-reported; !strings.HasPrefix(got, "https://"+name+":443 ") || !strings.Contains(got, "x509") {
			t.Errorf("reported %q", got)
		}
	}
	expectRefusal("wrong.test") // the certificate is for example.com
	gate.SetRoots(x509.NewCertPool())
	expectRefusal("example.com")
	gate.SetRoots(nil) // the ones of the system
	expectRefusal("example.com")
	if len(arrived) > 0 {
		t.Errorf("the server received %q", <-arrived)
	}
}

func TestDecryptRefusesByHandler(t *testing.T) {
	t.Parallel()

	server := newServer(t, "https", func(http.ResponseWriter, *http.Request) { t.Error("a request arrived") })
	for name, handler := range map[string]Handler{
		"none": nil,
		"refusal": func(_ string, req *http.Request, _ sendFunc) (*http.Response, error) {
			return Refusal(req), nil
		},
		"error": func(string, *http.Request, sendFunc) (*http.Response, error) { return nil, errors.New("no") },
	} {
		gate := decrypting(t, server, handler)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, strings.NewReader("body"))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := clientOf(t, gate, server).Do(req)
		if (err != nil) != (name == "error") {
			t.Errorf("%s: error = %v", name, err)
		}
		if err != nil {
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden || resp.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: status = %d, headers = %v", name, resp.StatusCode, resp.Header)
		}
	}
}

// Nothing may arrive that is not what the handler was asked about.
func TestDecryptRefusesOddRequests(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var arrived, asked []string
	server := newServer(t, "https", func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		arrived = append(arrived, r.Method+" https://"+r.Host+r.RequestURI+" "+string(body))
	})
	host := server.Listener.Addr().String()
	gate := decrypting(t, server, func(address string, req *http.Request, send sendFunc) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(body))
		mu.Lock()
		asked = append(asked, req.Method+" "+address+" "+string(body))
		mu.Unlock()
		return send(req)
	})
	refusedSockets := make(chan string, 1)
	gate.OnRefusedSocket(func(address string) { refusedSockets <- address })

	for name, tt := range map[string]struct{ request, want string }{
		"fragment":              {"GET /#x HTTP/1.1\r\nHost: H\r\n\r\n", ""},
		"path as Chrome sends":  {"GET /a|b?|\"% HTTP/1.1\r\nHost: H\r\n\r\n", "GET https://H/a|b?|\"% "},
		"another host":          {"GET / HTTP/1.1\r\nHost: other.test\r\n\r\n", ""},
		"another port":          {"GET / HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n", ""},
		"user in host":          {"GET / HTTP/1.1\r\nHost: x@H\r\n\r\n", ""},
		"path in host":          {"GET / HTTP/1.1\r\nHost: H/x\r\n\r\n", ""},
		"no host":               {"GET / HTTP/1.1\r\n\r\n", ""},
		"second host":           {"GET / HTTP/1.1\r\nHost: H\r\nHost: other.test\r\n\r\n", ""},
		"absolute URL":          {"GET https://other.test/ HTTP/1.1\r\nHost: H\r\n\r\n", ""},
		"HTTP/1.0":              {"GET / HTTP/1.0\r\nHost: H\r\n\r\n", ""},
		"HTTP/0.9":              {"GET /\r\n", ""},
		"CONNECT":               {"CONNECT / HTTP/1.1\r\nHost: H\r\n\r\n", ""},
		"not HTTP":              {"\x00\x01\x00\x00\x21\x12\xa4\x42 hello\r\n\r\n", ""},
		"space in header":       {"GET / HTTP/1.1\r\nHost: H\r\nTransfer-Encoding : chunked\r\n\r\n", ""},
		"two lengths":           {"POST / HTTP/1.1\r\nHost: H\r\nContent-Length: 1\r\nContent-Length: 2\r\n\r\nab", ""},
		"unknown encoding":      {"POST / HTTP/1.1\r\nHost: H\r\nTransfer-Encoding: xchunked\r\n\r\n0\r\n\r\n", ""},
		"length and chunks":     {"POST /a HTTP/1.1\r\nHost: H\r\nContent-Length: 5\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\nGET /b HTTP/1.1\r\nHost: H\r\n\r\n", "POST https://H/a "},
		"chunks and length":     {"POST /a HTTP/1.1\r\nHost: H\r\nTransfer-Encoding: chunked\r\nContent-Length: 5\r\n\r\n2\r\nxy\r\n0\r\n\r\n", "POST https://H/a xy"},
		"two at once":           {"GET /a HTTP/1.1\r\nHost: H\r\n\r\nGET /b HTTP/1.1\r\nHost: H\r\n\r\n", "GET https://H/a "},
		"upgrade":               {"GET / HTTP/1.1\r\nHost: H\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n", ""},
		"headers without end":   {"GET / HTTP/1.1\r\nHost: H\r\nX: " + strings.Repeat("x", maxHead) + "\r\n\r\n", ""},
		"first line that is so": {"GET /" + strings.Repeat("x", maxHead) + " HTTP/1.1\r\nHost: H\r\n\r\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			mu.Lock()
			arrived, asked = nil, nil
			mu.Unlock()
			conn := rawConn(t, gate, server)
			go func() {
				_, _ = io.WriteString(conn, strings.ReplaceAll(tt.request, "H\r\n", host+"\r\n"))
			}()
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if (resp.StatusCode == http.StatusOK) != (tt.want != "") {
					t.Errorf("status = %d", resp.StatusCode)
				}
			}
			time.Sleep(50 * time.Millisecond) // for a second request
			_ = conn.Close()

			mu.Lock()
			defer mu.Unlock()
			var want []string
			if tt.want != "" {
				want = []string{strings.Replace(tt.want, "H", host, 1)}
			}
			if fmt.Sprint(arrived) != fmt.Sprint(want) || (want != nil && fmt.Sprint(asked) != fmt.Sprint(want)) {
				t.Errorf("arrived %q after asking about %q, want %q", arrived, asked, want)
			}
			if name == "upgrade" {
				if got := <-refusedSockets; got != host {
					t.Errorf("reported %q, want %q", got, host)
				}
			}
		})
	}
}

func TestDecryptRefusesAnotherNameOrProtocol(t *testing.T) {
	t.Parallel()

	server := newServer(t, "https", func(http.ResponseWriter, *http.Request) {})
	gate := decrypting(t, server, passAll)
	gate.SetDial(func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	})
	allow(t, gate, "https://example.com")
	for name, tt := range map[string]struct {
		server   string
		protocol []string
		works    bool
	}{
		"same":        {"Example.com", []string{"http/1.1"}, true},
		"other":       {"other.test", []string{"http/1.1"}, false},
		"no name":     {"", []string{"http/1.1"}, false},
		"no protocol": {"example.com", nil, false},
	} {
		conn, code := ask(t, gate, "https", 3, []byte("example.com"), 443)
		if code != replyOK {
			t.Fatalf("reply = %d", code)
		}
		config := trusting(gate, tt.server)
		config.NextProtos = tt.protocol
		if err := tls.Client(conn, config).HandshakeContext(t.Context()); (err == nil) != tt.works {
			t.Errorf("%s: handshake error = %v", name, err)
		}
	}
}

func TestDecryptStreams(t *testing.T) {
	t.Parallel()

	next := make(chan struct{})
	server := newServer(t, "https", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hints" {
			w.Header().Set("Link", "</x>; rel=preload")
			w.WriteHeader(http.StatusEarlyHints)
		}
		for i := range 3 {
			_, _ = fmt.Fprint(w, i)
			_ = http.NewResponseController(w).Flush()
			<-next
		}
	})
	gate := decrypting(t, server, passAll)
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
		t.Errorf("the browser received %d", code)
		return nil
	}})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/hints", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := clientOf(t, gate, server).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	for i := range 3 {
		var got [1]byte
		if _, err := io.ReadFull(resp.Body, got[:]); err != nil || string(got[:]) != strconv.Itoa(i) {
			t.Fatalf("part %d = %q, %v", i, got, err)
		}
		next <- struct{}{} // so each part has to come before the next is made
	}
}

func TestDecryptLargeBodies(t *testing.T) {
	t.Parallel()

	const size = 64 << 20
	server := newServer(t, "https", func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		w.Header().Set("X-Got", strconv.FormatInt(n, 10))
		_, _ = io.CopyN(w, zeros{}, size)
	})
	gate := decrypting(t, server, passAll)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, io.LimitReader(zeros{}, size))
	if err != nil {
		t.Fatal(err)
	}
	client := clientOf(t, gate, server)
	client.Timeout = time.Minute
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	n, err := io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if err != nil || n != size || resp.Header.Get("X-Got") != strconv.Itoa(size) {
		t.Errorf("received %d bytes, %v, and the server %s, want %d", n, err, resp.Header.Get("X-Got"), size)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// The server answers without reading the upload, which the browser goes on with.
func TestDecryptPassesOnEarlyAnswer(t *testing.T) {
	t.Parallel()

	server := newServer(t, "https", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
	})
	gate := decrypting(t, server, passAll)
	conn := rawConn(t, gate, server)
	if _, err := fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: %s\r\nContent-Length: 1000000\r\n\r\npart", server.Listener.Addr()); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge || !resp.Close {
		t.Errorf("status = %d, close = %t", resp.StatusCode, resp.Close)
	}
	ends(t, gate)
}

func TestDecryptShowsAnswerThatIsCutOff(t *testing.T) {
	t.Parallel()

	for _, path := range []string{"/length", "/chunks"} {
		server := newServer(t, "https", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/length" {
				w.Header().Set("Content-Length", "100")
			}
			_, _ = io.WriteString(w, "part")
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		})
		gate := decrypting(t, server, passAll)
		if err := get(t, clientOf(t, gate, server), server.URL+path); err == nil {
			t.Errorf("%s: the answer looks complete", path)
		}
	}
}

// Go refuses to read or to parse these, in a server as in a client.
func TestDecryptSendsPathsAsTheyAre(t *testing.T) {
	t.Parallel()

	for _, target := range []string{"/100%", "/100%?a|b", "//x/100%", "//x|y", "//x/%2f?", "/?"} {
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = listener.Close() }()
		arrived := make(chan string, 1)
		go func() {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			line, _ := bufio.NewReader(conn).ReadString('\n')
			arrived <- line
			// It has no length, so it ends with the connection.
			_, _ = io.WriteString(conn, "HTTP/1.0 200 OK\r\n\r\nanswer")
		}()
		server := &httptest.Server{URL: "http://" + listener.Addr().String(), Listener: listener}
		asked := make(chan string, 1)
		gate := decrypting(t, server, func(address string, req *http.Request, send sendFunc) (*http.Response, error) {
			asked <- address
			return send(req)
		})
		conn := rawConn(t, gate, server)
		if _, err = fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, listener.Addr()); err != nil {
			t.Fatal(err)
		}
		answer, err := io.ReadAll(conn)
		if err != nil || !strings.HasSuffix(string(answer), "\r\n\r\nanswer") {
			t.Errorf("%s: answer = %q, %v", target, answer, err)
		}
		if got := <-asked; got != server.URL+target {
			t.Errorf("asked about %q, want %q", got, server.URL+target)
		}
		got := <-arrived
		if got != "GET "+target+" HTTP/1.1\r\n" && (target != "//x/100%" && target != "//x|y" || got != "GET "+server.URL+target+" HTTP/1.1\r\n") {
			t.Errorf("%s: the server received %q", target, got)
		}
	}
}

// A server may end a connection that is not in use at any time.
func TestDecryptConnectsAgain(t *testing.T) {
	t.Parallel()

	server := newServer(t, "https", func(http.ResponseWriter, *http.Request) {})
	gate := decrypting(t, server, passAll)
	conn := rawConn(t, gate, server)
	reader := bufio.NewReader(conn)
	for range 3 {
		if _, err := fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: %s\r\nContent-Length: 1\r\n\r\nx", server.Listener.Addr()); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		server.CloseClientConnections()
		time.Sleep(50 * time.Millisecond)
	}
	_ = conn.Close()
	ends(t, gate)
}

// The browser gives up while the server has not answered.
func TestDecryptEndsWithTheBrowser(t *testing.T) {
	t.Parallel()

	started, canceled := make(chan struct{}), make(chan struct{})
	server := newServer(t, "https", func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(started)
		<-r.Context().Done()
		close(canceled)
	})
	gate := decrypting(t, server, passAll)
	conn := rawConn(t, gate, server)
	if _, err := fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: %s\r\nContent-Length: 1\r\n\r\nx", server.Listener.Addr()); err != nil {
		t.Fatal(err)
	}
	<-started
	_ = conn.Close()
	select {
	case <-canceled:
	case <-time.After(10 * time.Second):
		t.Error("the server still has the request")
	}
	ends(t, gate)
}

func TestDecryptEndsWhenTheServerStopsReading(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	server := newServer(t, "https", func(http.ResponseWriter, *http.Request) { <-release })
	defer close(release)
	gate := decrypting(t, server, passAll)
	gate.mu.Lock()
	gate.stall = time.Second
	gate.mu.Unlock()
	conn := rawConn(t, gate, server)
	if _, err := fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n\r\n", server.Listener.Addr(), 64<<20); err != nil {
		t.Fatal(err)
	}
	upload(t, conn)
	_ = conn.(*tls.Conn).NetConn().Close()
	ends(t, gate)
}

func TestGatesHaveTheirOwnKeys(t *testing.T) {
	t.Parallel()

	server := newServer(t, "https", func(http.ResponseWriter, *http.Request) {})
	gate, second := decrypting(t, server, passAll), decrypting(t, server, passAll)
	client := throughGate(t, gate, server)
	client.Transport.(*http.Transport).TLSClientConfig = trusting(second, "")
	if err := get(t, client, server.URL); err == nil || !strings.Contains(err.Error(), "not the key") {
		t.Errorf("error = %v, want one about the key", err)
	}
	if switches := strings.Join(gate.Switches(), " "); !strings.Contains(switches, "--ignore-certificate-errors-spki-list="+gate.identity.fingerprint) {
		t.Errorf("switches = %q", switches)
	}
	if switches := strings.Join(openGate(t).Switches(), " "); strings.Contains(switches, "certificate") {
		t.Errorf("switches without decryption = %q", switches)
	}
}

// That one request was allowed says nothing about the next on its connection.
func TestDecryptJudgesEachRequestOnAConnection(t *testing.T) {
	t.Parallel()

	for _, scheme := range []string{"http", "https"} {
		var mu sync.Mutex
		var arrived []string
		server := newServer(t, scheme, func(_ http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			arrived = append(arrived, r.URL.Path)
		})
		gate := decrypting(t, server, func(address string, req *http.Request, send sendFunc) (*http.Response, error) {
			if strings.HasSuffix(address, "/no") {
				return Refusal(req), nil
			}
			return send(req)
		})
		conn := rawConn(t, gate, server)
		reader := bufio.NewReader(conn)
		for _, path := range []string{"/1", "/no", "/2", "/no"} {
			if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", path, server.Listener.Addr()); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(reader, nil)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if (resp.StatusCode == http.StatusForbidden) != (path == "/no") {
				t.Errorf("%s: status = %d", path, resp.StatusCode)
			}
		}
		mu.Lock()
		if fmt.Sprint(arrived) != "[/1 /2]" {
			t.Errorf("%s: the server received %q", scheme, arrived)
		}
		mu.Unlock()
	}
}

// A server must not take part of an upload for all of it.
func TestDecryptShowsUploadThatIsCutOff(t *testing.T) {
	t.Parallel()

	for name, start := range map[string]string{
		"length": "Content-Length: 100\r\n\r\npart",
		"chunks": "Transfer-Encoding: chunked\r\n\r\n4\r\npart\r\n",
	} {
		result := make(chan error, 1)
		began := make(chan struct{})
		server := newServer(t, "https", func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadFull(r.Body, make([]byte, 4))
			close(began)
			_, err := io.Copy(io.Discard, r.Body)
			result <- err
		})
		gate := decrypting(t, server, passAll)
		conn := rawConn(t, gate, server)
		if _, err := fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: %s\r\n%s", server.Listener.Addr(), start); err != nil {
			t.Fatal(err)
		}
		<-began
		_ = conn.Close()
		if err := <-result; err == nil {
			t.Errorf("%s: the upload looks complete", name)
		}
		ends(t, gate)
	}
}

func TestDecryptLeavesCompressionAlone(t *testing.T) {
	t.Parallel()

	server := newServer(t, "https", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", r.Header.Get("Accept-Encoding"))
		_, _ = io.WriteString(w, "not really compressed")
	})
	gate := decrypting(t, server, passAll)
	for _, encoding := range []string{"gzip", "br", ""} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		if encoding != "" {
			req.Header.Set("Accept-Encoding", encoding)
		}
		resp, err := clientOf(t, gate, server).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || string(body) != "not really compressed" || resp.Header.Get("Content-Encoding") != encoding {
			t.Errorf("%q: body = %q, %v, encoding = %q", encoding, body, err, resp.Header.Get("Content-Encoding"))
		}
	}
}
