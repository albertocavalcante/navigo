package navigo

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/albertocavalcante/navigo/cdp"
	cdpfetch "github.com/albertocavalcante/navigo/cdp/proto/fetch"
	cdptarget "github.com/albertocavalcante/navigo/cdp/proto/target"
)

func TestPageCloseClosesTargetWhenRoutesAreBusy(t *testing.T) {
	t.Parallel()

	page, transport := newTargetTestPage(t)

	route := startRoute(page, "*a.test/*")
	enable := awaitSent(t, transport, cdpfetch.CommandEnable)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	closed := closeAsync(ctx, page)

	replyOK(transport, awaitSent(t, transport, cdptarget.CommandDetachFromTarget))
	replyWith(transport, awaitSent(t, transport, cdptarget.CommandCloseTarget), `"result":{"success":true}`)
	if err := awaitErr(t, closed); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("page.Close() error = %v, want deadline exceeded", err)
	}

	// The Route call that was waiting must not leave a loop behind.
	replyOK(transport, enable)
	replyOK(transport, awaitSent(t, transport, cdpfetch.CommandDisable))
	select {
	case result := <-route:
		if result.err == nil {
			t.Fatal("page.Route() on a closed page error = nil")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for page.Route()")
	}
}

func TestPageCloseClosesTargetWhenTeardownFails(t *testing.T) {
	t.Parallel()

	page, transport := newTargetTestPage(t)

	route := startRoute(page, "*a.test/*")
	replyOK(transport, awaitSent(t, transport, cdpfetch.CommandEnable))
	awaitRoute(t, route)

	closed := closeAsync(context.Background(), page)
	replyError(transport, awaitSent(t, transport, cdpfetch.CommandDisable))
	replyError(transport, awaitSent(t, transport, cdptarget.CommandDetachFromTarget))
	replyWith(transport, awaitSent(t, transport, cdptarget.CommandCloseTarget), `"result":{"success":true}`)

	var protocolErr *cdp.Error
	if err := awaitErr(t, closed); !errors.As(err, &protocolErr) {
		t.Fatalf("page.Close() error = %v, want the CDP errors", err)
	}
}

func TestPageRouteFailedDisableKeepsContinuingAndCanBeRetried(t *testing.T) {
	t.Parallel()

	page, transport := newRouteTestPage(t)

	route := startRoute(page, "*a.test/*")
	replyOK(transport, awaitSent(t, transport, cdpfetch.CommandEnable))
	cancel := awaitRoute(t, route)

	done := runAsync(cancel)
	replyError(transport, awaitSent(t, transport, cdpfetch.CommandDisable))
	<-done

	// Chrome may still be pausing requests, so they must still be continued.
	transport.reads <- []byte(`{"method":"Fetch.requestPaused","params":{"requestId":"fetch-1","request":{"url":"https://a.test/","method":"GET","headers":{},"initialPriority":"High","referrerPolicy":"origin"},"frameId":"frame-1","resourceType":"XHR"}}`)
	replyOK(transport, awaitSent(t, transport, cdpfetch.CommandContinueRequest))

	done = runAsync(cancel)
	replyOK(transport, awaitSent(t, transport, cdpfetch.CommandDisable))
	<-done

	page.mu.Lock()
	defer page.mu.Unlock()
	if page.routeDone != nil || page.routeCancel != nil {
		t.Fatal("route loop still running after Fetch was disabled")
	}
}

// Waiting for another route change must not use up the time for the CDP call.
func TestPageRouteCancelGivesDisableItsOwnDeadline(t *testing.T) {
	t.Parallel()

	transport := &deadlineTransport{fakeTransport: newFakeTransport(), deadlines: make(chan time.Time, 8)}
	conn := cdp.NewConn(transport)
	go func() { _ = conn.Run(context.Background()) }()
	t.Cleanup(func() { _ = conn.Close() })
	page := &Page{session: conn.RootSession()}

	route := startRoute(page, "*a.test/*")
	replyOK(transport.fakeTransport, awaitSent(t, transport.fakeTransport, cdpfetch.CommandEnable))
	cancel := awaitRoute(t, route)
	<-transport.deadlines

	unlock, err := page.lockRoutes(context.Background())
	if err != nil {
		t.Fatalf("lockRoutes() error = %v", err)
	}
	done := runAsync(cancel)
	time.Sleep(500 * time.Millisecond)
	unlock()

	sent := awaitSent(t, transport.fakeTransport, cdpfetch.CommandDisable)
	if left := time.Until(<-transport.deadlines); left < routeCleanupTimeout-250*time.Millisecond {
		t.Errorf("Fetch.disable deadline is %v away, want about %v", left, routeCleanupTimeout)
	}
	replyOK(transport.fakeTransport, sent)
	<-done
}

type deadlineTransport struct {
	*fakeTransport
	deadlines chan time.Time
}

func (d *deadlineTransport) Send(ctx context.Context, data []byte) error {
	deadline, _ := ctx.Deadline()
	d.deadlines <- deadline
	return d.fakeTransport.Send(ctx, data)
}

// newTargetTestPage returns a page that Close detaches from and closes.
func newTargetTestPage(t *testing.T) (*Page, *fakeTransport) {
	t.Helper()

	transport := newFakeTransport()
	conn := cdp.NewConn(transport)
	go func() { _ = conn.Run(context.Background()) }()
	t.Cleanup(func() { _ = conn.Close() })

	return &Page{
		session:   conn.RootSession(),
		browser:   &Browser{conn: conn},
		sessionID: "session-1",
		targetID:  "target-1",
	}, transport
}

func closeAsync(ctx context.Context, page *Page) <-chan error {
	result := make(chan error, 1)
	go func() { result <- page.Close(ctx) }()
	return result
}

func awaitErr(t *testing.T, result <-chan error) error {
	t.Helper()

	select {
	case err := <-result:
		return err
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for page.Close()")
		return nil
	}
}

// awaitSent returns the id of the next command, which must be method.
func awaitSent(t *testing.T, transport *fakeTransport, method string) int {
	t.Helper()

	select {
	case sent := <-transport.sends:
		var msg struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		if err := json.Unmarshal(sent, &msg); err != nil {
			t.Fatalf("json.Unmarshal() error = %v", err)
		}
		if msg.Method != method {
			t.Fatalf("sent %s, want %s", msg.Method, method)
		}
		return msg.ID
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s", method)
		return 0
	}
}

func replyWith(transport *fakeTransport, id int, body string) {
	transport.reads <- []byte(`{"id":` + jsonNumber(id) + `,` + body + `}`)
}

func replyOK(transport *fakeTransport, id int) {
	replyWith(transport, id, `"result":{}`)
}

func replyError(transport *fakeTransport, id int) {
	replyWith(transport, id, `"error":{"code":-32000,"message":"refused"}`)
}

const pausedUnrouted = `{"method":"Fetch.requestPaused","params":{"requestId":"fetch-1","request":{"url":"https://b.test/","method":"GET","headers":{},"initialPriority":"High","referrerPolicy":"origin"},"frameId":"frame-1","resourceType":"XHR"}}`

// The route loop continues unmatched requests itself, and Chrome may not answer.
func TestPageCloseDoesNotWaitForAnUnansweredContinue(t *testing.T) {
	t.Parallel()

	page, transport := newTargetTestPage(t)

	route := startRoute(page, "*a.test/*")
	replyOK(transport, awaitSent(t, transport, cdpfetch.CommandEnable))
	awaitRoute(t, route)
	transport.reads <- []byte(pausedUnrouted)
	awaitSent(t, transport, cdpfetch.CommandContinueRequest) // never answered

	closed := closeAsync(context.Background(), page)
	replyOK(transport, awaitSent(t, transport, cdpfetch.CommandDisable))
	replyOK(transport, awaitSent(t, transport, cdptarget.CommandDetachFromTarget))
	replyWith(transport, awaitSent(t, transport, cdptarget.CommandCloseTarget), `"result":{"success":true}`)

	if err := awaitErr(t, closed); err != nil {
		t.Fatalf("page.Close() error = %v", err)
	}
}

// Canceling the loop's calls cannot free every send, so the wait is bounded too.
func TestStopRoutesStopsWaitingForTheRouteLoopWithItsContext(t *testing.T) {
	t.Parallel()

	page := &Page{routeDone: make(chan struct{})} // a loop that does not end
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- page.stopRoutes(ctx) }()

	if err := awaitErr(t, stopped); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stopRoutes() error = %v, want deadline exceeded", err)
	}
	if page.routeDone != nil {
		t.Fatal("the abandoned loop still counts as running")
	}
}

// A page closed by its own script, or detached elsewhere, is already released.
func TestPageCloseOfAnAlreadyGoneTargetSucceeds(t *testing.T) {
	t.Parallel()

	page, transport := newTargetTestPage(t)

	closed := closeAsync(context.Background(), page)
	replyWith(transport, awaitSent(t, transport, cdptarget.CommandDetachFromTarget),
		`"error":{"code":-32602,"message":"No session with given id"}`)
	replyWith(transport, awaitSent(t, transport, cdptarget.CommandCloseTarget),
		`"error":{"code":-32602,"message":"No target with given id found"}`)

	if err := awaitErr(t, closed); err != nil {
		t.Fatalf("page.Close() error = %v", err)
	}
}
