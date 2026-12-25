package navigo

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	cdpbrowser "github.com/albertocavalcante/navigo/cdp/proto/browser"
	cdpfetch "github.com/albertocavalcante/navigo/cdp/proto/fetch"
	cdpruntime "github.com/albertocavalcante/navigo/cdp/proto/runtime"
)

// burst is larger than any subscription buffer in the package.
const burst = 200

// awaitPublished returns once the connection has published everything queued
// on the transport: it reads in order, so a reply arrives after the events.
func awaitPublished(t *testing.T, page *Page, transport *fakeTransport, onOther func([]byte)) {
	t.Helper()

	done := make(chan error, 1)
	go func() { done <- page.session.Call(context.Background(), "Test.sync", nil, nil) }()
	for {
		select {
		case sent := <-transport.sends:
			var msg struct {
				ID     int    `json:"id"`
				Method string `json:"method"`
			}
			if err := json.Unmarshal(sent, &msg); err != nil {
				t.Fatalf("json.Unmarshal() error = %v", err)
			}
			if msg.Method != "Test.sync" {
				onOther(sent)
				continue
			}
			transport.reads <- fmt.Appendf(nil, `{"id":%d,"result":{}}`, msg.ID)
		case err := <-done:
			if err != nil {
				t.Fatalf("sync call error = %v", err)
			}
			return
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for the sync reply")
		}
	}
}

func TestPageKeepsExecutionContextThroughEventBurst(t *testing.T) {
	t.Parallel()

	page, transport := newWaitTestPage(t)
	page.frameStates = map[string]*frameState{}
	page.startEventLoop()

	created := func(id int, frame string) {
		transport.reads <- fmt.Appendf(nil, `{"method":"Runtime.executionContextCreated","params":{"context":{"id":%d,"origin":"","name":"","uniqueId":"%d","auxData":{"frameId":%q,"isDefault":true}}}}`, id, id, frame)
	}
	page.mu.Lock() // the event loop is busy while the burst arrives
	for i := range burst {
		created(100+i, fmt.Sprintf("child-%d", i))
	}
	transport.reads <- []byte(`{"method":"Runtime.executionContextsCleared","params":{}}`)
	created(2, "frame-1")
	awaitPublished(t, page, transport, func(sent []byte) { t.Fatalf("unexpected request %s", sent) })
	page.mu.Unlock()

	deadline := time.Now().Add(time.Second)
	for {
		got, err := page.mainWorldExecutionContextID()
		if err == nil && got == cdpruntime.ExecutionContextID(2) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("main-world context = %d, %v; want 2 (7 is the replaced document's)", got, err)
		}
		time.Sleep(time.Millisecond)
	}
}

// Every paused request must be resolved, or it hangs in the browser.
func TestRouteResolvesEveryPausedRequestInABurst(t *testing.T) {
	t.Parallel()

	page, transport := newWaitTestPage(t)
	routed := make(chan error, 1)
	go func() {
		_, err := page.Route(context.Background(), "*a.test/*", func(context.Context, *InterceptedRequest) {})
		routed <- err
	}()
	serveScript(t, transport, []scriptedReply{{method: cdpfetch.CommandEnable, result: `{}`}})
	if err := <-routed; err != nil {
		t.Fatalf("Route() error = %v", err)
	}

	// Unmatched requests are continued one at a time, so the loop is stuck on
	// the first reply while the rest arrive.
	for i := range burst {
		transport.reads <- fmt.Appendf(nil, `{"method":"Fetch.requestPaused","params":{"requestId":"r%d","request":{"url":"http://b.test/","method":"GET","headers":{},"initialPriority":"High","referrerPolicy":"origin"},"frameId":"frame-1","resourceType":"Document"}}`, i)
	}
	var held [][]byte
	awaitPublished(t, page, transport, func(sent []byte) { held = append(held, sent) })

	for i := range burst {
		var sent []byte
		if len(held) > 0 {
			sent, held = held[0], held[1:]
		} else {
			select {
			case sent = <-transport.sends:
			case <-time.After(time.Second):
				t.Fatalf("only %d of %d paused requests were continued", i, burst)
			}
		}
		var msg struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		if err := json.Unmarshal(sent, &msg); err != nil {
			t.Fatalf("json.Unmarshal() error = %v", err)
		}
		if msg.Method != cdpfetch.CommandContinueRequest {
			t.Fatalf("sent %s, want %s", msg.Method, cdpfetch.CommandContinueRequest)
		}
		transport.reads <- fmt.Appendf(nil, `{"id":%d,"result":{}}`, msg.ID)
	}
}

func TestDownloadWatcherKeepsCompletionThroughEventBurst(t *testing.T) {
	t.Parallel()

	browser, transport := newFakeBrowser(t)
	enableDownloadsFake(t, browser, transport, t.TempDir())
	tracker := browser.currentDownloads()

	tracker.mu.Lock() // the watcher is busy while the burst arrives
	sendBegin(transport, "g1", "a.bin")
	for i := range 2 * burst {
		sendProgress(transport, "g1", "inProgress", i, 1000)
	}
	sendProgress(transport, "g1", "completed", 1000, 1000)
	page := &Page{session: browser.conn.RootSession()}
	awaitPublished(t, page, transport, func(sent []byte) { t.Fatalf("unexpected request %s", sent) })
	tracker.mu.Unlock()

	waitTracked(t, browser, "g1", cdpbrowser.DownloadProgressStateCompleted)
}

func TestGuardSignInSeesSignInPageAfterEventBurst(t *testing.T) {
	t.Parallel()

	page, transport := newWaitTestPage(t)
	type guardResult struct {
		ctx     context.Context
		release context.CancelFunc
		err     error
	}
	guarded := make(chan guardResult, 1)
	go func() {
		ctx, release, err := page.GuardSignIn(context.Background(), MustNewSignInDetector())
		guarded <- guardResult{ctx, release, err}
	}()
	const evaluated = `{"result":{"type":"string","value":"https://a.test/home"}}`
	serveScript(t, transport, []scriptedReply{
		{method: cdpruntime.CommandEvaluate, result: evaluated},
		{method: cdpruntime.CommandEvaluate, result: evaluated},
	})
	guard := <-guarded
	if guard.err != nil {
		t.Fatalf("GuardSignIn() error = %v", guard.err)
	}
	defer guard.release()

	page.mu.Lock() // decoding a same-document navigation needs it
	for i := range burst {
		transport.reads <- fmt.Appendf(nil, `{"method":"Page.navigatedWithinDocument","params":{"frameId":"frame-1","url":"https://a.test/home#%d","navigationType":"fragment"}}`, i)
	}
	transport.reads <- []byte(`{"method":"Page.frameNavigated","params":{"frame":{"id":"frame-1","loaderId":"l","url":"https://a.test/login","domainAndRegistry":"","securityOrigin":"","mimeType":"text/html","secureContextType":"Secure","crossOriginIsolatedContextType":"NotIsolated","gatedAPIFeatures":[]}}}`)
	awaitPublished(t, page, transport, func(sent []byte) { t.Fatalf("unexpected request %s", sent) })
	page.mu.Unlock()

	select {
	case <-guard.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("the navigation to the sign-in page was missed")
	}
}
