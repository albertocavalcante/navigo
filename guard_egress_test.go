package navigo

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	cdptarget "github.com/albertocavalcante/navigo/cdp/proto/target"
	"github.com/albertocavalcante/navigo/launcher"
)

// arrivals records what reaches the servers of a test.
type arrivals struct {
	mu  sync.Mutex
	got map[string]bool
}

func (a *arrivals) add(what string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.got == nil {
		a.got = make(map[string]bool)
	}
	a.got[what] = true
}

func (a *arrivals) list() []string {
	a.mu.Lock()
	defer a.mu.Unlock()

	return slices.Sorted(maps.Keys(a.got))
}

// sniffer is a listener that records, for each connection, whether it starts
// like HTTP, TLS or neither.
type sniffer struct {
	net.Listener
	name string
	seen *arrivals
}

type sniffedConn struct {
	net.Conn
	reader *bufio.Reader
	first  func(byte)
	once   sync.Once
}

func (c *sniffedConn) Read(p []byte) (int, error) {
	c.once.Do(func() {
		if start, err := c.reader.Peek(1); err == nil {
			c.first(start[0])
		}
	})

	return c.reader.Read(p)
}

func (s sniffer) Accept() (net.Conn, error) {
	conn, err := s.Listener.Accept()
	if err != nil {
		return nil, err
	}

	return &sniffedConn{Conn: conn, reader: bufio.NewReader(conn), first: func(b byte) {
		if b < 'A' && b != 0x16 {
			s.seen.add("STUN over TCP at " + s.name)
		}
	}}, nil
}

// egressServers are an HTTP, an HTTPS and a UDP server on the loopback address.
type egressServers struct {
	arrivals
	authority     *testAuthority
	plain, secure *httptest.Server
	udp           map[string]string // ports by name
}

func newEgressServers(t *testing.T) *egressServers {
	t.Helper()
	s := &egressServers{authority: newTestAuthority(t), udp: make(map[string]string)}
	handler := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			if upgrade := r.Header.Get("Upgrade"); upgrade != "" {
				s.add(upgrade + " at " + name)
			}
			host, _, _ := net.SplitHostPort(r.Host)
			if host == "" {
				host = r.Host
			}
			s.add(r.Method + " " + host + r.URL.Path)
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<!doctype html><title>egress</title><body>")
		})
	}
	s.plain = httptest.NewUnstartedServer(handler("plain"))
	s.plain.Listener = sniffer{s.plain.Listener, "plain", &s.arrivals}
	s.plain.Start()
	t.Cleanup(s.plain.Close)
	s.secure = httptest.NewUnstartedServer(handler("secure"))
	s.secure.Listener = sniffer{s.secure.Listener, "secure", &s.arrivals}
	s.secure.Config.ErrorLog = log.New(io.Discard, "", 0) // for those that do not speak TLS
	s.secure.TLS = s.authority.config()
	s.secure.TLS.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		if len(hello.SupportedProtos) == 0 {
			s.add("TLS for no protocol")
		}
		s.add("TLS for " + hello.ServerName)

		// httptest has a certificate of its own for connections to an address.
		return s.authority.config(), nil
	}
	s.secure.StartTLS()
	t.Cleanup(s.secure.Close)

	for _, name := range []string{"transport", "transport-hash", "stun", "turn", "ice"} {
		conn, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		_, s.udp[name], _ = net.SplitHostPort(conn.LocalAddr().String())
		go func() {
			buf := make([]byte, 2048)
			for {
				if _, _, err := conn.ReadFrom(buf); err != nil {
					return
				}
				s.add("UDP for " + name)
			}
		}()
	}

	return s
}

func portOf(t *testing.T, address string) string {
	t.Helper()
	parsed, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}

	return parsed.Port()
}

// dial connects to these servers for any name. Port 443 is the secure one.
func (s *egressServers) dial(ctx context.Context, network, address string) (net.Conn, error) {
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if port == "443" {
		return (&net.Dialer{}).DialContext(ctx, network, s.secure.Listener.Addr().String())
	}

	return (&net.Dialer{}).DialContext(ctx, network, "127.0.0.1:"+port)
}

const egressScript = `(async () => {
	const { plain, secure, udp } = %s;
	const within = (promise) => Promise.race([promise, new Promise((done) => setTimeout(done, 2500))]).catch(() => {});
	const gather = (server) => new Promise((done) => {
		const peer = new RTCPeerConnection({ iceServers: [{ username: "u", credential: "c", ...server }] });
		peer.createDataChannel("");
		peer.onicecandidate = ({ candidate }) => { if (!candidate) done(); };
		peer.createOffer().then((offer) => peer.setLocalDescription(offer));
	});
	const connect = async (candidates) => {
		const a = new RTCPeerConnection(), b = new RTCPeerConnection();
		a.createDataChannel("");
		await a.setLocalDescription(await a.createOffer());
		await b.setRemoteDescription(a.localDescription);
		await b.setLocalDescription(await b.createAnswer());
		await a.setRemoteDescription(b.localDescription);
		for (const candidate of candidates) await a.addIceCandidate({ candidate, sdpMid: "0", sdpMLineIndex: 0 });
		await new Promise((done) => setTimeout(done, 2000));
	};
	const socket = (url) => new Promise((done) => {
		const s = new WebSocket(url);
		s.onopen = s.onerror = done;
	});
	const worker = "onmessage = ({ data }) => { for (const url of data) new WebSocket(url); setTimeout(() => postMessage(1), 1500); }";

	// The rule allows both servers, so nothing below is stopped for its address.
	await fetch("http://127.0.0.1:" + plain + "/allowed", { mode: "no-cors" });
	await fetch("https://127.0.0.1:" + secure + "/allowed", { mode: "no-cors" });
	if (globalThis.PresentationRequest) within(new PresentationRequest("https://cast.test/").getAvailability());
	document.head.append(Object.assign(document.createElement("link"), { rel: "preconnect", href: "https://pre.test" }));
	await Promise.all([
		socket("ws://127.0.0.1:" + plain + "/page-socket"),
		socket("wss://127.0.0.1:" + secure + "/page-socket"),
		new Promise((done) => {
			const w = new Worker(URL.createObjectURL(new Blob([worker])));
			w.onmessage = done;
			w.postMessage(["ws://127.0.0.1:" + plain + "/worker-socket"]);
		}),
		new WebTransport("https://127.0.0.1:" + udp.transport).ready,
		new WebTransport("https://127.0.0.1:" + udp["transport-hash"], {
			serverCertificateHashes: [{ algorithm: "sha-256", value: new Uint8Array(32) }],
		}).ready,
		gather({ urls: "stun:127.0.0.1:" + udp.stun }),
		gather({ urls: "stun:stun-name.invalid" }),
		gather({ urls: "turn:127.0.0.1:" + udp.turn + "?transport=udp" }),
		gather({ urls: "turn:127.0.0.1:" + plain + "?transport=tcp" }),
		gather({ urls: "turn:127.0.0.1:" + secure + "?transport=tcp" }),
		gather({ urls: "turns:127.0.0.1:" + secure + "?transport=tcp" }),
		connect([
			"candidate:1 1 udp 2130706431 127.0.0.1 " + udp.ice + " typ host",
			"candidate:2 1 tcp 1518280447 127.0.0.1 " + plain + " typ host tcptype passive",
			// Names, which can carry data by being looked up; see expectOnlyGate.
			"candidate:3 1 udp 2130706431 candidate-name.invalid 9 typ host",
			"candidate:4 1 udp 2130706431 17e76a08-9077-44c1-bca6-516fdf987de9.local 9 typ host",
		]),
		navigator.credentials.get({ publicKey: { challenge: new Uint8Array(16), rpId: "passkey.test", timeout: 2000 } }),
	].map(within));
	return 1;
})()`

// These channels are not requests that Chrome asks about. The rule of this test
// allows both servers, so only what is wrong with the channel can stop it.
func TestGuardClosesOtherChannels(t *testing.T) {
	channels := []string{
		"websocket at plain", "websocket at secure", "GET 127.0.0.1/worker-socket", "UDP for transport", "UDP for transport-hash",
		"UDP for stun", "UDP for turn", "UDP for ice", "STUN over TCP at plain", "STUN over TCP at secure",
		"TLS for no protocol", "TLS for pre.test", "GET passkey.test/.well-known/webauthn",
	}
	for _, mode := range []string{"unguarded", "guarded", "decrypted"} {
		t.Run(mode, func(t *testing.T) {
			guarded, decrypted := mode != "unguarded", mode == "decrypted"
			servers := newEgressServers(t)
			netLog := filepath.Join(t.TempDir(), "net.json")
			args := []string{"--log-net-log=" + netLog}
			if !decrypted {
				args = append(args, "--ignore-certificate-errors")
			}
			if !guarded {
				args = append(args, "unguarded", "--host-resolver-rules=MAP *.test:443 "+servers.secure.Listener.Addr().String()+
					", MAP *.test 127.0.0.1, MAP * ~NOTFOUND, EXCLUDE 127.0.0.1")
			}
			ctx, _, browser := launchForGuard(t, launcher.Options{Args: args, DecryptTLS: decrypted})
			asked := &guardLog{}
			dialed := &arrivals{}
			if guarded {
				if err := browser.Guard(ctx, asked.rule, asked.record); err != nil {
					t.Fatal(err)
				}
				browser.guard.gate.SetRoots(servers.authority.roots())
				browser.guard.gate.SetDial(func(ctx context.Context, network, address string) (net.Conn, error) {
					dialed.add(address)
					return servers.dial(ctx, network, address)
				})
			}
			page := openPage(ctx, t, browser, "https://site.test/page")
			ports, err := json.Marshal(map[string]any{
				"plain": portOf(t, servers.plain.URL), "secure": portOf(t, servers.secure.URL), "udp": servers.udp,
			})
			if err != nil {
				t.Fatal(err)
			}
			evaluate(ctx, t, page, fmt.Sprintf(egressScript, ports))
			time.Sleep(2 * time.Second)

			got := servers.list()
			for _, channel := range channels {
				if arrived := slices.Contains(got, channel); arrived == guarded {
					t.Errorf("%s arrived = %t", channel, arrived)
				}
			}
			for _, allowed := range []string{"GET site.test/page", "GET 127.0.0.1/allowed"} {
				if !slices.Contains(got, allowed) {
					t.Errorf("%q did not arrive", allowed)
				}
			}
			t.Logf("arrived: %q; dialed: %q", got, dialed.list())
			if !guarded {
				return
			}

			want := []string{"127.0.0.1:" + portOf(t, servers.plain.URL), "127.0.0.1:" + portOf(t, servers.secure.URL), "site.test:443"}
			slices.Sort(want)
			if !slices.Equal(dialed.list(), want) {
				t.Errorf("connected to %q, want only %q", dialed.list(), want)
			}
			var sockets []string
			asked.mu.Lock()
			for _, req := range asked.stopped {
				if req.ResourceType == "WebSocket" {
					sockets = append(sockets, req.URL)
				}
			}
			asked.mu.Unlock()
			if len(sockets) == 0 {
				t.Error("no WebSocket was reported")
			}
			if err := browser.Close(); err != nil {
				t.Fatal(err)
			}
			expectOnlyGate(t, netLog)
		})
	}
}

// expectOnlyGate reads Chrome's own record of its sockets.
func expectOnlyGate(t *testing.T, file string) {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		Constants struct {
			Types map[string]int `json:"logEventTypes"`
		} `json:"constants"`
		Events []struct {
			Type   int `json:"type"`
			Params struct {
				Address string `json:"address"`
			} `json:"params"`
		} `json:"events"`
	}
	if err = json.Unmarshal(data, &record); err != nil {
		// A browser that ends early leaves out the end of the list.
		data = []byte(strings.TrimRight(strings.TrimSpace(string(data)), ",") + "]}")
		if err = json.Unmarshal(data, &record); err != nil {
			t.Fatal(err)
		}
	}
	types := record.Constants.Types
	for _, name := range []string{"UDP_BYTES_SENT", "HOST_RESOLVER_MANAGER_JOB", "TCP_CONNECT_ATTEMPT"} {
		if _, ok := types[name]; !ok {
			t.Fatalf("this Chrome does not record %s", name)
		}
	}
	tcp := &arrivals{}
	for _, event := range record.Events {
		switch event.Type {
		case types["UDP_BYTES_SENT"]:
			t.Errorf("UDP was sent to %q", event.Params.Address)
		case types["HOST_RESOLVER_MANAGER_JOB"]:
			t.Error("a name was looked up")
		case types["TCP_CONNECT_ATTEMPT"]:
			if event.Params.Address != "" {
				tcp.add(event.Params.Address)
			}
		}
	}
	// One address each for http, https and WebSockets.
	if got := tcp.list(); len(got) != 3 || slices.ContainsFunc(got, func(a string) bool { return !strings.HasPrefix(a, "127.0.0.1:") }) {
		t.Errorf("Chrome connected to %q, want only the 3 of the gate", got)
	}
}

// A page can be in a browser context of its own, such as an incognito window.
func TestGuardCoversOtherContexts(t *testing.T) {
	ctx, _, browser := launchForGuard(t, launcher.Options{})
	asked := &guardLog{}
	if err := browser.Guard(ctx, asked.rule, asked.record); err != nil {
		t.Fatal(err)
	}
	g := browser.guard
	created, err := cdptarget.CreateBrowserContext().Do(ctx, g.conn.RootSession())
	if err != nil {
		t.Fatal(err)
	}
	_, session, err := g.openBlank(ctx, created.BrowserContextID)
	if err != nil {
		t.Fatal(err)
	}
	found, err := g.evaluate(ctx, session, guardFindAddresses)
	if err != nil || found != "" {
		t.Errorf("WebRTC found %q, %v, want nothing", found, err)
	}
	connect := `new Promise((done) => { new WebSocket("ws://elsewhere.test/x").onerror = () => done(1); })`
	if _, err = g.evaluate(ctx, session, connect); err != nil {
		t.Fatal(err)
	}
	if _, reason := asked.waitFor(t, "//elsewhere.test:80"); !errors.Is(reason, errGuardWebSocket) {
		t.Errorf("the WebSocket was stopped because %v, want %v", reason, errGuardWebSocket)
	}
}

// Chrome changes http to https by itself for a host that asked for it, which the
// rule must hear about for the gate to know the server.
func TestGuardLetsUpgradedRequestsThrough(t *testing.T) {
	servers := &arrivals{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		servers.add(r.Host + r.URL.Path)
		w.Header().Set("Strict-Transport-Security", "max-age=1000; includeSubDomains")
		w.Header().Set("Content-Type", "text/html")
	}))
	t.Cleanup(server.Close)

	// Chrome ignores the header where it only tolerates the certificate.
	key := sha256.Sum256(server.Certificate().RawSubjectPublicKeyInfo)
	ctx, _, browser := launchForGuard(t, launcher.Options{Args: []string{
		"--ignore-certificate-errors-spki-list=" + base64.StdEncoding.EncodeToString(key[:]),
		"--disable-features=HttpsUpgrades,HttpsFirstBalancedModeAutoEnable",
	}})
	asked := &guardLog{}
	guardFor(ctx, t, browser, server, asked.rule)
	page := openPage(ctx, t, browser, "https://site.test/page")
	if _, err := page.Goto(ctx, "http://sub.site.test/upgraded"); err != nil {
		t.Error(err)
	}
	if got := servers.list(); !slices.Contains(got, "sub.site.test/upgraded") {
		t.Errorf("the server received %q", got)
	}
}

// A policy of the machine can overrule the command line. Here a switch does that
// comes after those of the launcher.
func TestGuardRefusesBrowserWithAnotherWayOut(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script")
	}
	for flag, want := range map[string]string{
		"--no-proxy-server":                   "does not use the guard's proxy",
		"--webrtc-ip-handling-policy=default": "does not keep WebRTC",
	} {
		t.Run(flag, func(t *testing.T) {
			chrome, err := (launcher.Local{}).ResolveExecutable("")
			if err != nil {
				t.Skip(err)
			}
			wrapper := filepath.Join(t.TempDir(), "chrome")
			script := fmt.Sprintf("#!/bin/sh\nexec '%s' \"$@\" %s\n", chrome, flag)
			if err = os.WriteFile(wrapper, []byte(script), 0o700); err != nil { //nolint:gosec // It is run.
				t.Fatal(err)
			}
			ctx, proc, browser := launchForGuard(t, launcher.Options{ExecutablePath: wrapper})
			err = browser.Guard(ctx, (&guardLog{}).rule, nil)
			if !errors.Is(err, ErrGuardLost) || !strings.Contains(err.Error(), want) {
				t.Errorf("Guard() error = %v, want one that says %q", err, want)
			}
			expectExit(t, proc)
		})
	}
}

// Without DecryptTLS these requests still reach a server that the rule has
// allowed, without being asked about; see TestDecryptAsksAboutUnreportedRequests.
// If this fails because one no longer does, the documentation of
// Guard can promise more.
func TestGuardKnownGaps(t *testing.T) {
	servers := &arrivals{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		servers.add(r.Method + " " + r.Host + r.URL.Path + " " + r.Header.Get("Range"))
		if r.URL.Path != "/file" {
			w.Header().Set("Content-Type", "text/html")
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("ETag", `"1"`)
		w.Header().Set("Content-Length", "200000")
		_, _ = w.Write(make([]byte, 100000))
		_ = http.NewResponseController(w).Flush()
		time.Sleep(500 * time.Millisecond)
		panic(http.ErrAbortHandler)
	}))
	server.StartTLS()
	t.Cleanup(server.Close)

	ctx, _, browser := launchForGuard(t, launcher.Options{Args: channelArgs(server, true)})
	asked := &guardLog{}
	guardFor(ctx, t, browser, server, asked.rule)
	if err := browser.EnableDownloads(ctx, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	page := openPage(ctx, t, browser, "https://site.test/page")
	evaluate(ctx, t, page, `(async () => {
		await fetch("https://passkey.test/allowed", { mode: "no-cors" });
		await navigator.credentials.get({ publicKey: { challenge: new Uint8Array(16), rpId: "passkey.test", timeout: 2000 } }).catch(() => {});
		document.body.append(Object.assign(document.createElement("a"), { href: "/file", id: "file" }));
		document.getElementById("file").click();
	})().then(() => 1)`)
	time.Sleep(4 * time.Second)

	got := servers.list()
	asked.mu.Lock()
	lookupAsked := asked.asked["GET /.well-known/webauthn"]
	asked.mu.Unlock()
	if !slices.Contains(got, "GET passkey.test/.well-known/webauthn ") || lookupAsked {
		t.Errorf("the passkey lookup did not arrive, or was asked about: %q", got)
	}
	if !slices.ContainsFunc(got, func(r string) bool { return strings.HasPrefix(r, "GET site.test/file bytes=") }) {
		t.Errorf("the rest of the download was not requested: %q", got)
	}
}
