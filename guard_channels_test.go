package navigo

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/albertocavalcante/navigo/launcher"
)

// channelServer answers for every host over HTTPS and HTTP/2, which some of these
// APIs need. A path under /sink/ must not be requested.
func channelServer(t *testing.T) (server *httptest.Server, received func() []string) {
	t.Helper()

	var mu sync.Mutex
	var got []string
	server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Method+" "+r.Host+r.URL.Path)
		mu.Unlock()

		w.Header().Set("Access-Control-Allow-Origin", "*")
		switch r.URL.Path {
		case "/page", "/preloaded":
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Reporting-Endpoints", `default="/sink/report"`)
			w.Header().Set("Content-Security-Policy-Report-Only", "img-src 'none'; report-to default")
			_, _ = fmt.Fprint(w, "<!doctype html><title>channels</title><body>")
		case "/hints":
			w.Header().Set("Link", "</sink/hint.js>; rel=preload; as=script")
			w.WriteHeader(http.StatusEarlyHints)
			time.Sleep(300 * time.Millisecond)
			w.Header().Del("Link")
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprint(w, "<!doctype html>")
		case "/worker.js":
			w.Header().Set("Content-Type", "text/javascript")
			_, _ = fmt.Fprint(w, `
				addEventListener("install", () => skipWaiting());
				addEventListener("activate", (e) => e.waitUntil(registration.navigationPreload.enable().then(() => clients.claim())));
				addEventListener("fetch", (e) => { if (e.request.mode === "navigate") e.respondWith(e.preloadResponse); });`)
		case "/registers":
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprint(w, `<!doctype html><script>navigator.serviceWorker.register("/hostile.js")
				.then(() => navigator.serviceWorker.ready).then(() => parent.postMessage(1, "*"))</script>`)
		case "/hostile.js":
			w.Header().Set("Content-Type", "text/javascript")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = fmt.Fprintf(w, `
				addEventListener("install", (e) => {
					e.addRoutes([{ condition: { urlPattern: "/sink/raced" }, source: "race-network-and-fetch-handler" }]);
					skipWaiting();
					fetch("/sink/installed", { method: "POST", body: "b" }).catch(() => {});
				});
				addEventListener("activate", (e) => e.waitUntil(clients.claim()));
				addEventListener("fetch", () => {}); // %d`, time.Now().UnixNano())
		case "/.well-known/web-identity":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"provider_urls":["https://%s/fedcm.json"]}`, r.Host)
		case "/fedcm.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"accounts_endpoint":"/sink/accounts","client_metadata_endpoint":"/sink/metadata",
				"id_assertion_endpoint":"/sink/assert","disconnect_endpoint":"/sink/disconnect","login_url":"/page"}`)
		}
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(func() {
		server.CloseClientConnections()
		server.Close()
	})

	return server, func() []string {
		mu.Lock()
		defer mu.Unlock()

		return slices.Clone(got)
	}
}

// channelArgs has every host be the server. A guarded browser finds it by
// guardFor instead.
func channelArgs(server *httptest.Server, guarded bool) []string {
	args := []string{"--ignore-certificate-errors", "--short-reporting-delay"}
	if !guarded {
		args = append(args, "unguarded", "--host-resolver-rules=MAP *.test "+server.Listener.Addr().String()+", MAP * ~NOTFOUND, EXCLUDE 127.0.0.1")
	}

	return args
}

func guardFor(ctx context.Context, t *testing.T, browser *Browser, server *httptest.Server, rule GuardRule) {
	t.Helper()
	if err := browser.Guard(ctx, rule, nil); err != nil {
		t.Fatal(err)
	}
	browser.guard.gate.SetDial(func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	})
}

const speculate = `document.head.append(Object.assign(document.createElement("script"), { type: "speculationrules",
	textContent: '{"prefetch":[{"urls":["/sink/speculation"],"eagerness":"immediate"}]}' }))`

// These requests do not come from a page or worker but from Chrome itself, so
// that the guard is never asked. It can only make sure that they do not happen.
func TestGuardedBrowserHasNoHiddenSenders(t *testing.T) {
	register := `await navigator.serviceWorker.register("/worker.js"); const sw = await navigator.serviceWorker.ready;`
	for _, tt := range []struct {
		name, page, script, sends string
	}{
		{"background fetch", "/page", register + `await sw.backgroundFetch.fetch("id", [new Request("/sink/background", { method: "POST", body: "b" }), "/sink/background"])`, "GET a.test/sink/background"},
		{"navigation preload", "/page", register + `open("/preloaded")`, "GET a.test/preloaded"},
		{"FedCM", "/page", `await navigator.login.setStatus("logged-in").catch(() => {});
			await IdentityCredential.disconnect({ configURL: "https://idp.test/fedcm.json", clientId: "c", accountHint: "b" })`, "POST idp.test/sink/disconnect"},
		{"payment request", "/page", `await new PaymentRequest([{ supportedMethods: "https://pay.test/sink/payment" }],
			{ total: { label: "x", amount: { currency: "USD", value: "1" } } }).canMakePayment()`, "HEAD pay.test/sink/payment"},
		{"speculation rules", "/page", speculate, "GET a.test/sink/speculation"},
		{"early hints", "/hints", ``, "GET a.test/sink/hint.js"},
		{"report", "/page", `document.body.append(Object.assign(new Image(), { src: "/image" }))`, "POST a.test/sink/report"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, guarded := range []bool{false, true} {
				server, received := channelServer(t)
				ctx, _, browser := launchForGuard(t, launcher.Options{Args: channelArgs(server, guarded)})
				if guarded {
					rule := func(_ context.Context, req GuardedRequest) bool {
						return req.Method == http.MethodGet && !strings.Contains(req.URL, "/sink/") && !strings.HasSuffix(req.URL, "/preloaded")
					}
					guardFor(ctx, t, browser, server, rule)
				}
				page := openPage(ctx, t, browser, "https://a.test"+tt.page)
				scriptCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
				_, err := page.Evaluate(scriptCtx, `(async () => { `+tt.script+` })().then(() => 1)`)
				cancel()
				time.Sleep(4 * time.Second)

				got := received()
				if sent := slices.Contains(got, tt.sends); sent == guarded {
					t.Errorf("guarded = %t: %q was sent = %t; script error = %v, received %q", guarded, tt.sends, sent, err, got)
				}
				if guarded && slices.ContainsFunc(got, func(r string) bool { return strings.Contains(r, "/sink/") }) {
					t.Errorf("the server received %q, want nothing under /sink/", got)
				}
			}
		})
	}
}

// Chrome does not ask about the requests of a service worker's static routes or
// for its updates, so one in the profile must be gone.
func TestGuardedBrowserHasNoEarlierServiceWorker(t *testing.T) {
	for _, guarded := range []bool{false, true} {
		t.Run(fmt.Sprintf("guarded=%t", guarded), func(t *testing.T) {
			server, received := channelServer(t)
			profile := t.TempDir()
			options := func(guarded bool) launcher.Options {
				return launcher.Options{UserDataDir: profile, Args: channelArgs(server, guarded)}
			}
			ctx, proc, browser := launchForGuard(t, options(false))
			page := openPage(ctx, t, browser, "https://a.test/page")
			evaluate(ctx, t, page, `navigator.serviceWorker.register("/hostile.js").then(() => navigator.serviceWorker.ready).then(() => 1)`)
			// The profile can also hold one that a frame of another site registered.
			evaluate(ctx, t, page, `new Promise((done) => {
				const frame = Object.assign(document.createElement("iframe"), { src: "https://b.test/registers" });
				addEventListener("message", ({ data }) => done(data), { once: true });
				document.body.append(frame);
			})`)
			time.Sleep(time.Second)
			_ = browser.Close()
			if err := proc.Close(); err != nil {
				t.Fatal(err)
			}
			before := len(received())

			ctx, _, browser = launchForGuard(t, options(guarded))
			if guarded {
				rule := func(_ context.Context, req GuardedRequest) bool { return strings.HasSuffix(req.URL, "/page") }
				guardFor(ctx, t, browser, server, rule)
			}
			page = openPage(ctx, t, browser, "https://a.test/page")
			evaluate(ctx, t, page, `(async () => {
				await fetch("/sink/raced").catch(() => {});
				await (await navigator.serviceWorker.getRegistration())?.update().catch(() => {});
			})().then(() => 1)`)
			time.Sleep(time.Second)

			got := received()[before:]
			for _, request := range []string{"GET a.test/sink/raced", "GET a.test/hostile.js", "POST a.test/sink/installed"} {
				if sent := slices.Contains(got, request); sent == guarded {
					t.Errorf("%q was sent = %t, received %q", request, sent, got)
				}
			}
		})
	}
}

// Speculative loading is turned off in one profile, so that has to be the one
// that is used.
func TestGuardedBrowserUsesPreparedProfile(t *testing.T) {
	server, received := channelServer(t)
	profile := t.TempDir()
	if err := os.Mkdir(filepath.Join(profile, "Profile 1"), 0o700); err != nil {
		t.Fatal(err)
	}
	state := `{"profile":{"last_used":"Profile 1","last_active_profiles":["Profile 1"],"profiles_created":2,
		"info_cache":{"Profile 1":{"name":"P1"},"Default":{"name":"D"}}}}`
	if err := os.WriteFile(filepath.Join(profile, "Local State"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, _, browser := launchForGuard(t, launcher.Options{UserDataDir: profile, Args: channelArgs(server, true)})
	rule := func(_ context.Context, req GuardedRequest) bool { return strings.HasSuffix(req.URL, "/page") }
	guardFor(ctx, t, browser, server, rule)
	page := openPage(ctx, t, browser, "https://a.test/page")
	evaluate(ctx, t, page, speculate)
	time.Sleep(3 * time.Second)
	if got := received(); slices.Contains(got, "GET a.test/sink/speculation") {
		t.Errorf("the server received %q", got)
	}
}
