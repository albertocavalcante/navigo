package navigo

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	cdpdom "github.com/albertocavalcante/navigo/cdp/proto/dom"
	cdptarget "github.com/albertocavalcante/navigo/cdp/proto/target"
	"github.com/albertocavalcante/navigo/internal/egress"
	"github.com/albertocavalcante/navigo/launcher"
)

// guardServer records the requests that reach it and are not plain reads.
type guardServer struct {
	*httptest.Server
	mu  sync.Mutex
	got map[string]int
	all map[string]bool // every request, as method and path
}

func newGuardServer(t *testing.T) *guardServer {
	t.Helper()

	s := &guardServer{got: make(map[string]int), all: make(map[string]bool)}
	mux := http.NewServeMux()
	for path, file := range map[string]string{
		"/page": "page.html", "/lib.js": "lib.js", "/worker.js": "worker.js", "/service.js": "service.js",
	} {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Content-Security-Policy-Report-Only",
				"script-src 'self' 'unsafe-inline'; report-uri /sink/csp-report")
			http.ServeFile(w, r, filepath.Join("testdata", "guard", file))
		})
	}
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			s.record("redirect-" + r.Method)
		}
		http.Redirect(w, r, "/sink/"+r.URL.Query().Get("to"), http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/sink/", func(w http.ResponseWriter, r *http.Request) {
		s.record(strings.TrimPrefix(r.URL.Path, "/sink/"))
		w.WriteHeader(http.StatusNoContent)
	})
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.all[r.Method+" "+r.URL.Path] = true
		s.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)

	return s
}

func (s *guardServer) record(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got[name]++
}

func (s *guardServer) received() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Sorted(maps.Keys(s.got))
}

func (s *guardServer) expectNothing(t *testing.T) {
	t.Helper()
	if got := s.received(); len(got) > 0 {
		t.Errorf("the server received %q, want nothing", got)
	}
}

// guardLog is the rule and the record of these tests: it allows reads outside
// /sink/ and keeps what was stopped by the last part of its path.
type guardLog struct {
	mu      sync.Mutex
	asked   map[string]bool // as method and path
	stopped map[string]GuardedRequest
	reasons map[string]error
}

func (l *guardLog) rule(_ context.Context, req GuardedRequest) bool {
	if parsed, err := url.Parse(req.URL); err == nil {
		l.mu.Lock()
		if l.asked == nil {
			l.asked = make(map[string]bool)
		}
		l.asked[req.Method+" "+parsed.Path] = true
		l.mu.Unlock()
	}

	return req.Method == http.MethodGet && !strings.Contains(req.URL, "/sink/")
}

func (l *guardLog) record(req GuardedRequest, reason error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped == nil {
		l.stopped, l.reasons = make(map[string]GuardedRequest), make(map[string]error)
	}
	name := req.URL
	if parsed, err := url.Parse(req.URL); err == nil && parsed.Scheme != "" {
		name = strings.TrimPrefix(parsed.Path, "/sink/")
	}
	l.stopped[name], l.reasons[name] = req, reason
}

func (l *guardLog) names() []string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.Sorted(maps.Keys(l.stopped))
}

func (l *guardLog) waitFor(t *testing.T, name string) (GuardedRequest, error) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		l.mu.Lock()
		req, ok := l.stopped[name]
		reason := l.reasons[name]
		l.mu.Unlock()
		if ok {
			return req, reason
		}
	}
	t.Fatalf("no stopped request %q was reported, only %q", name, l.names())

	return GuardedRequest{}, nil
}

func launchForGuard(t *testing.T, opts launcher.Options, connect ...ConnectOption) (context.Context, *launcher.Process, *Browser) {
	t.Helper()
	if testing.Short() || os.Getenv("NAVIGO_TEST_CHROME") != "1" {
		t.Skip("set NAVIGO_TEST_CHROME=1 to run with local Chrome")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	opts.Headless = true
	opts.Guarded = !slices.Contains(opts.Args, "unguarded")
	opts.Args = slices.DeleteFunc(opts.Args, func(arg string) bool { return arg == "unguarded" })
	opts.Args = append(opts.Args, "--disable-popup-blocking")
	proc, err := (launcher.Local{}).Launch(ctx, opts)
	if err != nil {
		t.Fatalf("launch local Chrome: %v", err)
	}
	t.Cleanup(func() { _ = proc.Close() })
	browser, err := Connect(ctx, proc.RemoteURL(), connect...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = browser.Close() })

	return ctx, proc, browser
}

func guardedPage(ctx context.Context, t *testing.T, browser *Browser, log *guardLog, address string) *Page {
	t.Helper()
	if err := browser.Guard(ctx, log.rule, log.record); err != nil {
		t.Fatalf("Guard() error = %v", err)
	}

	return openPage(ctx, t, browser, address)
}

func openPage(ctx context.Context, t *testing.T, browser *Browser, address string) *Page {
	t.Helper()
	page, err := browser.NewPage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := page.Goto(ctx, address); err != nil {
		t.Fatal(err)
	}

	return page
}

func evaluate(ctx context.Context, t *testing.T, page *Page, expression string) any {
	t.Helper()
	value, err := page.Evaluate(ctx, expression)
	if err != nil {
		t.Fatal(err)
	}

	return value
}

// sendsByEveryRoute opens the page that sends in every known way, and returns
// once it has had time to.
func sendsByEveryRoute(ctx context.Context, t *testing.T, page *Page, server *guardServer) {
	t.Helper()
	if _, err := page.Goto(ctx, server.URL+"/page", WithWaitUntil(WaitUntilCommit)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	evaluate(ctx, t, page, `navigator.serviceWorker.getRegistration()
		.then(r => r && navigator.serviceWorker.ready.then(() => fetch("/answered-by-service"))).then(() => 1)`)
	if err := page.Close(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
}

// The first run shows what the page sends when nothing stops it, so that the
// second cannot pass because something was never tried.
func TestGuardStopsEverySender(t *testing.T) {
	var sent []string
	t.Run("without a guard", func(t *testing.T) {
		ctx, _, browser := launchForGuard(t, launcher.Options{})
		server := newGuardServer(t)
		allowBeforeGuard(ctx, t, browser, server.URL)
		allowBeforeGuard(ctx, t, browser, strings.Replace(server.URL, "127.0.0.1", "localhost", 1))
		page, err := browser.NewPage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		sendsByEveryRoute(ctx, t, page, server)
		sent = server.received()

		for _, name := range []string{
			"top-fetch", "top-xhr", "form-newtab", "form-frame", "top-beacon", "top-keepalive", "crossframe-fetch",
			"popup-fetch", "popup-noopener-fetch", "worker-firstline", "nested-fetch", "shared-firstline",
			"service-firstline", "service-onfetch", "pagehide-beacon", "pagehide-keepalive", "csp-report",
		} {
			if !slices.Contains(sent, name) {
				t.Errorf("the server did not receive %q, so stopping it would prove nothing", name)
			}
		}
	})
	t.Run("with a guard", func(t *testing.T) {
		ctx, _, browser := launchForGuard(t, launcher.Options{})
		server := newGuardServer(t)
		log := &guardLog{}
		if err := browser.Guard(ctx, log.rule, log.record); err != nil {
			t.Fatalf("Guard() error = %v", err)
		}
		page, err := browser.NewPage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		sendsByEveryRoute(ctx, t, page, server)
		server.expectNothing(t)

		// Nor did anything arrive that the rule was not asked about.
		server.mu.Lock()
		log.mu.Lock()
		if len(server.all) == 0 {
			t.Error("the server received no request at all, the allowed ones included")
		}
		for request := range server.all {
			if !log.asked[request] {
				t.Errorf("the server received %q, which the rule never saw", request)
			}
		}
		log.mu.Unlock()
		server.mu.Unlock()

		if _, reason := log.waitFor(t, "/service.js"); !errors.Is(reason, errGuardServiceWorker) {
			t.Errorf("the service worker was stopped because %v, want %v", reason, errGuardServiceWorker)
		}

		for _, name := range sent {
			if strings.HasPrefix(name, "service-") {
				continue // it was not installed
			}
			// Its first hop is stopped instead.
			if name == "form-redirect" || name == "redirect-POST" {
				name = "/redirect"
			}
			req, reason := log.waitFor(t, name)
			if reason != nil {
				t.Errorf("%s was stopped because %v, want the rule", name, reason)
			}
			if req.Method == http.MethodPost && !strings.HasPrefix(name, "form-") && name != "/redirect" &&
				name != "csp-report" && name != "ping" && string(req.Body) != "b" {
				t.Errorf("%s was reported with body %q, want %q", name, req.Body, "b")
			}
		}
	})
}

func TestGuardReportsBodies(t *testing.T) {
	ctx, _, browser := launchForGuard(t, launcher.Options{})
	server := newGuardServer(t)
	log := &guardLog{}
	page := guardedPage(ctx, t, browser, log, server.URL+"/lib.js")

	big := guardMaxBody + 10
	evaluate(ctx, t, page, `(() => {
		const post = (name, body, more) => fetch("/sink/" + name, { method: "POST", body, ...more }).catch(() => {});
		post("none");
		post("bytes", new Uint8Array([0, 255, 254, 1]));
		post("parts", new Blob(["one ", new Blob(["two"])]));
		post("big", "x".repeat(6 * 1024 * 1024 + 10));
		const form = new FormData();
		form.append("field", "value");
		form.append("file", new File(["contents"], "name.txt"));
		post("form", form);
		post("stream", new Blob(["x"]).stream(), { duplex: "half" });
	})()`)

	for name, want := range map[string]string{"none": "", "bytes": "\x00\xff\xfe\x01", "parts": "one two"} {
		if req, _ := log.waitFor(t, name); string(req.Body) != want || req.BodyIncomplete {
			t.Errorf("%s: body = %q, incomplete = %t, want all of %q", name, req.Body, req.BodyIncomplete, want)
		}
	}
	if req, _ := log.waitFor(t, "form"); !strings.Contains(string(req.Body), "value") || !strings.Contains(string(req.Body), "contents") {
		t.Errorf("form: body = %q, want the field and the file", req.Body)
	}
	if req, _ := log.waitFor(t, "big"); len(req.Body) != guardMaxBody || !req.BodyIncomplete {
		t.Errorf("big: %d of %d bytes, incomplete = %t, want %d and true", len(req.Body), big, req.BodyIncomplete, guardMaxBody)
	}

	if req, _ := log.waitFor(t, "stream"); !req.BodyIncomplete {
		t.Errorf("stream: body = %q, reported as complete", req.Body)
	}

	file := filepath.Join(t.TempDir(), "upload.txt")
	if err := os.WriteFile(file, []byte("from disk"), 0o600); err != nil {
		t.Fatal(err)
	}
	evaluate(ctx, t, page, `document.body.append(Object.assign(document.createElement("input"), { type: "file" }))`)
	input, err := page.QuerySelector(ctx, "input")
	if err != nil {
		t.Fatal(err)
	}
	inputID, err := input.objectID()
	if err != nil {
		t.Fatal(err)
	}
	if err := cdpdom.SetFileInputFiles([]string{file}).WithObjectID(inputID).Do(ctx, page.session); err != nil {
		t.Fatal(err)
	}
	evaluate(ctx, t, page, `(() => { fetch("/sink/disk", { method: "POST", body: document.querySelector("input").files[0] }).catch(() => {}) })()`)
	if req, _ := log.waitFor(t, "disk"); string(req.Body) != "from disk" || req.BodyIncomplete {
		t.Errorf("disk: body = %q, incomplete = %t, want all of the file", req.Body, req.BodyIncomplete)
	}
	server.expectNothing(t)
}

func TestGuardLetsAllowedRequestsThrough(t *testing.T) {
	ctx, _, browser := launchForGuard(t, launcher.Options{})
	server := newGuardServer(t)
	log := &guardLog{}
	rule := func(ctx context.Context, req GuardedRequest) bool {
		return log.rule(ctx, req) || strings.HasSuffix(req.URL, "/sink/allowed")
	}
	if err := browser.Guard(ctx, rule, log.record); err != nil {
		t.Fatal(err)
	}
	page := openPage(ctx, t, browser, server.URL+"/lib.js")

	if got := evaluate(ctx, t, page, `fetch("/sink/allowed", { method: "POST", body: "b" }).then(r => r.status)`); got != 204.0 {
		t.Errorf("status = %v, want 204", got)
	}
	// A route changes the request before the guard sees it.
	cancel, err := page.Route(ctx, "*/lib.js?routed", func(ctx context.Context, req *InterceptedRequest) {
		_ = req.Continue(ctx, WithContinueURL(server.URL+"/sink/routed"), WithContinueMethod(http.MethodPost))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	evaluate(ctx, t, page, `fetch("/lib.js?routed").then(() => 1, () => 0)`)
	_, _ = log.waitFor(t, "routed")

	if got := server.received(); !slices.Equal(got, []string{"allowed"}) {
		t.Errorf("the server received %q, want only the allowed request", got)
	}
}

// keepSending makes a page and a worker send all the time.
func keepSending(ctx context.Context, t *testing.T, page *Page, log *guardLog) {
	t.Helper()
	evaluate(ctx, t, page, `(() => {
		addEventListener("pagehide", () => sends("pagehide"));
		setInterval(() => sends("tick-page"), 20);
		new SharedWorker("/worker.js?who=ticker");
	})()`)
	_, _ = log.waitFor(t, "tick-page-fetch")
	_, _ = log.waitFor(t, "ticker-fetch")
}

func TestGuardHoldsWithoutItsConnection(t *testing.T) {
	ctx, proc, browser := launchForGuard(t, launcher.Options{})
	server := newGuardServer(t)
	log := &guardLog{}
	held := make(chan struct{}, 1)
	rule := func(ctx context.Context, req GuardedRequest) bool {
		if strings.HasSuffix(req.URL, "/undecided") {
			held <- struct{}{}
			<-ctx.Done()
			return true
		}
		return log.rule(ctx, req)
	}
	if err := browser.Guard(ctx, rule, log.record); err != nil {
		t.Fatal(err)
	}
	page := openPage(ctx, t, browser, server.URL+"/page?who=page")
	keepSending(ctx, t, page, log)
	evaluate(ctx, t, page, `(() => { fetch("/sink/undecided", { method: "POST", body: "b" }).catch(() => {}) })()`)
	<-held

	// To Chrome this is the same as the end of this program.
	if err := browser.conn.Close(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	server.expectNothing(t)
	if _, err := browser.NewPage(ctx); err == nil {
		t.Error("NewPage() worked without a connection")
	}

	expectExit(t, proc)
	server.expectNothing(t)
}

func expectExit(t *testing.T, proc *launcher.Process) {
	t.Helper()
	exited := make(chan struct{})
	go func() {
		_ = proc.Wait() // which removes the temporary profile
		close(exited)
	}()
	select {
	case <-exited:
	case <-time.After(60 * time.Second): // it can be slow after a large request
		t.Error("the browser is still running")
		return
	}
	// Chrome's other processes end a little later, and could write to it again.
	time.Sleep(time.Second)
	if _, err := os.Stat(proc.UserDataDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the temporary profile is still there: %v", err)
	}
}

func TestGuardHoldsWhileBrowserIsStopped(t *testing.T) {
	for name, stop := range map[string]func(*Browser, *launcher.Process) error{
		"process first":    func(_ *Browser, proc *launcher.Process) error { return proc.Close() },
		"connection first": func(b *Browser, proc *launcher.Process) error { return errors.Join(b.Close(), proc.Close()) },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, proc, browser := launchForGuard(t, launcher.Options{})
			server := newGuardServer(t)
			log := &guardLog{}
			page := guardedPage(ctx, t, browser, log, server.URL+"/page?who=page")
			keepSending(ctx, t, page, log)
			if err := stop(browser, proc); err != nil {
				t.Error(err)
			}
			time.Sleep(300 * time.Millisecond)
			server.expectNothing(t)
		})
	}
}

// A large body makes a large CDP message, which could end a connection or crash
// the guard's tab, and so let go of the request.
func TestGuardHoldsLargeBodies(t *testing.T) {
	for _, size := range []int{20, 40, 60, 120} {
		t.Run(strconv.Itoa(size)+"MiB", func(t *testing.T) {
			ctx, proc, browser := launchForGuard(t, launcher.Options{})
			server := newGuardServer(t)
			log := &guardLog{}
			page := guardedPage(ctx, t, browser, log, server.URL+"/page?who=page")
			keepSending(ctx, t, page, log)
			_, err := page.Evaluate(ctx, `fetch("/sink/large", { method: "POST", body: new Uint8Array(`+strconv.Itoa(size)+` << 20) }).then(() => 1, () => 0)`)
			if err == nil {
				if req, _ := log.waitFor(t, "large"); req.Method != http.MethodPost || !req.BodyIncomplete {
					t.Errorf("the large request was reported as %s, incomplete = %t", req.Method, req.BodyIncomplete)
				}
			}
			t.Logf("after the large request: %v, guard: %v", err, browser.guardFailure())
			if err := browser.Close(); err != nil && !errors.Is(err, ErrGuardLost) {
				t.Errorf("Close() error = %v", err)
			}
			expectExit(t, proc)
			server.expectNothing(t)
		})
	}
}

func TestGuardClosesBrowserWhenItsTabIsLost(t *testing.T) {
	for name, lose := range map[string]func(context.Context, *Browser){
		"closed": func(ctx context.Context, b *Browser) {
			_, _ = cdptarget.CloseTarget(b.guard.targetID).Do(ctx, b.conn.RootSession())
		},
		"navigated": func(ctx context.Context, b *Browser) {
			_ = b.guard.page.Call(ctx, "Page.navigate", map[string]string{"url": "data:text/html,x"}, nil)
		},
		"crashed": func(ctx context.Context, b *Browser) {
			go func() { _ = b.guard.page.Call(ctx, "Page.crash", nil, nil) }()
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, proc, browser := launchForGuard(t, launcher.Options{})
			server := newGuardServer(t)
			log := &guardLog{}
			page := guardedPage(ctx, t, browser, log, server.URL+"/page?who=page")
			keepSending(ctx, t, page, log)

			lose(ctx, browser)
			if err := browser.Wait(); !errors.Is(err, ErrGuardLost) {
				t.Errorf("Wait() error = %v, want ErrGuardLost", err)
			}
			if _, err := browser.NewPage(ctx); !errors.Is(err, ErrGuardLost) {
				t.Errorf("NewPage() error = %v, want ErrGuardLost", err)
			}
			expectExit(t, proc)
			server.expectNothing(t)
		})
	}
}

// allowBeforeGuard lets a guarded browser reach a server without a rule.
func allowBeforeGuard(ctx context.Context, t *testing.T, browser *Browser, address string) {
	t.Helper()
	var info struct {
		CommandLine string `json:"commandLine"`
	}
	if err := browser.conn.RootSession().Call(ctx, "SystemInfo.getInfo", nil, &info); err != nil {
		t.Fatal(err)
	}
	if err := egress.Find(info.CommandLine).Allow(address); err != nil {
		t.Fatal(err)
	}
}

const registerAndLeave = `navigator.serviceWorker.register("/service.js").then(() => navigator.serviceWorker.ready).then(() => 1)`

// stopServiceWorkers ends the running ones, which are not listed as open then.
func stopServiceWorkers(ctx context.Context, t *testing.T, browser *Browser) {
	t.Helper()
	root := browser.conn.RootSession()
	for range 100 {
		listed, err := cdptarget.GetTargets().WithFilter(cdptarget.TargetFilter{{}}).Do(ctx, root)
		if err != nil {
			t.Fatal(err)
		}
		running := 0
		for _, info := range listed.TargetInfos {
			if info.Type == "service_worker" && strings.HasPrefix(info.URL, "http") {
				running++
				_, _ = cdptarget.CloseTarget(info.TargetID).Do(ctx, root)
			}
		}
		if running == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the service worker is still running")
}

func TestGuardClosesBrowserWhenItCannotBeSet(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	short, cancelShort := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelShort()

	for name, tt := range map[string]struct {
		ctx     context.Context
		options launcher.Options
		before  string // what the page does before the Guard call
		noRule  bool
		want    string
	}{
		"website open":   {ctx: short, before: "1", want: "/lib.js"},
		"service worker": {ctx: short, before: registerAndLeave, want: "service worker"},
		"context ended":  {ctx: canceled, want: "canceled"},
		"not prepared":   {ctx: short, options: launcher.Options{Args: []string{"unguarded"}}, want: "Options.Guarded"},
		"no rule":        {ctx: short, noRule: true, want: "nil rule"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, proc, browser := launchForGuard(t, tt.options)
			server := newGuardServer(t)
			page, err := browser.NewPage(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if tt.before != "" {
				allowBeforeGuard(ctx, t, browser, server.URL)
				if _, err := page.Goto(ctx, server.URL+"/lib.js"); err != nil {
					t.Fatal(err)
				}
				evaluate(ctx, t, page, tt.before)
			}
			if tt.before == registerAndLeave {
				if _, err := page.Goto(ctx, "about:blank"); err != nil {
					t.Fatal(err)
				}
				stopServiceWorkers(ctx, t, browser)
			}

			log := &guardLog{}
			rule := log.rule
			if tt.noRule {
				rule = nil
			}
			if err := browser.Guard(tt.ctx, rule, log.record); !errors.Is(err, ErrGuardLost) || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Guard() error = %v, want ErrGuardLost naming %q", err, tt.want)
			}
			if _, err := browser.NewPage(ctx); !errors.Is(err, ErrGuardLost) {
				t.Errorf("NewPage() error = %v, want ErrGuardLost", err)
			}
			if err := browser.Guard(ctx, log.rule, log.record); err == nil {
				t.Error("a second Guard() worked")
			}
			expectExit(t, proc)
		})
	}
}

func TestCloseDuringGuard(t *testing.T) {
	ctx, proc, browser := launchForGuard(t, launcher.Options{})
	log := &guardLog{}
	guarded := make(chan error, 1)
	go func() { guarded <- browser.Guard(ctx, log.rule, log.record) }()
	time.Sleep(50 * time.Millisecond)
	if err := browser.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
	t.Logf("Guard() error = %v", <-guarded) // it may have been set before Close
	expectExit(t, proc)
}

// Close may come at any moment after the tab is lost, and must not let go of the
// requests before the browser is gone.
func TestGuardHoldsWhenClosedAfterLoss(t *testing.T) {
	for _, delay := range []time.Duration{0, 5 * time.Millisecond, 25 * time.Millisecond, 100 * time.Millisecond, time.Second} {
		for name, stop := range map[string]func(*Browser, context.CancelFunc) error{
			"close":  func(b *Browser, _ context.CancelFunc) error { return b.Close() },
			"cancel": func(b *Browser, cancel context.CancelFunc) error { cancel(); return b.Close() },
		} {
			t.Run(name+" after "+delay.String(), func(t *testing.T) {
				ctx, proc, first := launchForGuard(t, launcher.Options{})
				runCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				browser, err := Connect(runCtx, proc.RemoteURL())
				if err != nil {
					t.Fatal(err)
				}
				server := newGuardServer(t)
				log := &guardLog{}
				page := guardedPage(ctx, t, browser, log, server.URL+"/page?who=page")
				keepSending(ctx, t, page, log)

				_, _ = cdptarget.CloseTarget(browser.guard.targetID).Do(ctx, first.conn.RootSession())
				time.Sleep(delay)
				if err := stop(browser, cancel); err != nil && !errors.Is(err, ErrGuardLost) {
					t.Errorf("Close() error = %v", err)
				}
				expectExit(t, proc)
				server.expectNothing(t)
			})
		}
	}
}

// A service worker that an earlier run left in the profile starts with the site.
func TestGuardStopsWhenRulePanics(t *testing.T) {
	ctx, _, browser := launchForGuard(t, launcher.Options{})
	server := newGuardServer(t)
	log := &guardLog{}
	rule := func(ctx context.Context, req GuardedRequest) bool {
		if req.Method == http.MethodPost {
			panic("rule bug")
		}
		return log.rule(ctx, req)
	}
	if err := browser.Guard(ctx, rule, log.record); err != nil {
		t.Fatal(err)
	}
	page := openPage(ctx, t, browser, server.URL+"/lib.js")
	evaluate(ctx, t, page, `fetch("/sink/panic", { method: "POST" }).then(() => 1, () => 0)`)
	if _, reason := log.waitFor(t, "panic"); reason == nil || !strings.Contains(reason.Error(), "rule bug") {
		t.Errorf("reason = %v, want the panic", reason)
	}
	server.expectNothing(t)
}
