package navigo

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/albertocavalcante/navigo/launcher"
)

// Each observer has its own expected window. Count the server's requests
// independently, since observer counters alone cannot detect a missing request.
func TestNetworkObserverWithLocalChrome(t *testing.T) {
	if testing.Short() || os.Getenv("NAVIGO_TEST_CHROME") != "1" {
		t.Skip("set NAVIGO_TEST_CHROME=1 to run with local Chrome")
	}
	html, err := os.ReadFile("testdata/observer.html")
	if err != nil {
		t.Fatal(err)
	}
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

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	proc, err := (launcher.Local{}).Launch(ctx, launcher.Options{Headless: true})
	if err != nil {
		t.Fatalf("launch local Chrome: %v", err)
	}
	defer func() {
		if closeErr := proc.Close(); closeErr != nil {
			t.Errorf("close local Chrome: %v", closeErr)
		}
	}()
	browser, err := Connect(ctx, proc.RemoteURL())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = browser.Close() }()
	page, err := browser.NewPage(ctx)
	if err != nil {
		t.Fatal(err)
	}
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
				stats := o.Stats()
				assertNetworkObserverAccounting(t, stats)
				if finished != len(want) || !errors.Is(o.Err(), context.Canceled) || stats.Delivered != delivered ||
					stats.RawDropped+stats.Dropped+stats.Rejected+stats.Abandoned != 0 {
					t.Fatalf("finished %d/%d, read %d, final stats %+v, error %v", finished, len(want), delivered, stats, o.Err())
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
