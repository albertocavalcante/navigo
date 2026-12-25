package navigo

import (
	"context"
	"testing"
	"time"

	cdppage "github.com/albertocavalcante/navigo/cdp/proto/page"
)

// Run with -race: page events keep arriving while Goto attaches its waiter.
func TestPageGotoWhileNavigationEventsArrive(t *testing.T) {
	t.Parallel()

	page, transport := newWaitTestPage(t)
	page.frameStates = map[string]*frameState{}
	page.waiters = map[int]*navigationWaiter{}
	page.lifecycleByLoader = map[string]map[cdppage.LifecycleEventName]uint64{}
	page.lifecycleByFrame = map[string]map[cdppage.LifecycleEventName]uint64{}

	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() { // what the event loop does while a page loads
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				page.recordFrameNavigated(cdppage.FrameNavigated{Frame: cdppage.Frame{ID: "frame-1", LoaderID: "loader-2"}})
			}
		}
	}()
	defer func() { close(stop); <-stopped }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := page.Goto(ctx, "http://example.test", WithWaitUntil(WaitUntilCommit))
		result <- err
	}()
	serveScript(t, transport, []scriptedReply{{method: cdppage.CommandNavigate, result: `{"frameId":"frame-1","loaderId":"loader-1"}`}})

	if err := <-result; err != nil {
		t.Fatalf("Goto() error = %v", err)
	}
}
