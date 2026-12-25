package navigo

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/albertocavalcante/navigo/cdp"
	cdpfetch "github.com/albertocavalcante/navigo/cdp/proto/fetch"
)

func TestPageRouteContinuesByDefault(t *testing.T) {
	t.Parallel()

	transport := newFakeTransport()
	conn := cdp.NewConn(transport)
	page := &Page{session: conn.RootSession()}

	done := make(chan error, 1)
	go func() {
		done <- conn.Run(context.Background())
	}()

	cancelCh := make(chan func(), 1)
	errCh := make(chan error, 1)
	go func() {
		cancel, err := page.Route(context.Background(), "*example.com/api/*", func(_ context.Context, _ *InterceptedRequest) {})
		if err != nil {
			errCh <- err
			return
		}
		cancelCh <- cancel
	}()

	expectFetchEnable(t, transport, 1, "*example.com/api/*", cdpfetch.RequestStageRequest)

	var cancel func()
	select {
	case err := <-errCh:
		t.Fatalf("page.Route() error = %v", err)
	case cancel = <-cancelCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for page.Route()")
	}

	transport.reads <- []byte(`{"method":"Fetch.requestPaused","params":{"requestId":"fetch-1","request":{"url":"https://example.com/api/user","method":"GET","headers":{},"initialPriority":"High","referrerPolicy":"strict-origin-when-cross-origin"},"frameId":"frame-1","resourceType":"XHR"}}`)
	expectFetchContinue(t, transport, 2, "fetch-1", nil)

	cancel()
	expectFetchDisable(t, transport, 3)

	if err := conn.Close(); err != nil {
		t.Fatalf("conn.Close() error = %v", err)
	}
	if err := <-done; err != nil && err.Error() != "EOF" {
		t.Fatalf("conn.Run() error = %v", err)
	}
}

func TestPageRouteFulfillAndResponseBody(t *testing.T) {
	t.Parallel()

	transport := newFakeTransport()
	conn := cdp.NewConn(transport)
	page := &Page{session: conn.RootSession()}

	done := make(chan error, 1)
	go func() {
		done <- conn.Run(context.Background())
	}()

	bodyCh := make(chan []byte, 1)
	errCh := make(chan error, 1)
	cancelCh := make(chan func(), 1)
	go func() {
		cancel, err := page.Route(
			context.Background(),
			"*example.com/api/*",
			func(ctx context.Context, req *InterceptedRequest) {
				body, err := req.ResponseBody(ctx)
				if err != nil {
					errCh <- err
					return
				}
				bodyCh <- body
				if err := req.Fulfill(ctx, 201, []byte(`{"ok":true}`), WithFulfillHeader("content-type", "application/json")); err != nil {
					errCh <- err
				}
			},
			WithRouteStage(InterceptStageResponse),
		)
		if err != nil {
			errCh <- err
			return
		}
		cancelCh <- cancel
	}()

	expectFetchEnable(t, transport, 1, "*example.com/api/*", cdpfetch.RequestStageResponse)

	select {
	case err := <-errCh:
		t.Fatalf("page.Route() error = %v", err)
	case <-cancelCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for response-stage route registration")
	}

	transport.reads <- []byte(`{"method":"Fetch.requestPaused","params":{"requestId":"fetch-2","request":{"url":"https://example.com/api/user","method":"GET","headers":{},"initialPriority":"High","referrerPolicy":"strict-origin-when-cross-origin"},"frameId":"frame-1","resourceType":"XHR","responseStatusCode":200,"responseHeaders":[{"name":"content-type","value":"application/json"}]}}`)
	expectMethodAndReply(t, transport, 2, cdpfetch.CommandGetResponseBody, `{"body":"`+base64.StdEncoding.EncodeToString([]byte(`{"from":"origin"}`))+`","base64Encoded":true}`)
	expectFetchFulfill(t, transport, 3, "fetch-2", 201, []byte(`{"ok":true}`), []Header{{Name: "content-type", Value: "application/json"}})

	select {
	case err := <-errCh:
		t.Fatalf("route handler error = %v", err)
	case body := <-bodyCh:
		if got, want := string(body), `{"from":"origin"}`; got != want {
			t.Fatalf("body = %q, want %q", got, want)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for route handler body")
	}

	if err := conn.Close(); err != nil {
		t.Fatalf("conn.Close() error = %v", err)
	}
	if err := <-done; err != nil && err.Error() != "EOF" {
		t.Fatalf("conn.Run() error = %v", err)
	}
}

func TestPageRouteFailureKeepsOtherRoutes(t *testing.T) {
	t.Parallel()

	page, transport := newRouteTestPage(t)

	first := startRoute(page, "*a.test/*")
	expectFetchEnable(t, transport, 1, "*a.test/*", cdpfetch.RequestStageRequest)
	cancelFirst := awaitRoute(t, first)

	second := startRoute(page, "*b.test/*")
	expectFetchEnableError(t, transport, 2)
	// The earlier patterns are restored, not disabled.
	expectFetchEnable(t, transport, 3, "*a.test/*", cdpfetch.RequestStageRequest)
	if result := <-second; result.err == nil {
		t.Fatal("page.Route() error = nil, want enable error")
	}
	if got := page.routeCount(); got != 1 {
		t.Fatalf("routeCount() = %d, want 1", got)
	}

	cancelDone := runAsync(cancelFirst)
	expectFetchDisable(t, transport, 4)
	<-cancelDone
}

func TestPageRouteFailedFirstRouteLeavesCleanState(t *testing.T) {
	t.Parallel()

	page, transport := newRouteTestPage(t)

	first := startRoute(page, "*a.test/*")
	expectFetchEnableError(t, transport, 1)
	expectFetchDisable(t, transport, 2)
	if result := <-first; result.err == nil {
		t.Fatal("page.Route() error = nil, want enable error")
	}
	page.mu.Lock()
	routes, done, cancel := len(page.routes), page.routeDone, page.routeCancel
	page.mu.Unlock()
	if routes != 0 || done != nil || cancel != nil {
		t.Fatalf("routes = %d, loop running = %t, want a clean state", routes, done != nil || cancel != nil)
	}

	second := startRoute(page, "*b.test/*")
	expectFetchEnable(t, transport, 3, "*b.test/*", cdpfetch.RequestStageRequest)
	awaitRoute(t, second)
}

// A route change must not send its patterns while another is in flight:
// Chrome would keep whichever arrived last, and a failure or a last cancel
// could act on a route set that is already out of date.
func TestPageRouteChangesAreSerialized(t *testing.T) {
	t.Parallel()

	page, transport := newRouteTestPage(t)

	first := startRoute(page, "*a.test/*")
	expectFetchEnable(t, transport, 1, "*a.test/*", cdpfetch.RequestStageRequest)
	cancelFirst := awaitRoute(t, first)

	second := startRoute(page, "*b.test/*")
	var enable []byte
	select {
	case enable = <-transport.sends:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the second enable")
	}

	cancelDone := runAsync(cancelFirst)
	select {
	case sent := <-transport.sends:
		t.Fatalf("sent %s while another route change was in flight", sent)
	case <-time.After(100 * time.Millisecond):
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := page.Route(ctx, "*c.test/*", func(context.Context, *InterceptedRequest) {}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("page.Route() while busy error = %v, want deadline exceeded", err)
	}

	var msg struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(enable, &msg); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	transport.reads <- []byte(`{"id":` + jsonNumber(msg.ID) + `,"result":{}}`)
	awaitRoute(t, second)

	expectFetchEnable(t, transport, 3, "*b.test/*", cdpfetch.RequestStageRequest)
	<-cancelDone
}

type routeResult struct {
	cancel func()
	err    error
}

func newRouteTestPage(t *testing.T) (*Page, *fakeTransport) {
	t.Helper()

	transport := newFakeTransport()
	conn := cdp.NewConn(transport)
	done := make(chan error, 1)
	go func() {
		done <- conn.Run(context.Background())
	}()
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Errorf("conn.Close() error = %v", err)
		}
		if err := <-done; err != nil && err.Error() != "EOF" {
			t.Errorf("conn.Run() error = %v", err)
		}
	})

	return &Page{session: conn.RootSession()}, transport
}

func startRoute(page *Page, pattern string) <-chan routeResult {
	result := make(chan routeResult, 1)
	go func() {
		cancel, err := page.Route(context.Background(), pattern, func(context.Context, *InterceptedRequest) {})
		result <- routeResult{cancel: cancel, err: err}
	}()
	return result
}

func awaitRoute(t *testing.T, result <-chan routeResult) func() {
	t.Helper()

	select {
	case got := <-result:
		if got.err != nil {
			t.Fatalf("page.Route() error = %v", got.err)
		}
		return got.cancel
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for page.Route()")
		return nil
	}
}

func runAsync(fn func()) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	return done
}

func expectFetchEnableError(t *testing.T, transport *fakeTransport, id int) {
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
		if msg.ID != id || msg.Method != cdpfetch.CommandEnable {
			t.Fatalf("sent id %d %s, want id %d %s", msg.ID, msg.Method, id, cdpfetch.CommandEnable)
		}
		transport.reads <- []byte(`{"id":` + jsonNumber(id) + `,"error":{"code":-32000,"message":"enable refused"}}`)
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s", cdpfetch.CommandEnable)
	}
}

func expectFetchEnable(t *testing.T, transport *fakeTransport, id int, pattern string, stage cdpfetch.RequestStage) {
	t.Helper()

	select {
	case sent := <-transport.sends:
		var msg struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Patterns []struct {
					URLPattern   string `json:"urlPattern"`
					RequestStage string `json:"requestStage"`
				} `json:"patterns"`
			} `json:"params"`
		}
		if err := json.Unmarshal(sent, &msg); err != nil {
			t.Fatalf("json.Unmarshal() error = %v", err)
		}
		if got, want := msg.ID, id; got != want {
			t.Fatalf("msg.ID = %d, want %d", got, want)
		}
		if got, want := msg.Method, cdpfetch.CommandEnable; got != want {
			t.Fatalf("msg.Method = %q, want %q", got, want)
		}
		if len(msg.Params.Patterns) != 1 {
			t.Fatalf("len(msg.Params.Patterns) = %d, want 1", len(msg.Params.Patterns))
		}
		if got, want := msg.Params.Patterns[0].URLPattern, pattern; got != want {
			t.Fatalf("pattern = %q, want %q", got, want)
		}
		if got, want := msg.Params.Patterns[0].RequestStage, string(stage); got != want {
			t.Fatalf("stage = %q, want %q", got, want)
		}
		transport.reads <- []byte(`{"id":` + jsonNumber(id) + `,"result":{}}`)
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s", cdpfetch.CommandEnable)
	}
}

func expectFetchDisable(t *testing.T, transport *fakeTransport, id int) {
	t.Helper()
	expectMethodAndReply(t, transport, id, cdpfetch.CommandDisable, `{}`)
}

func expectFetchContinue(t *testing.T, transport *fakeTransport, id int, requestID string, check func(map[string]any)) {
	t.Helper()

	select {
	case sent := <-transport.sends:
		var msg map[string]any
		if err := json.Unmarshal(sent, &msg); err != nil {
			t.Fatalf("json.Unmarshal() error = %v", err)
		}
		if got, want := msg["id"], float64(id); got != want {
			t.Fatalf("msg[id] = %v, want %v", got, want)
		}
		if got, want := msg["method"], cdpfetch.CommandContinueRequest; got != want {
			t.Fatalf("msg[method] = %v, want %v", got, want)
		}
		params, _ := msg["params"].(map[string]any)
		if got, want := params["requestId"], requestID; got != want {
			t.Fatalf("params[requestId] = %v, want %v", got, want)
		}
		if check != nil {
			check(params)
		}
		transport.reads <- []byte(`{"id":` + jsonNumber(id) + `,"result":{}}`)
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s", cdpfetch.CommandContinueRequest)
	}
}

func expectFetchFulfill(t *testing.T, transport *fakeTransport, id int, requestID string, status int, body []byte, headers []Header) {
	t.Helper()

	select {
	case sent := <-transport.sends:
		var msg map[string]any
		if err := json.Unmarshal(sent, &msg); err != nil {
			t.Fatalf("json.Unmarshal() error = %v", err)
		}
		if got, want := msg["id"], float64(id); got != want {
			t.Fatalf("msg[id] = %v, want %v", got, want)
		}
		if got, want := msg["method"], cdpfetch.CommandFulfillRequest; got != want {
			t.Fatalf("msg[method] = %v, want %v", got, want)
		}
		params, _ := msg["params"].(map[string]any)
		if got, want := params["requestId"], requestID; got != want {
			t.Fatalf("params[requestId] = %v, want %v", got, want)
		}
		if got, want := params["responseCode"], float64(status); got != want {
			t.Fatalf("params[responseCode] = %v, want %v", got, want)
		}
		if got, want := params["body"], base64.StdEncoding.EncodeToString(body); got != want {
			t.Fatalf("params[body] = %v, want %v", got, want)
		}
		rawHeaders, _ := params["responseHeaders"].([]any)
		if len(rawHeaders) != len(headers) {
			t.Fatalf("len(params[responseHeaders]) = %d, want %d", len(rawHeaders), len(headers))
		}
		for idx, header := range headers {
			rawHeader, _ := rawHeaders[idx].(map[string]any)
			if got, want := rawHeader["name"], header.Name; got != want {
				t.Fatalf("header[%d].name = %v, want %v", idx, got, want)
			}
			if got, want := rawHeader["value"], header.Value; got != want {
				t.Fatalf("header[%d].value = %v, want %v", idx, got, want)
			}
		}
		transport.reads <- []byte(`{"id":` + jsonNumber(id) + `,"result":{}}`)
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s", cdpfetch.CommandFulfillRequest)
	}
}

func jsonNumber(value int) string {
	return strconv.Itoa(value)
}

// The expected results are what Chrome does with the same urlPattern in
// Fetch.enable: it pauses the request exactly when want is true.
func TestGlobMatchFollowsCDP(t *testing.T) {
	t.Parallel()

	const host = "https://example.com"
	for _, tc := range []struct {
		pattern, path string
		want          bool
	}{
		{`*example.com/a\?b=1`, "/a?b=1", true},
		{`*example.com/a\?b=1`, "/aXb=1", false},
		{`*example.com/a\*`, "/a*", true},
		{`*example.com/a\*`, "/ab", false},
		{`*example.com/\a\b`, "/ab", true},
		{`*example.com/ab\`, "/ab", true},
		{`*example.com/?\`, "/b", false},
		{`*example.com/a\\b`, `/a\b`, true},
		{`*example.com/a?c`, "/ac", true},
		{`*example.com/a?c`, "/abc", true},
		{`*example.com/a?c`, "/abbc", false},
		{`*example.com/a??c`, "/ac", true},
		{`*example.com/a??c`, "/abc", true},
		{`*example.com/a??c`, "/abbbc", false},
		{`*example.com/ab?`, "/ab", true},
		{`*example.com/a*?`, "/a", true},
		// Chrome takes the first place a literal run fits and does not go back.
		{`*example.com/?aa?b`, "/aaaxb", false},
		{`*example.com/a`, "/a", true},
		{`example.com/a`, "/a", false},
		{`*example.com/a`, "/ab", false},
		{`*/a*c`, "/abcbc", true},
		{`*`, "/anything", true},
	} {
		if got := globMatch(tc.pattern, host+tc.path); got != tc.want {
			t.Errorf("globMatch(%q, %q) = %t, want %t", tc.pattern, host+tc.path, got, tc.want)
		}
	}
}
