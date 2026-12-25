package navigo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/albertocavalcante/navigo/cdp"
	cdpnetwork "github.com/albertocavalcante/navigo/cdp/proto/network"
)

func startNetworkObserverForTest(t *testing.T, page *Page, transport *fakeTransport, id int) *NetworkObserver {
	t.Helper()
	type result struct {
		observer *NetworkObserver
		err      error
	}
	resultCh := make(chan result, 1)
	go func() {
		observer, err := page.ObserveNetwork(context.Background())
		resultCh <- result{observer: observer, err: err}
	}()
	expectMethodAndReply(t, transport, id, cdpnetwork.CommandEnable, `{}`)
	select {
	case got := <-resultCh:
		if got.err != nil {
			t.Fatalf("ObserveNetwork() error = %v", got.err)
		}
		return got.observer
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for ObserveNetwork")
		return nil
	}
}

func assertNetworkObserverAccounting(t *testing.T, stats NetworkObserverStats) {
	t.Helper()
	classified := stats.Delivered + stats.Dropped + stats.Ignored + stats.Rejected + stats.Abandoned
	if stats.RawDelivered != classified {
		t.Fatalf("raw events = %d, classified events = %d: %+v", stats.RawDelivered, classified, stats)
	}
}

func waitForNetworkObserverStats(t *testing.T, observer *NetworkObserver, want func(NetworkObserverStats) bool) NetworkObserverStats {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		stats := observer.Stats()
		if want(stats) {
			return stats
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for observer stats; got %+v", stats)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestNetworkObserverStopInterruptAndRestartAccounting(t *testing.T) {
	firstTransport := newFakeTransport()
	firstConn := cdp.NewConn(firstTransport)
	firstDone := make(chan error, 1)
	go func() { firstDone <- firstConn.Run(context.Background()) }()
	firstSession := firstConn.RootSession()
	sibling := firstSession.SubscribeTracked(8)
	first := startNetworkObserverForTest(t, &Page{session: firstSession}, firstTransport, 1)

	firstTransport.reads <- []byte(`{"method":"Network.loadingFinished","params":{"requestId":"first","timestamp":1,"encodedDataLength":1}}`)
	if _, ok := <-first.Events(); !ok {
		t.Fatal("first observer closed before its event")
	}
	firstTransport.reads <- []byte(`{"method":"Page.loadEventFired","params":{}}`)
	firstStats := waitForNetworkObserverStats(t, first, func(stats NetworkObserverStats) bool {
		return stats.RawDelivered == 2 && stats.Ignored == 1
	})
	if firstStats.Delivered != 1 || firstStats.Dropped != 0 || firstStats.Rejected != 0 || firstStats.Abandoned != 0 {
		t.Fatalf("first observer counters = %+v", firstStats)
	}
	assertNetworkObserverAccounting(t, firstStats)

	first.Close()
	if _, ok := <-first.Events(); ok {
		t.Fatal("first observer emitted an event after explicit stop")
	}
	if err := first.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("first observer Err() = %v, want context.Canceled", err)
	}

	// Stopping one subscriber must not stop its sibling on the same session.
	for i := 0; i < 2; i++ {
		if _, ok := <-sibling.Events; !ok {
			t.Fatalf("sibling closed after receiving only %d events", i)
		}
	}
	firstTransport.reads <- []byte(`{"method":"Page.loadEventFired","params":{}}`)
	if _, ok := <-sibling.Events; !ok {
		t.Fatal("sibling closed after observer stop")
	}
	if got := first.Stats(); got != firstStats {
		t.Fatalf("stopped observer counters changed after later session event: before=%+v after=%+v", firstStats, got)
	}

	// Interrupt the source, then model a restarted session with a new observer.
	if err := firstConn.Close(); err != nil {
		t.Fatalf("interrupt first connection: %v", err)
	}
	if err := <-firstDone; err == nil {
		t.Fatal("interrupted connection returned nil error")
	}
	if _, ok := <-sibling.Events; ok {
		t.Fatal("sibling channel remained open after its session ended")
	}

	secondTransport := newFakeTransport()
	secondConn := cdp.NewConn(secondTransport)
	secondDone := make(chan error, 1)
	go func() { secondDone <- secondConn.Run(context.Background()) }()
	second := startNetworkObserverForTest(t, &Page{session: secondConn.RootSession()}, secondTransport, 1)
	secondTransport.reads <- []byte(`{"method":"Network.loadingFinished","params":{"requestId":"after-restart","timestamp":2,"encodedDataLength":2}}`)
	if _, ok := <-second.Events(); !ok {
		t.Fatal("restarted observer closed before its event")
	}
	if err := secondConn.Close(); err != nil {
		t.Fatalf("end restarted connection: %v", err)
	}
	if err := <-secondDone; err == nil {
		t.Fatal("closed restarted connection returned nil error")
	}
	if _, ok := <-second.Events(); ok {
		t.Fatal("restarted observer emitted after its source closed")
	}
	if err := second.Err(); err != nil {
		t.Fatalf("source closure should remain a normal observer end, got %v", err)
	}
	secondStats := second.Stats()
	if secondStats != (NetworkObserverStats{RawDelivered: 1, Delivered: 1}) {
		t.Fatalf("restarted observer counters = %+v", secondStats)
	}
	assertNetworkObserverAccounting(t, secondStats)
}

func TestObserveNetworkActivationFailureReturnsNoObserver(t *testing.T) {
	transport := newFakeTransport()
	conn := cdp.NewConn(transport)
	done := make(chan error, 1)
	go func() { done <- conn.Run(context.Background()) }()
	defer func() {
		_ = conn.Close()
		awaitRunEnd(t, done)
	}()

	type result struct {
		observer *NetworkObserver
		err      error
	}
	resultCh := make(chan result, 1)
	go func() {
		observer, err := (&Page{session: conn.RootSession()}).ObserveNetwork(context.Background())
		resultCh <- result{observer: observer, err: err}
	}()

	var request map[string]any
	select {
	case sent := <-transport.sends:
		if err := json.Unmarshal(sent, &request); err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for Network.enable")
	}
	if got := request["method"]; got != cdpnetwork.CommandEnable {
		t.Fatalf("activation method = %v, want %s", got, cdpnetwork.CommandEnable)
	}
	id := int(request["id"].(float64))
	transport.reads <- []byte(fmt.Sprintf(`{"id":%d,"error":{"code":-32000,"message":"synthetic activation failure"}}`, id))
	select {
	case got := <-resultCh:
		if got.observer != nil {
			t.Fatal("ObserveNetwork returned an observer after activation failed")
		}
		if got.err == nil || !strings.Contains(got.err.Error(), "enable network domain") {
			t.Fatalf("activation error = %v, want wrapped enable error", got.err)
		}
	case <-time.After(time.Second):
		t.Fatal("ObserveNetwork did not return after activation failure")
	}
}
