package navigo

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/albertocavalcante/navigo/cdp"
	"github.com/albertocavalcante/navigo/launcher"
)

// testAuthority vouches for the servers of a test.
type testAuthority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newTestAuthority(t *testing.T) *testAuthority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}

	return &testAuthority{cert, key}
}

func (a *testAuthority) roots() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(a.cert)

	return pool
}

// config gives each name a valid certificate, apart from those whose names say
// what is wrong with theirs.
func (a *testAuthority) config() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}, GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		template := &x509.Certificate{
			SerialNumber: big.NewInt(time.Now().UnixNano()), NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: time.Now().Add(time.Hour),
			DNSNames: []string{hello.ServerName}, IPAddresses: []net.IP{{127, 0, 0, 1}},
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		issuer, issuerKey := a.cert, a.key
		switch hello.ServerName {
		case "":
			template.DNSNames = nil
		case "expired.test":
			template.NotAfter = time.Now().Add(-time.Hour)
		case "wrong-name.test":
			template.DNSNames = []string{"other.test"}
		case "self-signed.test":
			issuer, issuerKey = template, key
		}
		der, err := x509.CreateCertificate(rand.Reader, template, issuer, key.Public(), issuerKey)
		if err != nil {
			return nil, err
		}

		return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
	}}
}

var badServers = []string{"expired.test", "wrong-name.test", "self-signed.test"}

// siteServer is every site of a test, over http and https.
type siteServer struct {
	arrivals
	authority     *testAuthority
	plain, secure *httptest.Server
	mu            sync.Mutex
	served        map[string]int // by path
}

var fileContent = bytes.Repeat([]byte("0123456789abcdef"), 20000)

func newSiteServer(t *testing.T) *siteServer {
	t.Helper()
	s := &siteServer{authority: newTestAuthority(t), served: make(map[string]int)}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.served[r.URL.Path]++
		count := s.served[r.URL.Path]
		s.mu.Unlock()
		s.add(strings.TrimSpace(r.Method + " " + r.Host + r.URL.Path + " " + r.Header.Get("Range")))

		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "x-mine")
		switch r.URL.Path {
		case "/file": // the first time it is cut off
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("ETag", `"1"`)
			if count > 1 {
				http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(fileContent))
				return
			}
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", fmt.Sprint(len(fileContent)))
			_, _ = w.Write(fileContent[:len(fileContent)/2])
			_ = http.NewResponseController(w).Flush()
			time.Sleep(500 * time.Millisecond)
			panic(http.ErrAbortHandler)
		case "/redirect":
			http.Redirect(w, r, "https://other.test/echo", http.StatusTemporaryRedirect)
		case "/echo":
			body, _ := io.ReadAll(r.Body) // Go's server cannot do both at once
			_, _ = w.Write(body)
		case "/cookie":
			w.Header().Set("Set-Cookie", "mine=1; Secure; HttpOnly")
			_, _ = io.WriteString(w, r.Header.Get("Cookie"))
		case "/cached":
			w.Header().Set("Cache-Control", "max-age=1000")
			_, _ = io.WriteString(w, "cached")
		case "/strict":
			w.Header().Set("Strict-Transport-Security", "max-age=1000")
		case "/events":
			w.Header().Set("Content-Type", "text/event-stream")
			for i := range 3 {
				_, _ = fmt.Fprintf(w, "data: %d\n\n", i)
				_ = http.NewResponseController(w).Flush()
				time.Sleep(100 * time.Millisecond)
			}
		case "/script.js", "/worker.js":
			w.Header().Set("Content-Type", "text/javascript")
			_, _ = io.WriteString(w, `fetch("/from`+r.URL.Path+`"); globalThis.postMessage && globalThis.document || postMessage(1);`)
		default:
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<!doctype html><title>site</title><body>")
		}
	})
	s.plain = httptest.NewServer(handler)
	t.Cleanup(s.plain.Close)
	s.secure = httptest.NewUnstartedServer(handler)
	s.secure.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.secure.TLS = s.authority.config()
	s.secure.StartTLS()
	t.Cleanup(s.secure.Close)

	return s
}

func (s *siteServer) dial(ctx context.Context, network, address string) (net.Conn, error) {
	server := s.plain
	if strings.HasSuffix(address, ":443") {
		server = s.secure
	}

	return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
}

// decryptLog keeps all requests that its rule is asked about.
type decryptLog struct {
	mu         sync.Mutex
	reported   map[string]int
	unreported map[string]int
	requests   []GuardedRequest
	refused    map[string]error // by URL
	refuse     func(GuardedRequest) bool
}

func (l *decryptLog) rule(_ context.Context, req GuardedRequest) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	asked := &l.reported
	if req.ResourceType == "" {
		asked = &l.unreported
	}
	if *asked == nil {
		*asked = make(map[string]int)
	}
	(*asked)[req.Method+" "+req.URL]++
	l.requests = append(l.requests, req)

	return l.refuse == nil || !l.refuse(req)
}

func (l *decryptLog) stopped(req GuardedRequest, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.refused == nil {
		l.refused = make(map[string]error)
	}
	l.refused[req.URL] = err
}

func decryptedPage(t *testing.T, s *siteServer, asked *decryptLog, address string) (context.Context, *Browser, *Page) {
	t.Helper()
	ctx, _, browser := launchForGuard(t, launcher.Options{DecryptTLS: true})
	if err := browser.Guard(ctx, asked.rule, asked.stopped); err != nil {
		t.Fatal(err)
	}
	browser.guard.gate.SetDial(s.dial)
	browser.guard.gate.SetRoots(s.authority.roots())

	return ctx, browser, openPage(ctx, t, browser, address)
}

// These are the requests of TestGuardKnownGaps, which nothing asks about there.
func TestDecryptAsksAboutUnreportedRequests(t *testing.T) {
	for _, allowed := range []bool{true, false} {
		for _, scheme := range []string{"https", "http"} {
			t.Run(fmt.Sprintf("%s allowed=%t", scheme, allowed), func(t *testing.T) {
				server := newSiteServer(t)
				asked := &decryptLog{refuse: func(req GuardedRequest) bool { return req.ResourceType == "" && !allowed }}
				ctx, browser, page := decryptedPage(t, server, asked, scheme+"://site.test/page")
				if err := browser.EnableDownloads(ctx, t.TempDir()); err != nil {
					t.Fatal(err)
				}
				evaluate(ctx, t, page, `(async () => {
					if (globalThis.PublicKeyCredential) {
						await fetch("https://passkey.test/allowed", { mode: "no-cors" });
						await navigator.credentials.get({ publicKey: { challenge: new Uint8Array(16), rpId: "passkey.test", timeout: 2000 } }).catch(() => {});
					}
					document.body.append(Object.assign(document.createElement("a"), { href: "/file", id: "file" }));
					document.getElementById("file").click();
				})().then(() => 1)`)

				waitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
				defer cancel()
				if allowed {
					download, err := browser.WaitForDownload(waitCtx, DownloadOptions{})
					if err != nil {
						t.Fatal(err)
					}
					data, err := os.ReadFile(download.Path)
					if err != nil || !bytes.Equal(data, fileContent) {
						t.Errorf("the download has %d bytes, %v, or other ones", len(data), err)
					}
				} else {
					time.Sleep(4 * time.Second)
				}

				asked.mu.Lock()
				defer asked.mu.Unlock()
				want := []string{"GET " + scheme + "://site.test/file"}
				if scheme == "https" {
					want = append(want, "GET https://passkey.test/.well-known/webauthn")
				}
				for _, request := range want {
					if asked.unreported[request] == 0 {
						t.Errorf("the rule was not asked about %q", request)
					}
				}
				for request := range asked.unreported {
					if !slices.Contains(want, request) {
						t.Errorf("the rule was asked again about %q", request)
					}
				}
				for _, req := range asked.requests {
					hasRange := slices.ContainsFunc(req.Headers, func(h Header) bool { return h.Name == "Range" })
					if strings.HasSuffix(req.URL, "/file") && hasRange != (req.ResourceType == "") {
						t.Errorf("asked about the file with %v", req.Headers)
					}
				}
				got := server.list()
				unreported := func(r string) bool { return strings.Contains(r, "/.well-known/") || strings.Contains(r, "bytes=") }
				if arrived := slices.ContainsFunc(got, unreported); arrived != allowed {
					t.Errorf("the server received %q", got)
				}
				t.Logf("reported %v, unreported %v, arrived %q", asked.reported, asked.unreported, got)
			})
		}
	}
}

// What a page does in general works, and the rule hears of each request once.
func TestDecryptLeavesReportedRequestsAlone(t *testing.T) {
	server := newSiteServer(t)
	asked := &decryptLog{}
	ctx, browser, page := decryptedPage(t, server, asked, "https://site.test/page")
	got := evaluate(ctx, t, page, `(async () => {
		const text = (url, options) => step(url, fetch(url, options).then((r) => r.text()));
		const step = (name, promise) => Promise.race([promise, new Promise((_, fail) => setTimeout(() => fail(name + " takes too long"), 15000))]);
		const loaded = (tag, properties) => step(properties.src, new Promise((done) => {
			const element = Object.assign(document.createElement(tag), properties);
			element.onload = element.onerror = done;
			document.body.append(element);
		}));
		const big = new Uint8Array(8 << 20).fill(7);
		const echoed = new Uint8Array(await step("big", fetch("/echo", { method: "POST", body: big }).then((r) => r.arrayBuffer())));
		await Promise.all(Array.from({ length: 30 }, (_, i) => text("/many?" + i)));
		await Promise.all(Array.from({ length: 5 }, () => text("/same", { cache: "no-store" })));
		await loaded("script", { src: "/script.js" });
		await loaded("img", { src: "https://other.test/image" });
		await loaded("iframe", { src: "https://other.test/frame" });
		await step("worker", new Promise((done) => { new Worker("/worker.js").onmessage = done; }));
		navigator.sendBeacon("https://other.test/beacon", "b");
		const events = [];
		await step("events", new Promise((done) => {
			const source = new EventSource("/events");
			source.onmessage = ({ data }) => { events.push(data); if (events.length === 3) { source.close(); done(); } };
		}));
		await text("/cookie");
		return JSON.stringify([
			echoed.length === big.length && echoed.every((b) => b === 7),
			await text("/redirect", { method: "POST", body: "moved" }),
			await text("https://other.test/echo", { method: "POST", body: "preflight", headers: { "x-mine": "1" } }),
			await text("/cookie"),
			events.join(),
			(await fetch("/head", { method: "HEAD" })).status,
			await text("/a|b%2f?q=%zz&'x'"),
		].map((x) => typeof x === "string" && x.startsWith("<") ? "page" : x));
	})()`)
	if want := `[true,"moved","preflight","mine=1","0,1,2",200,"page"]`; got != want {
		t.Errorf("the page got %v, want %s", got, want)
	}
	time.Sleep(time.Second)

	asked.mu.Lock()
	defer asked.mu.Unlock()
	if len(asked.unreported) > 0 {
		t.Errorf("the rule was asked again about %v", asked.unreported)
	}
	for request, times := range asked.reported {
		want := 1
		switch {
		case strings.HasSuffix(request, "/same"):
			want = 5
		case strings.HasSuffix(request, "/cookie"), strings.HasSuffix(request, "POST https://other.test/echo"):
			want = 2
		}
		if times != want {
			t.Errorf("the rule was asked %d times about %q, want %d", times, request, want)
		}
	}
	browser.guard.passes.mu.Lock()
	t.Logf("%d requests, %d passes not used", len(asked.requests), len(browser.guard.passes.open))
	browser.guard.passes.mu.Unlock()
}

func TestDecryptFailsOnBadServerCertificate(t *testing.T) {
	server := newSiteServer(t)
	asked := &decryptLog{}
	ctx, _, page := decryptedPage(t, server, asked, "https://site.test/page")
	for _, name := range badServers {
		if _, err := page.Goto(ctx, "https://"+name+"/"); err == nil {
			t.Errorf("%s loaded", name)
		} else {
			t.Logf("%s: %v", name, err)
		}
	}
	time.Sleep(200 * time.Millisecond)
	asked.mu.Lock()
	defer asked.mu.Unlock()
	for _, name := range badServers {
		if err := asked.refused["https://"+name+":443"]; err == nil || !strings.Contains(err.Error(), "x509") {
			t.Errorf("%s was reported with %v", name, err)
		}
	}
	if got := server.list(); !slices.Equal(got, []string{"GET site.test/favicon.ico", "GET site.test/page"}) && !slices.Equal(got, []string{"GET site.test/page"}) {
		t.Errorf("the server received %q", got)
	}
}

// Chrome is told to accept one key. Here switches that come after those of the
// launcher have it connect to servers with others by itself.
func TestDecryptingBrowserAcceptsNoOtherCertificate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script")
	}
	chrome, err := (launcher.Local{}).ResolveExecutable("")
	if err != nil {
		t.Skip(err)
	}
	server := newSiteServer(t)
	wrapper := filepath.Join(t.TempDir(), "chrome")
	script := fmt.Sprintf("#!/bin/sh\nexec '%s' \"$@\" --no-proxy-server '--host-resolver-rules=MAP *.test %s'\n", chrome, server.secure.Listener.Addr())
	if err = os.WriteFile(wrapper, []byte(script), 0o700); err != nil { //nolint:gosec // It is run.
		t.Fatal(err)
	}
	ctx, _, browser := launchForGuard(t, launcher.Options{ExecutablePath: wrapper, DecryptTLS: true})
	page, err := browser.NewPage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range append(badServers, "unknown-authority.test") {
		if _, err := page.Goto(ctx, "https://"+name+"/"); err == nil || !strings.Contains(err.Error(), "ERR_CERT_") {
			t.Errorf("%s: error = %v, want one about the certificate", name, err)
		} else {
			t.Logf("%s: %v", name, err)
		}
	}
	if got := server.list(); len(got) > 0 {
		t.Errorf("the server received %q", got)
	}
}

// pageEffects is what a page can see of how its certificate was accepted, and
// what a person sees.
type pageEffects struct {
	Cached, Passkey, SecurityState, Issuer, HSTS, Protocol string
}

// These depend on how Chrome is told to accept a certificate, and are why it is
// told a key, rather than to ignore errors.
func TestDecryptPageEffects(t *testing.T) {
	want := map[string]pageEffects{
		"decrypted": {Cached: "1", Passkey: "created", SecurityState: "secure", Issuer: "navigo", HSTS: "upgraded", Protocol: "http/1.1"},
		"errors ignored": {
			Cached: "2", Passkey: "created", SecurityState: "insecure-broken", HSTS: "not upgraded", Protocol: "http/1.1",
		},
	}
	for name, options := range map[string]launcher.Options{
		"decrypted":      {DecryptTLS: true},
		"errors ignored": {Args: []string{"--ignore-certificate-errors"}},
	} {
		t.Run(name, func(t *testing.T) {
			server := newSiteServer(t)
			ctx, _, browser := launchForGuard(t, options)
			asked := &decryptLog{}
			if err := browser.Guard(ctx, asked.rule, asked.stopped); err != nil {
				t.Fatal(err)
			}
			browser.guard.gate.SetDial(server.dial)
			browser.guard.gate.SetRoots(server.authority.roots())
			page, err := browser.NewPage(ctx)
			if err != nil {
				t.Fatal(err)
			}
			events, unsubscribe := page.session.SubscribeLossless()
			defer unsubscribe()
			for _, method := range []string{"Security.enable", "WebAuthn.enable"} {
				if err := page.session.Call(ctx, method, nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			if err := page.session.Call(ctx, "WebAuthn.addVirtualAuthenticator", map[string]any{"options": map[string]any{
				"protocol": "ctap2", "transport": "internal", "hasResidentKey": true, "hasUserVerification": true, "isUserVerified": true,
			}}, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := page.Goto(ctx, "https://site.test/page"); err != nil {
				t.Fatal(err)
			}
			got := pageEffects{}
			read := func(into *string, script string) {
				t.Helper()
				*into = fmt.Sprint(evaluate(ctx, t, page, script))
			}
			evaluate(ctx, t, page, `fetch("/cached").then((r) => r.text()).then(() => fetch("/cached")).then((r) => r.text())`)
			server.mu.Lock()
			got.Cached = fmt.Sprint(server.served["/cached"])
			server.mu.Unlock()
			read(&got.Protocol, `performance.getEntriesByType("navigation")[0].nextHopProtocol`)
			read(&got.Passkey, `navigator.credentials.create({ publicKey: {
				challenge: new Uint8Array(16), rp: { name: "x", id: "site.test" }, user: { id: new Uint8Array(4), name: "u", displayName: "u" },
				pubKeyCredParams: [{ type: "public-key", alg: -7 }], timeout: 5000,
			} }).then(() => "created", (e) => e.name)`)

			got.SecurityState, got.Issuer = securityState(t, events)

			if _, err := page.Goto(ctx, "https://strict.test/strict"); err != nil {
				t.Fatal(err)
			}
			_, _ = page.Goto(ctx, "http://strict.test/again")
			got.HSTS = "not upgraded"
			if address := evaluate(ctx, t, page, `location.href`); address == "https://strict.test/again" {
				got.HSTS = "upgraded"
			}
			t.Logf("%+v", got)
			if got != want[name] {
				t.Errorf("effects = %+v, want %+v", got, want[name])
			}
		})
	}
}

func securityState(t *testing.T, events <-chan cdp.Event) (state, issuer string) {
	t.Helper()
	for {
		select {
		case event := <-events:
			if event.Method != "Security.visibleSecurityStateChanged" {
				continue
			}
			var changed struct {
				Visible struct {
					State       string `json:"securityState"`
					Certificate *struct {
						Issuer string `json:"issuer"`
					} `json:"certificateSecurityState"`
				} `json:"visibleSecurityState"`
			}
			if err := json.Unmarshal(event.Params, &changed); err != nil {
				t.Fatal(err)
			}
			if changed.Visible.Certificate != nil {
				state, issuer = changed.Visible.State, changed.Visible.Certificate.Issuer
			}
		case <-time.After(time.Second):
			return state, issuer
		}
	}
}
