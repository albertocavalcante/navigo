// Package egress is the way out of a guarded browser: a SOCKS5 proxy on the
// loopback interface that connects only to servers that were allowed.
//
// Chrome is told to use one address for http, one for https and one for all
// else, which is how WebSockets are told apart from requests. What is inside a
// TLS connection stays unknown, so a server is allowed as a whole. A gate opened
// to decrypt is the server of those connections itself, and has a [Handler]
// answer each request.
package egress

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	handshakeTimeout = 10 * time.Second
	dialTimeout      = 30 * time.Second
	closeTimeout     = time.Second
	stallTimeout     = 5 * time.Minute
)

// Replies of a SOCKS5 server, from RFC 1928.
const (
	replyOK          = 0
	replyNotAllowed  = 2
	replyUnreachable = 4
	replyBadCommand  = 7
)

// DialFunc connects to an address of the form host:port.
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// Gate is the proxy of one browser. It refuses all connections until Allow.
type Gate struct {
	listeners map[string]net.Listener // by scheme
	ctx       context.Context         //nolint:containedctx // It ends with the gate, not with a call.
	cancel    context.CancelFunc

	mu      sync.Mutex
	allowed map[string]bool // scheme://host:port
	conns   map[net.Conn]struct{}
	closed  bool
	dial    DialFunc
	refused func(address string)
	stall   time.Duration // how long a server may take nothing of an upload

	identity *identity // nil unless the gate decrypts
	handler  Handler
	roots    *x509.CertPool // nil for the ones of the system
	badCert  func(server string, err error)
}

// other is what Chrome uses for ws and wss, whose servers it asks for like for
// any other, so this one refuses everything.
const other = "socks"

var (
	openMu sync.Mutex
	open   = make(map[*Gate]struct{})
)

// Open starts a gate, which works until Close. With decrypt it sees each request
// rather than only the server.
func Open(decrypt bool) (*Gate, error) {
	ctx, cancel := context.WithCancel(context.Background())
	g := &Gate{
		listeners: make(map[string]net.Listener), ctx: ctx, cancel: cancel,
		allowed: make(map[string]bool), conns: make(map[net.Conn]struct{}),
		dial: (&net.Dialer{Timeout: dialTimeout}).DialContext, stall: stallTimeout,
	}
	if decrypt {
		var err error
		if g.identity, err = newIdentity(); err != nil {
			cancel()
			return nil, fmt.Errorf("open the guard's proxy: %w", err)
		}
	}
	for _, scheme := range []string{"http", "https", other} {
		listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
		if err != nil {
			g.Close()
			return nil, fmt.Errorf("open the guard's proxy: %w", err)
		}
		g.listeners[scheme] = listener
	}
	for scheme, listener := range g.listeners {
		go g.serve(scheme, listener)
	}
	openMu.Lock()
	defer openMu.Unlock()
	open[g] = struct{}{}

	return g, nil
}

// Find returns the gate of this program that a browser with this command line
// was started with, or nil.
func Find(commandLine string) *Gate {
	openMu.Lock()
	defer openMu.Unlock()
	for g := range open {
		if strings.Contains(commandLine, g.proxyRules()) {
			return g
		}
	}

	return nil
}

func (g *Gate) proxyRules() string {
	rules := make([]string, 0, len(g.listeners))
	for _, scheme := range []string{"http", "https", other} {
		rules = append(rules, scheme+"=socks5://"+g.listeners[scheme].Addr().String())
	}

	return strings.Join(rules, ";")
}

// Switches are the ones that leave Chrome no other way out. A proxy also turns
// off WebTransport, which cannot use one.
func (g *Gate) Switches() []string {
	switches := []string{
		"--proxy-server=" + g.proxyRules(),
		// Without this, Chrome connects to the loopback interface by itself.
		"--proxy-bypass-list=<-loopback>",
		// WebRTC would still use UDP, and look up the names that a page gives it.
		"--webrtc-ip-handling-policy=disable_non_proxied_udp",
		"--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE 127.0.0.1",
	}
	if g.identity != nil {
		// Chrome accepts this key for any server, and still refuses all others.
		switches = append(switches, "--ignore-certificate-errors-spki-list="+g.identity.fingerprint)
	}

	return switches
}

// Allow lets the browser connect to the server of an http or https URL from now
// on. URLs of other schemes need no server, and an error means that the server of
// this one cannot be told.
func (g *Gate) Allow(rawURL string) error {
	server, _, err := Split(rawURL)
	if err != nil || server == "" {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.allowed[server] = true

	return nil
}

var defaultPorts = map[string]string{"http": "80", "https": "443"}

// Split returns the server of an http or https URL, as scheme://host:port, and
// what a browser asks that server for, which leaves out the fragment. Both are
// empty for a URL of another scheme.
func Split(rawURL string) (server, target string, err error) {
	scheme, rest, _ := strings.Cut(rawURL, "://")
	port := defaultPorts[scheme]
	if port == "" {
		return "", "", nil
	}
	// Chrome sends paths that Go does not accept, such as "/100%".
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		rest, target = rest[:end], rest[end:]
	}
	target, _, _ = strings.Cut(target, "#")
	if !strings.HasPrefix(target, "/") {
		target = "/" + target
	}
	parsed, err := url.Parse(scheme + "://" + rest)
	if err != nil {
		return "", "", fmt.Errorf("read the server of a URL: %w", err)
	}
	if parsed.Hostname() == "" {
		return "", "", errors.New("read the server of a URL: it has none")
	}
	if parsed.Port() != "" {
		port = parsed.Port()
	}

	return scheme + "://" + address(parsed.Hostname(), port), target, nil
}

func address(host, port string) string {
	return net.JoinHostPort(strings.ToLower(host), port)
}

// OnRefusedSocket has report called, possibly concurrently, with the host:port
// of every WebSocket that is refused, before the browser hears of it.
func (g *Gate) OnRefusedSocket(report func(address string)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refused = report
}

// SetDial replaces how the gate connects, for tests.
func (g *Gate) SetDial(dial DialFunc) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.dial = dial
}

// Close ends all connections and takes no new ones.
func (g *Gate) Close() {
	openMu.Lock()
	delete(open, g)
	openMu.Unlock()

	g.cancel()
	for _, listener := range g.listeners {
		_ = listener.Close()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
	for conn := range g.conns {
		_ = conn.Close()
	}
}

// track has Close end conn as well. It returns false if that is already over.
func (g *Gate) track(conn net.Conn) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		_ = conn.Close()
		return false
	}
	g.conns[conn] = struct{}{}

	return true
}

func (g *Gate) release(conn net.Conn) {
	_ = conn.Close()
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.conns, conn)
}

func (g *Gate) serve(scheme string, listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			if g.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(50 * time.Millisecond) // for example too many open files
			continue
		}
		if g.track(conn) {
			go func() {
				defer g.release(conn)
				g.handle(scheme, conn)
			}()
		}
	}
}

func (g *Gate) handle(scheme string, browser net.Conn) {
	_ = browser.SetDeadline(time.Now().Add(handshakeTimeout))
	target, err := readTarget(browser)
	if err != nil {
		return
	}

	g.mu.Lock()
	allowed, dial, refused, stall := g.allowed[scheme+"://"+target], g.dial, g.refused, g.stall
	g.mu.Unlock()
	if !allowed {
		if scheme == other && refused != nil {
			refused(target)
		}
		_ = reply(browser, replyNotAllowed)
		return
	}

	server, err := dial(g.ctx, "tcp", loopback(target))
	if err != nil {
		_ = browser.SetDeadline(time.Now().Add(handshakeTimeout))
		_ = reply(browser, replyUnreachable)
		return
	}
	if !g.track(server) {
		return
	}
	defer g.release(server)
	if g.identity != nil {
		g.intercept(scheme, target, browser, server)
		return
	}

	_ = browser.SetDeadline(time.Now().Add(handshakeTimeout))
	if err = reply(browser, replyOK); err != nil {
		return
	}
	if scheme == "https" {
		// The browser may open a connection before it has a request for it.
		_ = browser.SetDeadline(time.Time{})
		hello, err := readHello(browser)
		if err != nil {
			return
		}
		if _, err = server.Write(hello); err != nil {
			return
		}
	}
	_ = browser.SetDeadline(time.Time{})
	relay(browser, server, stall)
}

// readTarget reads what a SOCKS5 client sends up to the address it wants, and
// answers all but the last question.
func readTarget(conn net.Conn) (string, error) {
	var start [2]byte
	if _, err := io.ReadFull(conn, start[:]); err != nil {
		return "", err
	}
	if start[0] != 5 {
		return "", errors.New("not SOCKS5")
	}
	if _, err := io.CopyN(io.Discard, conn, int64(start[1])); err != nil {
		return "", err
	}
	if _, err := conn.Write([]byte{5, 0}); err != nil { // no authentication
		return "", err
	}

	var request [4]byte
	if _, err := io.ReadFull(conn, request[:]); err != nil {
		return "", err
	}
	if request[1] != 1 { // CONNECT, the only command for a TCP client
		_ = reply(conn, replyBadCommand)
		return "", errors.New("not a CONNECT")
	}
	length := 0
	switch request[3] {
	case 1:
		length = net.IPv4len
	case 4:
		length = net.IPv6len
	case 3:
		var size [1]byte
		if _, err := io.ReadFull(conn, size[:]); err != nil {
			return "", err
		}
		length = int(size[0])
	default:
		return "", errors.New("unknown kind of address")
	}
	rest := make([]byte, length+2)
	if _, err := io.ReadFull(conn, rest); err != nil {
		return "", err
	}
	host := string(rest[:length])
	if request[3] != 3 {
		host = net.IP(rest[:length]).String()
	}
	// Chrome gives a name for an address too, with the brackets of a URL.
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")

	return address(host, strconv.Itoa(int(binary.BigEndian.Uint16(rest[length:])))), nil
}

// loopback makes localhost of all names under it, as Chrome does, because not
// every system can look those up.
func loopback(target string) string {
	host, port, err := net.SplitHostPort(target)
	name := strings.TrimSuffix(host, ".")
	if err != nil || (name != "localhost" && !strings.HasSuffix(name, ".localhost")) {
		return target
	}

	return net.JoinHostPort("localhost", port)
}

func reply(conn net.Conn, code byte) error {
	_, err := conn.Write([]byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0})

	return err
}

// readHello reads the start of a TLS connection and fails if it is not for
// HTTP. WebRTC also comes this way, for a relay over TCP, but names no protocol.
func readHello(conn net.Conn) ([]byte, error) {
	recorder := &recorder{Conn: conn}
	errDone := errors.New("done")
	server := tls.Server(recorder, &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			if !slices.Contains(hello.SupportedProtos, "http/1.1") {
				return nil, errors.New("not HTTP")
			}
			return nil, errDone
		},
	})
	if err := server.HandshakeContext(context.Background()); !errors.Is(err, errDone) {
		return nil, fmt.Errorf("read the start of a TLS connection: %w", err)
	}

	return recorder.read.Bytes(), nil
}

// recorder keeps what is read, and drops what is written.
type recorder struct {
	net.Conn
	read bytes.Buffer
}

func (r *recorder) Read(p []byte) (int, error) {
	n, err := r.Conn.Read(p)
	r.read.Write(p[:n])

	return n, err
}

func (r *recorder) Write(p []byte) (int, error) { return len(p), nil }

// stallWriter fails a write when the other side takes nothing of it for limit,
// however long all of it takes.
type stallWriter struct {
	conn  net.Conn
	limit time.Duration
}

func (w stallWriter) Write(p []byte) (int, error) {
	written := 0
	for {
		_ = w.conn.SetWriteDeadline(time.Now().Add(w.limit))
		n, err := w.conn.Write(p[written:])
		written += n
		if n == 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
			return written, err
		}
	}
}

// relay copies both ways until one side is done, and a short while longer.
func relay(browser, server net.Conn, stall time.Duration) {
	var both sync.WaitGroup
	both.Go(func() {
		// While a write to the server is stuck, nothing is read from the browser,
		// so the browser being gone cannot be seen. Only a limit ends that.
		if _, err := io.Copy(stallWriter{server, stall}, browser); err == nil {
			closeWrite(server)
		}
		// Chrome closes a connection as a whole, so nobody waits for the rest.
		_ = server.SetReadDeadline(time.Now().Add(closeTimeout))
	})
	both.Go(func() {
		if _, err := io.Copy(browser, server); err != nil {
			// Otherwise an answer that was cut off could look complete.
			if tcp, ok := browser.(*net.TCPConn); ok {
				_ = tcp.SetLinger(0)
			}
			_ = browser.Close()
			// An upload has nowhere to go either, and may be stuck.
			_ = server.Close()
			return
		}
		// An answer can come before the upload is over. Closing at once would
		// reset the connection, and the answer could be lost.
		closeWrite(browser)
		_ = browser.SetReadDeadline(time.Now().Add(closeTimeout))
	})
	both.Wait()
}

func closeWrite(conn net.Conn) {
	if half, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = half.CloseWrite()
	}
}
