package navigo

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/albertocavalcante/navigo/launcher"
)

func localObserverPage(t *testing.T) (context.Context, *Page, []byte, func() error) {
	t.Helper()
	if testing.Short() || os.Getenv("NAVIGO_TEST_CHROME") != "1" {
		t.Skip("set NAVIGO_TEST_CHROME=1 to run with local Chrome")
	}
	html, err := os.ReadFile("testdata/observer.html")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	proc, err := (launcher.Local{}).Launch(ctx, launcher.Options{Headless: true})
	if err != nil {
		t.Fatalf("launch local Chrome: %v", err)
	}
	stop := sync.OnceValue(proc.Close)
	t.Cleanup(func() {
		if closeErr := stop(); closeErr != nil {
			t.Errorf("close local Chrome: %v", closeErr)
		}
	})
	browser, err := Connect(ctx, proc.RemoteURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = browser.Close() })
	page, err := browser.NewPage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, page, html, stop
}

// Each observer has its own expected window. Count the server's requests
// independently, since observer counters alone cannot detect a missing request.
func TestNetworkObserverWithLocalChrome(t *testing.T) {
	ctx, page, html, _ := localObserverPage(t)
	var hits [2]atomic.Int32
	mux := http.NewServeMux()
	for i, doc := range []struct {
		path   string
		status int
	}{{"/first", http.StatusOK}, {"/second", http.StatusCreated}} {
		mux.HandleFunc("GET "+doc.path, func(w http.ResponseWriter, _ *http.Request) {
			hits[i].Add(1)
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(doc.status)
			_, _ = w.Write(html)
		})
	}
	server := httptest.NewServer(mux)
	defer server.Close()

	observe := func() *NetworkObserver {
		t.Helper()
		o, err := page.ObserveNetwork(ctx, WithNetworkObserverBuffer(128))
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	firstURL, secondURL := server.URL+"/first", server.URL+"/second"
	documents := map[string]int{firstURL: http.StatusOK, secondURL: http.StatusCreated}
	both := observe()
	defer both.Close()
	first := observe()
	defer first.Close()
	if _, err := page.Goto(ctx, firstURL); err != nil {
		t.Fatal(err)
	}
	checkChromeWindow(t, ctx, first, documents, firstURL)
	stopped := first.Stats()

	second := observe()
	defer second.Close()
	if _, err := page.Goto(ctx, secondURL); err != nil {
		t.Fatal(err)
	}
	checkChromeWindow(t, ctx, second, documents, secondURL)
	checkChromeWindow(t, ctx, both, documents, firstURL, secondURL)
	if first.Stats() != stopped {
		t.Error("closed observer changed after the second navigation")
	}
	for i := range hits {
		if n := hits[i].Load(); n != 1 {
			t.Errorf("document %d received %d server requests, want 1", i+1, n)
		}
	}
}

// Follow only the two fixture documents. Chrome can also emit unrelated
// events, including favicon requests. Count all deliveries when draining.
func checkChromeWindow(t *testing.T, ctx context.Context, o *NetworkObserver, documents map[string]int, want ...string) {
	t.Helper()
	var delivered uint64
	var id string
	completed := make(map[string]bool)
	var responded bool
	var finished int
	for {
		select {
		case <-ctx.Done():
			t.Fatalf("timed out after %d of %d documents", finished, len(want))
		case event, ok := <-o.Events():
			if !ok {
				checkChromeAccounting(t, o, delivered, context.Canceled)
				if finished != len(want) {
					t.Fatalf("observer ended after %d of %d documents", finished, len(want))
				}
				return
			}
			delivered++
			switch event.Kind {
			case NetworkEventRequestStarted, NetworkEventResponseReceived:
				status, fixture := documents[event.URL]
				if !fixture {
					continue
				}
				if finished == len(want) || event.URL != want[finished] {
					t.Fatalf("unexpected fixture event after %d documents", finished)
				}
				if event.Kind == NetworkEventRequestStarted {
					if id != "" || event.RequestID == "" || completed[event.RequestID] || event.Method != http.MethodGet {
						t.Fatal("missing ID, wrong method or duplicate request")
					}
					id = event.RequestID
				} else {
					if id == "" || id != event.RequestID || responded || event.Status != status {
						t.Fatal("unexpected or duplicate fixture response")
					}
					responded = true
				}
			case NetworkEventLoadingFinished, NetworkEventLoadingFailed:
				if completed[event.RequestID] {
					t.Fatal("duplicate terminal event for fixture request")
				}
				if id == "" || id != event.RequestID {
					continue
				}
				if !responded || event.Kind == NetworkEventLoadingFailed {
					t.Fatal("fixture request failed or ended without a response")
				}
				completed[id] = true
				finished++
				id, responded = "", false
				if finished == len(want) {
					o.Close()
				}
			}
		}
	}
}

func checkChromeAccounting(t *testing.T, o *NetworkObserver, delivered uint64, wantErr error) {
	t.Helper()
	stats := o.Stats()
	assertNetworkObserverAccounting(t, stats)
	if !errors.Is(o.Err(), wantErr) || stats.Delivered != delivered ||
		stats.RawDropped+stats.Dropped+stats.Rejected+stats.Abandoned != 0 {
		t.Fatalf("read %d events, final stats %+v, error %v", delivered, stats, o.Err())
	}
}

// Chrome reuses a request ID for a redirect. A separate fetch receives
// HTTP 200 but fails while reading the deliberately short response.
func TestNetworkOutcomesWithLocalChrome(t *testing.T) {
	ctx, page, html, _ := localObserverPage(t)
	var redirects, pages, partials atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /redirect", func(w http.ResponseWriter, r *http.Request) {
		redirects.Add(1)
		http.Redirect(w, r, "/page", http.StatusFound)
	})
	mux.HandleFunc("GET /page", func(w http.ResponseWriter, _ *http.Request) {
		pages.Add(1)
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write(html)
	})
	mux.HandleFunc("GET /partial", func(w http.ResponseWriter, _ *http.Request) {
		partials.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", "10")
		_, _ = w.Write([]byte("short"))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	o, err := page.ObserveNetwork(ctx, WithNetworkObserverBuffer(128))
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	if _, err = page.Goto(ctx, server.URL+"/redirect"); err != nil {
		t.Fatal(err)
	}
	outcome, err := page.Evaluate(ctx, `fetch('/partial').then(async response => {
		try {
			await response.arrayBuffer();
			return 'complete';
		} catch {
			return 'body failed';
		}
	})`)
	if err != nil || outcome != "body failed" {
		t.Fatalf("expected the browser to reject the short body, got %v (%v)", outcome, err)
	}
	if redirects.Load() != 1 || pages.Load() != 1 || partials.Load() != 1 {
		t.Fatalf("server requests: redirect=%d page=%d partial=%d", redirects.Load(), pages.Load(), partials.Load())
	}

	type step struct {
		kind NetworkEventKind
		path string
	}
	want := []step{
		{NetworkEventRequestStarted, "/redirect"},
		{NetworkEventRequestStarted, "/page"},
		{NetworkEventResponseReceived, "/page"},
		{NetworkEventLoadingFinished, ""},
		{NetworkEventRequestStarted, "/partial"},
		{NetworkEventResponseReceived, "/partial"},
		{NetworkEventLoadingFailed, ""},
	}
	var documentID, partialID string
	var delivered uint64
	var index int
	for {
		select {
		case <-ctx.Done():
			t.Fatalf("timed out after %d of %d fixture events", index, len(want))
		case event, ok := <-o.Events():
			if !ok {
				checkChromeAccounting(t, o, delivered, context.Canceled)
				if index != len(want) {
					t.Fatalf("observer ended after %d of %d fixture events", index, len(want))
				}
				return
			}
			delivered++
			switch event.URL {
			case server.URL + "/redirect", server.URL + "/page", server.URL + "/partial":
			default:
				if event.RequestID == "" || (event.RequestID != documentID && event.RequestID != partialID) {
					continue // unrelated traffic such as a favicon
				}
			}
			if index == len(want) || event.Kind != want[index].kind {
				t.Fatalf("unexpected fixture event %s at step %d", event.Kind, index)
			}
			path := want[index].path
			if path != "" && event.URL != server.URL+path {
				t.Fatalf("unexpected route at step %d", index)
			}
			if event.Kind == NetworkEventResponseReceived && event.Status != http.StatusOK {
				t.Fatalf("unexpected HTTP status %d at step %d", event.Status, index)
			}
			if event.Kind == NetworkEventRequestStarted {
				if event.Method != http.MethodGet || event.RequestID == "" {
					t.Fatalf("expected GET with a request ID at step %d", index)
				}
				switch path {
				case "/redirect":
					documentID = event.RequestID
				case "/partial":
					partialID = event.RequestID
					if partialID == documentID {
						t.Fatal("partial response shared the document request ID")
					}
				}
			}
			if (partialID == "" && event.RequestID != documentID) || (partialID != "" && event.RequestID != partialID) {
				t.Fatalf("wrong request ID at step %d", index)
			}
			index++
			if index == len(want) {
				o.Close()
			}
		}
	}
}

// Stop the process with an outstanding request. Closing the observer or
// client first would hide failures to notice that the source has gone away.
func TestNetworkRestartWithLocalChrome(t *testing.T) {
	ctx, page, html, stop := localObserverPage(t)
	var pendingHits, freshHits atomic.Int32
	entered, disconnected := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /start", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(html)
	})
	mux.HandleFunc("GET /pending", func(_ http.ResponseWriter, r *http.Request) {
		if pendingHits.Add(1) != 1 {
			return
		}
		close(entered)
		select {
		case <-r.Context().Done():
			close(disconnected)
		case <-release:
		}
	})
	mux.HandleFunc("GET /fresh", func(w http.ResponseWriter, _ *http.Request) {
		freshHits.Add(1)
		_, _ = w.Write(html)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	defer close(release)

	start, pending, fresh := server.URL+"/start", server.URL+"/pending", server.URL+"/fresh"
	if _, err := page.Goto(ctx, start); err != nil {
		t.Fatal(err)
	}
	old, err := page.ObserveNetwork(ctx, WithNetworkObserverBuffer(128))
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if _, err = page.Evaluate(ctx, `void fetch('/pending').catch(() => {})`); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("pending request did not reach the server")
	}
	end, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err = stop(); err != nil {
		t.Fatalf("stop first Chrome: %v", err)
	}
	select {
	case <-disconnected:
	case <-end.Done():
		t.Fatal("server never observed the disconnect")
	}
	checkInterruptedChrome(t, end, old, pending)
	frozen := old.Stats()

	nextCtx, nextPage, _, _ := localObserverPage(t)
	next, err := nextPage.ObserveNetwork(nextCtx, WithNetworkObserverBuffer(128))
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if _, err = nextPage.Goto(nextCtx, fresh); err != nil {
		t.Fatal(err)
	}
	documents := map[string]int{start: http.StatusOK, pending: 0, fresh: http.StatusOK}
	checkChromeWindow(t, nextCtx, next, documents, fresh)
	if pendingHits.Load() != 1 || freshHits.Load() != 1 {
		t.Fatalf("server requests: pending=%d fresh=%d", pendingHits.Load(), freshHits.Load())
	}
	if old.Stats() != frozen || old.Err() != nil {
		t.Fatal("first observer changed after relaunch")
	}
}

// Chrome may emit a failure before disconnecting, or the stream may end
// with no terminal event. In either case there was no successful response.
func checkInterruptedChrome(t *testing.T, ctx context.Context, o *NetworkObserver, pending string) {
	t.Helper()
	var delivered uint64
	var id string
	var failed bool
	for {
		select {
		case <-ctx.Done():
			t.Fatal("observer did not drain after process exit")
		case event, ok := <-o.Events():
			if !ok {
				if ctx.Err() != nil || id == "" {
					t.Fatal("expected a pending request and timely source closure")
				}
				checkChromeAccounting(t, o, delivered, nil)
				return
			}
			delivered++
			if event.Kind == NetworkEventRequestStarted && event.URL == pending {
				if id != "" || event.RequestID == "" || event.Method != http.MethodGet {
					t.Fatal("expected one identifiable pending GET")
				}
				id = event.RequestID
				continue
			}
			if event.URL == pending || (id != "" && event.RequestID == id) {
				if id == "" || event.RequestID != id || failed || event.Kind != NetworkEventLoadingFailed {
					t.Fatalf("unexpected event for interrupted request: %s", event.Kind)
				}
				failed = true
			}
		}
	}
}
