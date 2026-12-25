package navigo

import (
	"context"
	"testing"
	"time"

	cdpfetch "github.com/albertocavalcante/navigo/cdp/proto/fetch"
	cdptarget "github.com/albertocavalcante/navigo/cdp/proto/target"
)

// Chrome drops a detached session's interception with it, so there is no Fetch
// domain left to disable and nothing to report.
func TestPageCloseAfterSessionDetachedSkipsFetchDisable(t *testing.T) {
	t.Parallel()

	page, transport := newTargetTestPage(t)
	page.session = page.browser.conn.Session("session-1")

	route := startRoute(page, "*a.test/*")
	replyWith(transport, awaitSent(t, transport, cdpfetch.CommandEnable), `"sessionId":"session-1","result":{}`)
	awaitRoute(t, route)

	transport.reads <- []byte(`{"method":"Target.detachedFromTarget","params":{"sessionId":"session-1"}}`)
	events, cancel := page.session.Subscribe(1)
	defer cancel()
	select {
	case <-events: // closed once the session is removed
	case <-time.After(time.Second):
		t.Fatal("session was not removed")
	}

	closed := closeAsync(context.Background(), page)
	replyOK(transport, awaitSent(t, transport, cdptarget.CommandDetachFromTarget))
	replyWith(transport, awaitSent(t, transport, cdptarget.CommandCloseTarget), `"result":{"success":true}`)

	if err := awaitErr(t, closed); err != nil {
		t.Fatalf("page.Close() error = %v", err)
	}
	if page.routeDone != nil {
		t.Fatal("route loop was left behind")
	}
}
