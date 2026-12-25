package navigo

import (
	"context"
	"testing"
	"time"

	cdpfetch "github.com/albertocavalcante/navigo/cdp/proto/fetch"
)

// Chrome may be slow to answer, or never answer, a continued request.
func TestUnansweredContinueDoesNotDelayOtherPausedRequests(t *testing.T) {
	t.Parallel()

	page, transport := newRouteTestPage(t)
	handled := make(chan string, 1)
	routed := make(chan error, 1)
	go func() {
		_, err := page.Route(context.Background(), "*a.test/*", func(_ context.Context, r *InterceptedRequest) {
			handled <- r.URL()
		})
		routed <- err
	}()
	replyOK(transport, awaitSent(t, transport, cdpfetch.CommandEnable))
	if err := <-routed; err != nil {
		t.Fatalf("Route() error = %v", err)
	}

	transport.reads <- []byte(pausedUnrouted)
	awaitSent(t, transport, cdpfetch.CommandContinueRequest) // never answered
	transport.reads <- []byte(pausedUnrouted)
	awaitSent(t, transport, cdpfetch.CommandContinueRequest)
	transport.reads <- []byte(`{"method":"Fetch.requestPaused","params":{"requestId":"fetch-3","request":{"url":"https://a.test/","method":"GET","headers":{},"initialPriority":"High","referrerPolicy":"origin"},"frameId":"frame-1","resourceType":"XHR"}}`)

	select {
	case <-handled:
	case <-time.After(time.Second):
		t.Fatal("the routed request waited behind the unanswered continue")
	}
}
