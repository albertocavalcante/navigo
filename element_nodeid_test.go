package navigo

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	cdpdom "github.com/albertocavalcante/navigo/cdp/proto/dom"
	cdpruntime "github.com/albertocavalcante/navigo/cdp/proto/runtime"
)

const nodeIDPage = `<div id="box"><input id="a" data-k="v"><span class="s">one</span><span class="s">two</span></div><input id="b">`

func localNodeIDPage(t *testing.T) (context.Context, *Page) {
	t.Helper()
	ctx, page, _, _ := localObserverPage(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(nodeIDPage))
	}))
	t.Cleanup(server.Close)
	if _, err := page.Goto(ctx, server.URL); err != nil {
		t.Fatal(err)
	}
	return ctx, page
}

func mustQuery(ctx context.Context, t *testing.T, page *Page, selector string) *Element {
	t.Helper()
	element, err := page.QuerySelector(ctx, selector)
	if err != nil || element == nil {
		t.Fatalf("QuerySelector(%q) = %v, %v", selector, element, err)
	}
	return element
}

func TestElementNodeIDOperationsReportErrors(t *testing.T) {
	t.Parallel()

	t.Run("element gone from the document", func(t *testing.T) {
		t.Parallel()
		page, transport := newWaitTestPage(t)
		element := &Element{page: page, handle: &Handle{page: page, object: cdpruntime.RemoteObject{ObjectID: "obj-1"}}}
		done := make(chan error, 1)
		go func() {
			_, err := element.Attributes(context.Background())
			done <- err
		}()
		serveScript(t, transport, []scriptedReply{replyDocument, {method: cdpdom.CommandRequestNode, result: `{"nodeId":0}`}})

		if err := <-done; err == nil || !strings.Contains(err.Error(), "no longer in the page's document") {
			t.Fatalf("Attributes() error = %v", err)
		}
	})

	t.Run("ctx ends while another query holds the node IDs", func(t *testing.T) {
		t.Parallel()
		page, _ := newWaitTestPage(t)
		unlock, err := page.lockNodeIDs(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		if _, err := page.QuerySelector(ctx, "#a"); !errors.Is(err, context.Canceled) {
			t.Fatalf("QuerySelector() error = %v, want context.Canceled", err)
		}
	})
}

func TestElementSurvivesLaterQueriesWithLocalChrome(t *testing.T) {
	ctx, page := localNodeIDPage(t)
	a, box := mustQuery(ctx, t, page, "#a"), mustQuery(ctx, t, page, "#box")
	mustQuery(ctx, t, page, "#b") // resets Chrome's node ID map

	for name, call := range map[string]func() error{
		"Attributes": func() error { _, err := a.Attributes(ctx); return err },
		"Describe":   func() error { _, err := a.Describe(ctx); return err },
		"OuterHTML":  func() error { _, err := a.OuterHTML(ctx); return err },
		"SetAttribute": func() error {
			return a.SetAttribute(ctx, "data-k", "w")
		},
		"Focus":          func() error { return a.Focus(ctx) },
		"ScrollIntoView": func() error { return a.ScrollIntoView(ctx) },
		"Click":          func() error { return a.Click(ctx) },
		"Fill":           func() error { return a.Fill(ctx, "x") },
		"Press":          func() error { return a.Press(ctx, "Tab") },
		"Screenshot":     func() error { _, err := a.Screenshot(ctx); return err },
		"QuerySelector": func() error {
			span, err := box.QuerySelector(ctx, ".s")
			if err == nil && span == nil {
				t.Error("Element.QuerySelector() = nil")
			}
			return err
		},
		"QuerySelectorAll": func() error {
			spans, err := box.QuerySelectorAll(ctx, ".s")
			if err == nil && len(spans) != 2 {
				t.Errorf("Element.QuerySelectorAll() returned %d elements, want 2", len(spans))
			}
			return err
		},
	} {
		if err := call(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestSnapshotAndHandleElementsWithLocalChrome(t *testing.T) {
	ctx, page := localNodeIDPage(t)
	// Neither path needs an earlier query to have requested the document.
	handle, err := page.EvaluateHandle(ctx, `document.querySelector("#a")`)
	if err != nil {
		t.Fatal(err)
	}
	element, err := handle.AsElement(ctx)
	if err != nil {
		t.Fatalf("AsElement() = %v", err)
	}
	if _, err = element.Attributes(ctx); err != nil {
		t.Errorf("Attributes() = %v", err)
	}
	snapshot, err := page.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range snapshot.InteractiveNodes() {
		if err := snapshot.Click(ctx, node.Ref); err != nil {
			t.Errorf("Snapshot.Click(%s) = %v", node.Ref, err)
		}
	}
}

func TestConcurrentElementQueriesWithLocalChrome(t *testing.T) {
	ctx, page := localNodeIDPage(t)
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			for range 25 {
				box, err := page.QuerySelector(ctx, "#box")
				if err != nil {
					t.Errorf("QuerySelector() = %v", err)
					return
				}
				if _, err := box.Attributes(ctx); err != nil {
					t.Errorf("Attributes() = %v", err)
					return
				}
				if _, err := box.QuerySelectorAll(ctx, ".s"); err != nil {
					t.Errorf("QuerySelectorAll() = %v", err)
					return
				}
			}
		})
	}
	group.Wait()
}
