package egress

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// maxHead is the most that the first line and the headers of a request may take.
const maxHead = 1 << 20

// Handler answers one request of the browser, with the answer of send or with
// one of its own. An error ends the connection, which the browser sees as a
// network error.
//
// address is what the request asks for: the scheme, host and port that the gate
// is connected to, and the path and query that are sent, byte for byte. The URL
// of req is only for sending, because Go cannot hold all that Chrome sends. send
// goes to that same server only. It may be called while the browser still sends
// the body.
type Handler func(address string, req *http.Request, send func(*http.Request) (*http.Response, error)) (*http.Response, error)

// Decrypts reports whether the gate sees requests, so that Handle has an effect.
func (g *Gate) Decrypts() bool { return g.identity != nil }

// Handle sets who answers the requests, possibly concurrently. Until then they
// are refused.
func (g *Gate) Handle(handler Handler) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.handler = handler
}

// OnBadCertificate has report called, possibly concurrently, with the
// scheme://host:port of a server whose certificate is not valid.
func (g *Gate) OnBadCertificate(report func(server string, err error)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.badCert = report
}

// SetRoots replaces the authorities that may vouch for a server, for tests.
func (g *Gate) SetRoots(roots *x509.CertPool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.roots = roots
}

// Refusal is the answer to a request that must not be sent. Ending the
// connection instead would have Chrome send it again.
func Refusal(req *http.Request) *http.Response {
	return &http.Response{
		StatusCode: http.StatusForbidden, Request: req, Body: http.NoBody,
		Header: http.Header{"Cache-Control": {"no-store"}},
	}
}

// intercept is the server for the browser, and the browser for the server.
//
// Each connection of the browser has one of its own to the server. Chrome keeps
// apart what belongs to different sites and to requests without cookies, and a
// server can tie a login to a connection.
func (g *Gate) intercept(scheme, target string, browser, server net.Conn) {
	// Before anything is sent, so that a bad certificate fails the connection.
	first, err := g.secure(g.ctx, scheme, target, server)
	_ = browser.SetDeadline(time.Now().Add(handshakeTimeout))
	if err != nil {
		_ = reply(browser, replyUnreachable)
		return
	}
	if err = reply(browser, replyOK); err != nil {
		return
	}
	// The browser may open a connection before it has a request for it.
	_ = browser.SetDeadline(time.Time{})

	s := &session{gate: g, scheme: scheme, target: target, raw: browser, browser: browser}
	if scheme == "https" {
		host, _, _ := net.SplitHostPort(target)
		secured := tls.Server(browser, g.identity.serverConfig(host))
		if err = secured.HandshakeContext(g.ctx); err != nil {
			return
		}
		s.browser = secured
	}

	connections := make(chan net.Conn, 1)
	connections <- first
	connect := func(ctx context.Context, _, _ string) (net.Conn, error) {
		select {
		case conn := <-connections:
			return conn, nil
		default: // the server has ended it
			return g.connect(ctx, scheme, target)
		}
	}
	transport := &http.Transport{
		DialContext: connect, DialTLSContext: connect, DisableCompression: true, MaxIdleConnsPerHost: 1,
	}
	defer transport.CloseIdleConnections()
	s.transport = transport

	s.head = &headLimit{conn: s.browser}
	s.reader = bufio.NewReader(s.head)
	s.serve()
}

func (g *Gate) connect(ctx context.Context, scheme, target string) (net.Conn, error) {
	g.mu.Lock()
	dial := g.dial
	g.mu.Unlock()
	conn, err := dial(ctx, "tcp", loopback(target))
	if err != nil {
		return nil, err
	}
	if !g.track(conn) {
		return nil, net.ErrClosed
	}

	return g.secure(ctx, scheme, target, conn)
}

// secure makes a connection ready for requests, and closes it on failure. For
// https that includes checking who the server is, which the browser cannot do.
func (g *Gate) secure(ctx context.Context, scheme, target string, conn net.Conn) (net.Conn, error) {
	g.mu.Lock()
	roots, badCert, stall := g.roots, g.badCert, g.stall
	g.mu.Unlock()

	steady := &steadyConn{Conn: conn, limit: stall, release: func() { g.release(conn) }}
	if scheme != "https" {
		return steady, nil
	}
	host, _, _ := net.SplitHostPort(target)
	client := tls.Client(steady, &tls.Config{
		ServerName: host, RootCAs: roots, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"},
	})
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	if err := client.HandshakeContext(ctx); err != nil {
		_ = steady.Close()
		var invalid *tls.CertificateVerificationError
		if errors.As(err, &invalid) && badCert != nil {
			badCert(scheme+"://"+target, err)
		}

		return nil, fmt.Errorf("secure the connection to the server: %w", err)
	}

	return client, nil
}

// steadyConn fails a write that the server takes nothing of for too long; see
// stallWriter. That has to be under TLS, which cannot go on after a timeout.
type steadyConn struct {
	net.Conn
	limit   time.Duration
	limited atomic.Bool // TLS has set a deadline, for its last message
	release func()
}

func (c *steadyConn) Write(p []byte) (int, error) {
	if c.limited.Load() {
		return c.Conn.Write(p)
	}

	return stallWriter{c.Conn, c.limit}.Write(p)
}

func (c *steadyConn) SetWriteDeadline(t time.Time) error {
	c.limited.Store(!t.IsZero())

	return c.Conn.SetWriteDeadline(t)
}

func (c *steadyConn) Close() error {
	c.release()

	return nil
}

// session is one connection of the browser, with the requests on it one after
// the other.
type session struct {
	gate           *Gate
	scheme, target string
	raw            net.Conn // the connection of the browser
	browser        net.Conn // what is in it once decrypted
	head           *headLimit
	reader         *bufio.Reader // of browser, through head
	transport      *http.Transport
}

func (s *session) serve() {
	s.head.left = maxHead
	for {
		req, address, buffered, err := s.read()
		if err != nil || !s.exchange(req, address, buffered) {
			return
		}
	}
}

// read returns the next request. What a request consists of is decided here, by
// net/http, and it is written anew from that. So the server cannot understand it
// in another way than the handler, or find a second one in it.
func (s *session) read() (req *http.Request, address string, buffered *bufio.Reader, err error) {
	line, err := s.reader.ReadString('\n')
	if err != nil {
		return nil, "", nil, err
	}
	method, rest, _ := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
	target, version, _ := strings.Cut(rest, " ")
	odd := func(r rune) bool { return r <= ' ' || r == '#' || r >= 0x7f }
	if version != "HTTP/1.1" || method == http.MethodConnect || !strings.HasPrefix(target, "/") || strings.ContainsFunc(target, odd) {
		return nil, "", nil, errors.New("not a request that a browser sends")
	}

	// Go would refuse paths such as "/100%", so it gets another one to read.
	buffered = bufio.NewReader(io.MultiReader(strings.NewReader(method+" / HTTP/1.1\r\n"), s.reader))
	if req, err = http.ReadRequest(buffered); err != nil {
		return nil, "", nil, err
	}
	s.head.left = -1

	// The host decides which site of the server is meant, so it has to be the one
	// that the connection was allowed for.
	server, _, err := Split(s.scheme + "://" + req.Host)
	if err != nil || strings.ContainsAny(req.Host, "/?#@") || server != s.scheme+"://"+s.target {
		return nil, "", nil, errors.New("the request is for another server than the connection")
	}
	host := strings.TrimSuffix(s.target, ":"+defaultPorts[s.scheme])
	req.URL = sendable(s.scheme, host, target)
	req.RequestURI = ""

	return req, s.scheme + "://" + host + target, buffered, nil
}

// sendable returns a URL that Go sends as target, without changing a byte.
func sendable(scheme, host, target string) *url.URL {
	if !strings.HasPrefix(target, "//") {
		return &url.URL{Scheme: scheme, Host: host, Opaque: target}
	}
	path, query, hasQuery := strings.Cut(target, "?")
	if plain, err := url.PathUnescape(path); err == nil {
		u := &url.URL{Scheme: scheme, Host: host, Path: plain, RawPath: path, RawQuery: query, ForceQuery: hasQuery}
		if u.RequestURI() == target {
			return u
		}
	}

	// It sends all of the URL then, which servers have to accept too.
	return &url.URL{Scheme: scheme, Host: host, Opaque: "//" + host + target}
}

// exchange has one request answered, and reports whether another may follow.
func (s *session) exchange(req *http.Request, address string, buffered *bufio.Reader) bool {
	ctx, cancel := context.WithCancel(s.gate.ctx)
	defer cancel()

	upgrade := req.Header.Get("Upgrade") != ""
	removeConnectionHeaders(req.Header)
	body := &requestBody{ReadCloser: req.Body}
	more := make(chan struct{}) // closed when the browser sends on, or is gone
	body.end = func() {
		// A browser waits for the answer before it sends the next request.
		body.ended.Store(buffered.Buffered() == 0)
		s.head.left = maxHead
		go func() {
			defer close(more)
			if _, err := s.reader.Peek(1); err != nil {
				cancel()
			}
		}()
	}
	if req.Body == http.NoBody {
		body.end()
	} else {
		req.Body = body
	}

	resp, err := s.answer(address, req.WithContext(ctx), upgrade)
	if err != nil {
		s.abort()
		return false
	}
	defer func() { _ = resp.Body.Close() }()

	removeConnectionHeaders(resp.Header)
	resp.Proto, resp.ProtoMajor, resp.ProtoMinor = "HTTP/1.1", 1, 1
	framed := resp.ContentLength >= 0 || len(resp.TransferEncoding) > 0
	resp.Close = resp.Close || req.Close || !body.ended.Load() || !framed
	out := bufio.NewWriter(s.browser)
	resp.Body = &flushingBody{ReadCloser: resp.Body, out: out}
	if err = resp.Write(struct{ io.Writer }{out}); err == nil {
		err = out.Flush()
	}
	if err != nil && (!framed || ctx.Err() != nil || out.Flush() != nil) {
		// Otherwise an answer that was cut off could look complete.
		s.abort()
		return false
	}
	// With a length or chunks the browser can tell that an answer was cut off. It
	// then keeps what it has, and goes on with a download from there, which it
	// does not after a reset.
	if err != nil || resp.Close {
		s.finish()
		return false
	}
	<-more

	return true
}

func (s *session) answer(address string, req *http.Request, upgrade bool) (*http.Response, error) {
	s.gate.mu.Lock()
	handler, refused := s.gate.handler, s.gate.refused
	s.gate.mu.Unlock()

	if upgrade {
		// After one, what is sent are no requests.
		if refused != nil {
			refused(s.target)
		}

		return Refusal(req), nil
	}
	if handler == nil {
		return Refusal(req), nil
	}
	resp, err := handler(address, req, s.send)
	if err == nil && resp.StatusCode == http.StatusSwitchingProtocols {
		_ = resp.Body.Close()
		return nil, errors.New("the server changed the protocol without being asked")
	}

	return resp, err
}

// send drops interim answers. Chrome does not ask for any, and early hints would
// have it send requests that cannot be stopped.
func (s *session) send(req *http.Request) (*http.Response, error) {
	if _, ok := req.Header["User-Agent"]; !ok {
		req.Header.Set("User-Agent", "") // or Go adds its own
	}

	return s.transport.RoundTrip(req)
}

// finish ends the connection after a whole answer. Closing at once while the
// browser is still sending would reset it, and the answer could be lost.
func (s *session) finish() {
	closeWrite(s.browser)
	closeWrite(s.raw)
	_ = s.raw.SetReadDeadline(time.Now().Add(closeTimeout))
	_, _ = io.Copy(io.Discard, s.raw)
}

func (s *session) abort() {
	if tcp, ok := s.raw.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	_ = s.raw.Close()
}

// removeConnectionHeaders drops what is about one connection and not the request
// or answer on it.
func removeConnectionHeaders(headers http.Header) {
	for _, value := range headers["Connection"] {
		for name := range strings.SplitSeq(value, ",") {
			headers.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range []string{"Connection", "Keep-Alive", "Proxy-Connection", "Proxy-Authorization", "Te", "Upgrade"} {
		headers.Del(name)
	}
}

// headLimit reads from a connection, at most left bytes unless that is negative.
type headLimit struct {
	conn net.Conn
	left int
}

func (l *headLimit) Read(p []byte) (int, error) {
	if l.left < 0 {
		return l.conn.Read(p)
	}
	if l.left == 0 {
		return 0, errors.New("the headers of the request are too large")
	}
	n, err := l.conn.Read(p[:min(len(p), l.left)])
	l.left -= n

	return n, err
}

// requestBody calls end once all of it has been read.
type requestBody struct {
	io.ReadCloser
	end   func()
	ended atomic.Bool // and nothing came after it
	done  bool
}

func (b *requestBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) && !b.done {
		b.done = true
		b.end()
	}

	return n, err
}

// Close does not read the rest, which net/http would. The connection ends then.
func (b *requestBody) Close() error { return nil }

// flushingBody sends what there is before it waits for more.
type flushingBody struct {
	io.ReadCloser
	out *bufio.Writer
}

func (b *flushingBody) Read(p []byte) (int, error) {
	if err := b.out.Flush(); err != nil {
		return 0, err
	}

	return b.ReadCloser.Read(p)
}
