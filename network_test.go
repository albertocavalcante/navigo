package navigo

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/albertocavalcante/navigo/cdp"
	cdpnetwork "github.com/albertocavalcante/navigo/cdp/proto/network"
)

func TestPageObserveNetwork(t *testing.T) {
	t.Parallel()

	transport := newFakeTransport()
	conn := cdp.NewConn(transport)
	go func() {
		_ = conn.Run(context.Background())
	}()

	page := &Page{session: conn.RootSession()}

	observerCh := make(chan *NetworkObserver, 1)
	errCh := make(chan error, 1)
	go func() {
		observer, err := page.ObserveNetwork(context.Background())
		if err != nil {
			errCh <- err
			return
		}
		observerCh <- observer
	}()

	expectMethodAndReply(t, transport, 1, cdpnetwork.CommandEnable, `{}`)

	var observer *NetworkObserver
	select {
	case err := <-errCh:
		t.Fatalf("page.ObserveNetwork() error = %v", err)
	case observer = <-observerCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for network observer")
	}

	transport.reads <- []byte(`{"method":"Network.requestWillBeSent","params":{"requestId":"req-1","loaderId":"loader-1","documentURL":"https://example.com","request":{"url":"https://example.com/api","method":"GET","headers":{},"initialPriority":"High","referrerPolicy":"strict-origin-when-cross-origin"},"timestamp":123.45,"wallTime":123.45,"initiator":{"type":"script"},"redirectHasExtraInfo":false,"type":"Fetch","frameId":"frame-1"}}`)
	transport.reads <- []byte(`{"method":"Network.responseReceived","params":{"requestId":"req-1","loaderId":"loader-1","timestamp":124.45,"type":"Fetch","response":{"url":"https://example.com/api","status":200,"statusText":"OK","headers":{},"mimeType":"application/json","connectionReused":true,"connectionID":1,"encodedDataLength":12,"securityState":"secure","headersText":"","protocol":"h2","alternateProtocolUsage":"unspecifiedReason"},"hasExtraInfo":false,"frameId":"frame-1"}}`)
	transport.reads <- []byte(`{"method":"Network.loadingFinished","params":{"requestId":"req-1","timestamp":125.45,"encodedDataLength":12}}`)
	transport.reads <- []byte(`{"method":"Network.loadingFailed","params":{"requestId":"req-2","timestamp":126.45,"type":"Fetch","errorText":"net::ERR_ABORTED","canceled":true}}`)

	wantKinds := []NetworkEventKind{
		NetworkEventRequestStarted,
		NetworkEventResponseReceived,
		NetworkEventLoadingFinished,
		NetworkEventLoadingFailed,
	}

	for _, want := range wantKinds {
		select {
		case event, ok := <-observer.Events():
			if !ok {
				t.Fatal("observer.Events() closed unexpectedly")
			}
			if got := event.Kind; got != want {
				t.Fatalf("event.Kind = %q, want %q", got, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for %q event", want)
		}
	}

	observer.Close()
}

func TestPageResponseBody(t *testing.T) {
	t.Parallel()

	transport := newFakeTransport()
	conn := cdp.NewConn(transport)
	go func() {
		_ = conn.Run(context.Background())
	}()

	page := &Page{session: conn.RootSession()}

	bodyCh := make(chan []byte, 1)
	errCh := make(chan error, 1)
	go func() {
		body, err := page.ResponseBody(context.Background(), "req-1")
		if err != nil {
			errCh <- err
			return
		}
		bodyCh <- body
	}()

	expectMethodAndReply(t, transport, 1, cdpnetwork.CommandGetResponseBody, `{"body":"`+base64.StdEncoding.EncodeToString([]byte(`{"ok":true}`))+`","base64Encoded":true}`)

	select {
	case err := <-errCh:
		t.Fatalf("page.ResponseBody() error = %v", err)
	case body := <-bodyCh:
		if got, want := string(body), `{"ok":true}`; got != want {
			t.Fatalf("string(body) = %q, want %q", got, want)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for page.ResponseBody()")
	}
}

func TestNetworkObserverDoesNotExposeHeaderValues(t *testing.T) {
	t.Parallel()
	raw := json.RawMessage(`{"requestId":"synthetic","request":{"url":"https://example.invalid/","method":"GET","headers":{"Authorization":"SYNTHETIC_SECRET","Cookie":"fixture=secret"}}}`)
	event, ok, err := decodeNetworkEvent(cdp.Event{Method: cdpnetwork.EventRequestWillBeSent, Params: raw})
	if err != nil || !ok {
		t.Fatalf("decode network event: %v", err)
	}
	encoded, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"SYNTHETIC_SECRET", "fixture=secret", "Authorization", "Cookie"} {
		if bytes.Contains(encoded, []byte(forbidden)) {
			t.Fatal("high-level network event exposed a header")
		}
	}
}

func TestNetworkObserverDecodeFailure(t *testing.T) {
	transport := newFakeTransport()
	conn := cdp.NewConn(transport)
	done := make(chan struct{})
	go func() { defer close(done); _ = conn.Run(context.Background()) }()
	defer func() { _ = conn.Close(); <-done }()
	observer := newNetworkObserver(conn.RootSession().SubscribeTracked(2), 2)
	transport.reads <- []byte(`{"method":"Network.loadingFinished","params":{"requestId":42}}`)
	select {
	case _, ok := <-observer.Events():
		if ok {
			t.Fatal("expected closed observer")
		}
	case <-time.After(time.Second):
		t.Fatal("observer did not close")
	}
	if !errors.Is(observer.Err(), ErrNetworkEventDecode) {
		t.Fatalf("unexpected error: %v", observer.Err())
	}
	rejected := observer.Stats().Rejected
	if rejected != 1 {
		t.Fatalf("rejected = %d", rejected)
	}
	observer.Close()
}

// waitObserverCounts synchronizes on the worker's completed queue decisions.
func waitObserverCounts(t *testing.T, o *NetworkObserver, want uint64) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		stats := o.Stats()
		if stats.Delivered+stats.Dropped+stats.Rejected >= want &&
			stats.RawDelivered+stats.RawDropped >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for observer processing")
		}
		runtime.Gosched()
	}
}

func TestNetworkObserverDecodedBackpressure(t *testing.T) {
	transport := newFakeTransport()
	conn := cdp.NewConn(transport)
	done := make(chan struct{})
	go func() { defer close(done); _ = conn.Run(context.Background()) }()
	defer func() { _ = conn.Close(); <-done }()
	observer := newNetworkObserver(conn.RootSession().SubscribeTracked(4), 1)
	defer observer.Close()
	event := []byte(`{"method":"Network.loadingFinished","params":{"requestId":"synthetic","timestamp":1,"encodedDataLength":1}}`)
	transport.reads <- event
	waitObserverCounts(t, observer, 1)
	transport.reads <- event
	waitObserverCounts(t, observer, 2)
	if stats := observer.Stats(); stats != (NetworkObserverStats{RawDelivered: 2, Delivered: 1, Dropped: 1}) {
		t.Fatalf("counts = %+v", stats)
	}
}

func TestNetworkObserverTerminalStates(t *testing.T) {
	t.Run("normal close remains normal", func(t *testing.T) {
		transport := newFakeTransport()
		conn := cdp.NewConn(transport)
		done := make(chan struct{})
		go func() { defer close(done); _ = conn.Run(context.Background()) }()
		observer := newNetworkObserver(conn.RootSession().SubscribeTracked(1), 1)
		_ = conn.Close()
		<-done
		<-observer.Events()
		observer.Close()
		if err := observer.Err(); err != nil {
			t.Fatalf("normal closure: %v", err)
		}
	})
	t.Run("concurrent cancellation", func(t *testing.T) {
		transport := newFakeTransport()
		conn := cdp.NewConn(transport)
		done := make(chan struct{})
		go func() { defer close(done); _ = conn.Run(context.Background()) }()
		observer := newNetworkObserver(conn.RootSession().SubscribeTracked(1), 1)
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); observer.Close() }()
		}
		wg.Wait()
		<-observer.Events()
		if !errors.Is(observer.Err(), context.Canceled) {
			t.Fatalf("cancellation: %v", observer.Err())
		}
		_ = conn.Close()
		<-done
	})
}

func TestNetworkObserverQueuedDecodeErrorPrecedesCancellation(t *testing.T) {
	transport := newFakeTransport()
	conn := cdp.NewConn(transport)
	done := make(chan struct{})
	go func() { defer close(done); _ = conn.Run(context.Background()) }()
	defer func() { _ = conn.Close(); <-done }()
	raw := conn.RootSession().SubscribeTracked(3)
	transport.reads <- []byte(`{"method":"Page.frameResized","params":{}}`)
	transport.reads <- []byte(`{"method":"Network.loadingFinished","params":{"requestId":42,"private":"never echo this"}}`)
	transport.reads <- []byte(`{"method":"Network.loadingFailed","params":{}}`)
	deadline := time.Now().Add(time.Second)
	for {
		delivered, _ := raw.Counts()
		if delivered == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for raw event")
		}
		runtime.Gosched()
	}
	observer := newNetworkObserver(raw, 1)
	observer.Close()
	<-observer.Events()
	if err := observer.Err(); !errors.Is(err, ErrNetworkEventDecode) {
		t.Fatalf("decode failure lost: %v", err)
	}
	if got := observer.Stats(); got != (NetworkObserverStats{RawDelivered: 3, Ignored: 1, Rejected: 1, Abandoned: 1}) {
		t.Fatalf("stats: %+v", got)
	}
}

func TestNetworkObserverConcurrentUpstreamAndObserverClose(t *testing.T) {
	for i := 0; i < 50; i++ {
		transport := newFakeTransport()
		conn := cdp.NewConn(transport)
		done := make(chan struct{})
		go func() { defer close(done); _ = conn.Run(context.Background()) }()
		observer := newNetworkObserver(conn.RootSession().SubscribeTracked(1), 1)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); observer.Close() }()
		go func() { defer wg.Done(); _ = conn.Close() }()
		wg.Wait()
		<-done
		<-observer.Events()
		if err := observer.Err(); err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("unexpected terminal error: %v", err)
		}
	}
}
