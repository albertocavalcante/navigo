package navigo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/albertocavalcante/navigo/cdp"
	cdpdom "github.com/albertocavalcante/navigo/cdp/proto/dom"
	cdpruntime "github.com/albertocavalcante/navigo/cdp/proto/runtime"
)

type scriptedReply struct {
	method string
	result string // used when failure is empty
	fail   string // CDP error message
}

func (r scriptedReply) failing(message string) scriptedReply {
	r.fail = message
	return r
}

var (
	replyDocument = scriptedReply{method: cdpdom.CommandGetDocument, result: `{"root":{"nodeId":1,"backendNodeId":1,"nodeType":9,"nodeName":"#document","localName":"","nodeValue":""}}`}
	replyQuery    = scriptedReply{method: cdpdom.CommandQuerySelector, result: `{"nodeId":2}`}
	replyDescribe = scriptedReply{method: cdpdom.CommandDescribeNode, result: `{"node":{"nodeId":2,"backendNodeId":22,"nodeType":1,"nodeName":"DIV","localName":"div","nodeValue":""}}`}
	replyResolve  = scriptedReply{method: cdpdom.CommandResolveNode, result: `{"object":{"type":"object","subtype":"node","objectId":"obj-node-1"}}`}
	replyVisible  = scriptedReply{method: cdpruntime.CommandCallFunctionOn, result: `{"result":{"type":"boolean","value":true}}`}
	replyHidden   = scriptedReply{method: cdpruntime.CommandCallFunctionOn, result: `{"result":{"type":"boolean","value":false}}`}
	replyRelease  = scriptedReply{method: cdpruntime.CommandReleaseObject, result: `{}`}

	foundVisible = []scriptedReply{replyDocument, replyQuery, replyDescribe, replyResolve, replyVisible}
)

func newWaitTestPage(t *testing.T) (*Page, *fakeTransport) {
	t.Helper()
	transport := newFakeTransport()
	conn := cdp.NewConn(transport)
	go func() { _ = conn.Run(context.Background()) }()
	t.Cleanup(func() { _ = conn.Close() })

	return &Page{
		session:               conn.RootSession(),
		contextsByID:          map[cdpruntime.ExecutionContextID]executionContextState{},
		defaultContextByFrame: map[string]cdpruntime.ExecutionContextID{"frame-1": 7},
		mainFrameID:           "frame-1",
	}, transport
}

func serveScript(t *testing.T, transport *fakeTransport, script []scriptedReply) {
	t.Helper()
	for i, reply := range script {
		select {
		case sent := <-transport.sends:
			var msg struct {
				ID     int    `json:"id"`
				Method string `json:"method"`
			}
			if err := json.Unmarshal(sent, &msg); err != nil {
				t.Fatalf("json.Unmarshal() error = %v", err)
			}
			if msg.Method != reply.method {
				t.Fatalf("request %d method = %s, want %s", i, msg.Method, reply.method)
			}
			if reply.fail != "" {
				transport.reads <- fmt.Appendf(nil, `{"id":%d,"error":{"code":-32000,"message":%q}}`, msg.ID, reply.fail)
				continue
			}
			transport.reads <- fmt.Appendf(nil, `{"id":%d,"result":%s}`, msg.ID, reply.result)
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for request %d (%s)", i, reply.method)
		}
	}
}

type waitOutcome struct {
	element *Element
	err     error
}

func startWait(ctx context.Context, page *Page, state WaitState) <-chan waitOutcome {
	done := make(chan waitOutcome, 1)
	go func() {
		element, err := page.WaitForSelector(ctx, "#app", WithWaitState(state), WithPollInterval(time.Millisecond))
		done <- waitOutcome{element, err}
	}()
	return done
}

func awaitOutcome(t *testing.T, done <-chan waitOutcome) waitOutcome {
	t.Helper()
	select {
	case outcome := <-done:
		return outcome
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for page.WaitForSelector()")
		return waitOutcome{}
	}
}

func TestPageWaitForSelectorRetriesDocumentReplacement(t *testing.T) {
	t.Parallel()

	const (
		noNode    = "Could not find node with given id"
		noNodeID  = "No node with given id found"
		noContext = "Cannot find context with specified id"
	)
	upTo := func(n int, failure string) []scriptedReply {
		script := slices.Clone(foundVisible[:n])
		script[n-1] = script[n-1].failing(failure)
		return script
	}

	tests := []struct {
		name  string
		state WaitState
		first []scriptedReply // the poll that hits the reload
	}{
		{"get document", WaitStateVisible, upTo(1, "Inspected target navigated or closed")},
		{"query selector", WaitStateVisible, upTo(2, noNode)},
		{"describe node", WaitStateVisible, upTo(3, noNode)},
		{"resolve node missing", WaitStateVisible, upTo(4, noNodeID)},
		{"resolve node other document", WaitStateVisible, upTo(4, "Node with given id does not belong to the document")},
		{"visibility context gone", WaitStateVisible, append(upTo(5, noContext), replyRelease.failing(noContext))},
		{"visibility context destroyed", WaitStateVisible, append(upTo(5, "Execution context was destroyed."), replyRelease)},
		{"visibility object gone", WaitStateVisible, append(upTo(5, "Could not find object with given id"), replyRelease.failing("Could not find object with given id"))},
		{"release of not yet visible element", WaitStateVisible, append(slices.Clone(foundVisible[:4]), replyHidden, replyRelease.failing(noContext))},
		{"hidden state", WaitStateHidden, append(upTo(5, noContext), replyRelease.failing(noContext))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			page, transport := newWaitTestPage(t)
			done := startWait(context.Background(), page, tt.state)

			serveScript(t, transport, tt.first)
			if tt.state == WaitStateHidden {
				serveScript(t, transport, []scriptedReply{replyDocument, {method: cdpdom.CommandQuerySelector, result: `{"nodeId":0}`}})
			} else {
				serveScript(t, transport, foundVisible)
			}

			outcome := awaitOutcome(t, done)
			if outcome.err != nil {
				t.Fatalf("page.WaitForSelector() error = %v", outcome.err)
			}
			if got, want := outcome.element != nil, tt.state == WaitStateVisible; got != want {
				t.Fatalf("page.WaitForSelector() element present = %t, want %t", got, want)
			}
		})
	}
}

func TestPageWaitForSelectorRetriesMissingExecutionContext(t *testing.T) {
	t.Parallel()

	page, transport := newWaitTestPage(t)
	clear(page.defaultContextByFrame)
	done := startWait(context.Background(), page, WaitStateVisible)

	serveScript(t, transport, foundVisible[:3])
	// The next request proves the poll failed without a context and started over.
	select {
	case sent := <-transport.sends:
		page.recordExecutionContextCreated(cdpruntime.ExecutionContextCreated{
			Context: cdpruntime.ExecutionContextDescription{ID: 8, AuxData: []byte(`{"frameId":"frame-1","isDefault":true}`)},
		})
		transport.sends <- sent
	case outcome := <-done:
		t.Fatalf("page.WaitForSelector() returned early: %v", outcome.err)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the retry")
	}
	serveScript(t, transport, foundVisible)

	if outcome := awaitOutcome(t, done); outcome.err != nil {
		t.Fatalf("page.WaitForSelector() error = %v", outcome.err)
	}
}

func TestPageWaitForSelectorReturnsRealErrorsAtOnce(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		script []scriptedReply
		want   string
	}{
		{"invalid selector", []scriptedReply{replyDocument, replyQuery.failing("DOM Error while querying")}, "DOM Error while querying"},
		{"release failure", append(slices.Clone(foundVisible[:4]), replyHidden, replyRelease.failing("Internal error")), "Internal error"},
		{
			"release failure after stale check",
			append(slices.Clone(foundVisible[:4]), replyVisible.failing("Cannot find context with specified id"), replyRelease.failing("Internal error")),
			"Internal error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			page, transport := newWaitTestPage(t)
			done := startWait(context.Background(), page, WaitStateVisible)
			serveScript(t, transport, tt.script)

			outcome := awaitOutcome(t, done)
			if outcome.err == nil || !strings.Contains(outcome.err.Error(), tt.want) {
				t.Fatalf("page.WaitForSelector() error = %v, want %q", outcome.err, tt.want)
			}
		})
	}
}

func TestPageWaitForSelectorReportsLastRetriedError(t *testing.T) {
	t.Parallel()

	page, transport := newWaitTestPage(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan waitOutcome, 1)
	go func() {
		element, err := page.WaitForSelector(ctx, "#app", WithPollInterval(time.Millisecond))
		done <- waitOutcome{element, err}
	}()
	serveScript(t, transport, []scriptedReply{replyDocument, replyQuery.failing("Could not find node with given id")})
	// The next poll's request shows the failure was consumed. ctx then ends
	// while that poll is waiting for its reply.
	select {
	case <-transport.sends:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the second poll")
	}
	cancel()

	outcome := awaitOutcome(t, done)
	if !errors.Is(outcome.err, context.Canceled) {
		t.Fatalf("page.WaitForSelector() error = %v, want context.Canceled", outcome.err)
	}
	if !strings.HasPrefix(outcome.err.Error(), `wait for selector "#app": `) {
		t.Fatalf("page.WaitForSelector() error = %v, want the wait prefix", outcome.err)
	}
	var protocolErr *cdp.Error
	if !errors.As(outcome.err, &protocolErr) {
		t.Fatalf("page.WaitForSelector() error = %v, want the last CDP error too", outcome.err)
	}
}

// Every load but the last holds a hidden target and reloads itself shortly, so
// each poll runs the whole chain while the document is being replaced.
func TestWaitForSelectorDuringReloadsWithLocalChrome(t *testing.T) {
	ctx, page, _, _ := localObserverPage(t)
	const reloads = 60
	var loads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html")
		n := loads.Add(1)
		if n < reloads {
			_, _ = fmt.Fprintf(w, `<div id=target style="display:none">x</div><script>setTimeout(()=>location.reload(),%d)</script>`, n%20)
			return
		}
		_, _ = fmt.Fprint(w, `<div id=target>ready</div>`)
	}))
	defer server.Close()

	for range 3 {
		loads.Store(0)
		if _, err := page.Goto(ctx, server.URL, WithWaitUntil(WaitUntilCommit)); err != nil {
			t.Fatal(err)
		}
		element, err := page.WaitForSelector(ctx, "#target", WithPollInterval(time.Millisecond))
		if err != nil {
			t.Fatalf("WaitForSelector() after %d loads: %v", loads.Load(), err)
		}
		if err := element.Release(ctx); err != nil {
			t.Fatalf("Release() = %v", err)
		}
	}
}
