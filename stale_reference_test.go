package navigo

import (
	"context"
	"errors"
	"strings"
	"testing"

	cdpdom "github.com/albertocavalcante/navigo/cdp/proto/dom"
	cdpruntime "github.com/albertocavalcante/navigo/cdp/proto/runtime"
)

func TestOneShotCallsReportStaleReference(t *testing.T) {
	t.Parallel()

	const (
		noNode    = "Could not find node with given id"
		noContext = "Cannot find context with specified id"
	)
	ctx := context.Background()
	handle := func(page *Page) *Handle {
		return &Handle{page: page, object: cdpruntime.RemoteObject{ObjectID: "obj-1"}}
	}

	tests := []struct {
		name   string
		script []scriptedReply
		call   func(*Page) error
	}{
		{"Page.QuerySelector", []scriptedReply{replyDocument, replyQuery.failing(noNode)}, func(p *Page) error {
			_, err := p.QuerySelector(ctx, "#app")
			return err
		}},
		{"Handle.AsElement", []scriptedReply{replyDocument, {method: cdpdom.CommandRequestNode, fail: noContext}}, func(p *Page) error {
			_, err := handle(p).AsElement(ctx)
			return err
		}},
		{"Element.Focus", []scriptedReply{{method: cdpdom.CommandFocus, fail: noContext}}, func(p *Page) error {
			return (&Element{page: p, handle: handle(p)}).Focus(ctx)
		}},
		{"Element gone from the document", []scriptedReply{replyDocument, {method: cdpdom.CommandRequestNode, result: `{"nodeId":0}`}}, func(p *Page) error {
			_, err := (&Element{page: p, handle: handle(p)}).Attributes(ctx)
			return err
		}},
		{"backend node", []scriptedReply{{method: cdpdom.CommandDescribeNode, fail: "No node found for given backend id"}}, func(p *Page) error {
			_, err := p.resolveBackendNodeIDToElement(ctx, 22)
			return err
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			page, transport := newWaitTestPage(t)
			done := make(chan error, 1)
			go func() { done <- tt.call(page) }()
			serveScript(t, transport, tt.script)

			if err := <-done; !errors.Is(err, ErrStaleReference) {
				t.Fatalf("error = %v, want ErrStaleReference", err)
			}
		})
	}
}

func TestOtherFailuresAreNotStaleReferences(t *testing.T) {
	t.Parallel()

	page, transport := newWaitTestPage(t)
	done := make(chan error, 1)
	go func() {
		_, err := page.QuerySelector(context.Background(), "##")
		done <- err
	}()
	serveScript(t, transport, []scriptedReply{replyDocument, replyQuery.failing("DOM Error while querying")})

	if err := <-done; err == nil || errors.Is(err, ErrStaleReference) {
		t.Fatalf("QuerySelector() error = %v, want a different error", err)
	}
}

func TestCallFunctionWithoutContextReportsStaleReference(t *testing.T) {
	t.Parallel()

	page, _ := newWaitTestPage(t)
	clear(page.defaultContextByFrame)

	if _, err := page.CallFunction(context.Background(), "function() {}"); !errors.Is(err, ErrStaleReference) {
		t.Fatalf("CallFunction() error = %v, want ErrStaleReference", err)
	}
}

func TestReleaseOfStaleHandleSucceeds(t *testing.T) {
	t.Parallel()

	page, transport := newWaitTestPage(t)
	handle := &Handle{page: page, object: cdpruntime.RemoteObject{ObjectID: "obj-1"}}
	done := make(chan error, 1)
	go func() { done <- handle.Release(context.Background()) }()
	serveScript(t, transport, []scriptedReply{replyRelease.failing("Cannot find context with specified id")})

	if err := <-done; err != nil {
		t.Fatalf("Release() error = %v", err)
	}
}

func TestQuerySelectorAllReleasesPartialResults(t *testing.T) {
	t.Parallel()

	const twoNodes = `{"nodeIds":[2,3]}`
	failSecond := []scriptedReply{
		replyDescribe,
		replyResolve,
		replyDescribe.failing("Could not find node with given id"),
		replyRelease,
	}

	tests := []struct {
		name   string
		script []scriptedReply
		call   func(*Page) error
	}{
		{
			"Page",
			append([]scriptedReply{replyDocument, {method: cdpdom.CommandQuerySelectorAll, result: twoNodes}}, failSecond...),
			func(p *Page) error {
				_, err := p.QuerySelectorAll(context.Background(), "p")
				return err
			},
		},
		{
			"Element",
			append([]scriptedReply{
				replyDocument,
				{method: cdpdom.CommandRequestNode, result: `{"nodeId":9}`},
				{method: cdpdom.CommandQuerySelectorAll, result: twoNodes},
			}, failSecond...),
			func(p *Page) error {
				element := &Element{page: p, handle: &Handle{page: p, object: cdpruntime.RemoteObject{ObjectID: "obj-0"}}}
				_, err := element.QuerySelectorAll(context.Background(), "p")
				return err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			page, transport := newWaitTestPage(t)
			done := make(chan error, 1)
			go func() { done <- tt.call(page) }()
			serveScript(t, transport, tt.script)

			err := <-done
			if err == nil || !strings.Contains(err.Error(), "Could not find node") {
				t.Fatalf("QuerySelectorAll() error = %v", err)
			}
		})
	}
}
