package navigo

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Both pages put a button and a field in the same places, so an input aimed at
// page A would land on page B. Page B records every event it receives.
const (
	stalePageA = `<title>A</title><button id="x" style="display:block;width:200px;height:60px">Cancel</button><input id="i" style="display:block;width:200px">`
	stalePageB = `<title>B</title><button id="x" style="display:block;width:200px;height:60px">Delete account</button><input id="i" style="display:block;width:200px">
<script>window.seen = [];
for (const type of ["mousedown","mouseup","click","keydown","keyup","input","focus","scroll"]) {
	addEventListener(type, e => { if (e.target !== window) seen.push(type + " " + e.target.id) }, true)
}</script>`
)

func elementActions(ctx context.Context, button, field *Element) map[string]func() error {
	return map[string]func() error{
		"Attributes":       func() error { _, err := button.Attributes(ctx); return err },
		"Describe":         func() error { _, err := button.Describe(ctx); return err },
		"OuterHTML":        func() error { _, err := button.OuterHTML(ctx); return err },
		"SetAttribute":     func() error { return button.SetAttribute(ctx, "data-k", "w") },
		"Focus":            func() error { return button.Focus(ctx) },
		"ScrollIntoView":   func() error { return button.ScrollIntoView(ctx) },
		"Click":            func() error { return button.Click(ctx) },
		"Type":             func() error { return field.Type(ctx, "secret") },
		"Fill":             func() error { return field.Fill(ctx, "secret") },
		"Press":            func() error { return button.Press(ctx, "Enter") },
		"Screenshot":       func() error { _, err := button.Screenshot(ctx); return err },
		"QuerySelector":    func() error { _, err := button.QuerySelector(ctx, "*"); return err },
		"QuerySelectorAll": func() error { _, err := button.QuerySelectorAll(ctx, "*"); return err },
	}
}

func assertNoEvents(ctx context.Context, t *testing.T, page *Page) {
	t.Helper()
	seen, err := page.Evaluate(ctx, `window.seen.join(", ")`)
	if err != nil {
		t.Fatal(err)
	}
	if seen != "" {
		t.Errorf("page B received events: %s", seen)
	}
}

func localStaleSite(t *testing.T) (context.Context, *Page, string) {
	t.Helper()
	ctx, page, _, _ := localObserverPage(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		body := stalePageA
		if r.URL.Path == "/b" {
			body = stalePageB
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return ctx, page, server.URL
}

func waitForTitle(ctx context.Context, t *testing.T, page *Page, title string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if got, err := page.Evaluate(ctx, `document.readyState + " " + document.title`); err == nil && got == "complete "+title {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("page %q did not load", title)
}

func TestElementFromReplacedDocumentFailsWithLocalChrome(t *testing.T) {
	ctx, page, site := localStaleSite(t)
	gotoB := func(url string) func() {
		return func() {
			if _, err := page.Goto(ctx, url); err != nil {
				t.Fatal(err)
			}
		}
	}

	for name, leave := range map[string]func(){
		"same origin": gotoB(site + "/b"),
		"cross site":  gotoB(strings.Replace(site, "127.0.0.1", "localhost", 1) + "/b"),
		"page initiated": func() {
			if _, err := page.Evaluate(ctx, `setTimeout(() => location.href = "/b", 0)`); err != nil {
				t.Fatal(err)
			}
			waitForTitle(ctx, t, page, "B")
		},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := page.Goto(ctx, site+"/a"); err != nil {
				t.Fatal(err)
			}
			button, field := mustQuery(ctx, t, page, "#x"), mustQuery(ctx, t, page, "#i")
			leave()
			// A query on the new page makes its nodes known to the client.
			mustQuery(ctx, t, page, "#x")

			for action, call := range elementActions(ctx, button, field) {
				if err := call(); !errors.Is(err, ErrStaleReference) {
					t.Errorf("%s on an element of the previous page = %v, want ErrStaleReference", action, err)
				}
			}
			assertNoEvents(ctx, t, page)
		})
	}
}

func TestSnapshotFromReplacedDocumentFailsWithLocalChrome(t *testing.T) {
	ctx, page, site := localStaleSite(t)
	for name, target := range map[string]string{
		"same origin": site + "/b",
		"cross site":  strings.Replace(site, "127.0.0.1", "localhost", 1) + "/b",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := page.Goto(ctx, site+"/a"); err != nil {
				t.Fatal(err)
			}
			snapshot, err := page.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := page.Goto(ctx, target); err != nil {
				t.Fatal(err)
			}
			for _, node := range snapshot.InteractiveNodes() {
				if err := snapshot.Click(ctx, node.Ref); !errors.Is(err, ErrStaleReference) {
					t.Errorf("Snapshot.Click(%s %q) on the previous page = %v, want ErrStaleReference", node.Role, node.Name, err)
				}
			}
			assertNoEvents(ctx, t, page)
		})
	}
}

// A removed element can still be read, but takes no input.
func TestDetachedElementTakesNoInputWithLocalChrome(t *testing.T) {
	ctx, page, site := localStaleSite(t)
	if _, err := page.Goto(ctx, site+"/b"); err != nil {
		t.Fatal(err)
	}
	button, field := mustQuery(ctx, t, page, "#x"), mustQuery(ctx, t, page, "#i")
	if _, err := page.Evaluate(ctx, `document.querySelectorAll("#x,#i").forEach(e => e.remove()); window.seen.length = 0`); err != nil {
		t.Fatal(err)
	}

	actions := elementActions(ctx, button, field)
	for _, action := range []string{"Focus", "ScrollIntoView", "Click", "Type", "Fill", "Press", "Screenshot"} {
		if err := actions[action](); err == nil {
			t.Errorf("%s on a removed element succeeded", action)
		}
	}
	if _, err := button.OuterHTML(ctx); err != nil {
		t.Errorf("OuterHTML() on a removed element = %v", err)
	}
	assertNoEvents(ctx, t, page)
}

// An iframe that navigates leaves its old nodes like removed ones: the page's
// document, which they can still be resolved in, has not been replaced.
func TestElementOfNavigatedFrameTakesNoInputWithLocalChrome(t *testing.T) {
	ctx, page, site := localStaleSite(t)
	if _, err := page.Goto(ctx, site+"/b"); err != nil {
		t.Fatal(err)
	}
	// load puts a document into the iframe and records the events it receives.
	load := func(label string) {
		t.Helper()
		if _, err := page.Evaluate(ctx, `new Promise(done => {
			const frame = document.querySelector("iframe") || document.body.appendChild(document.createElement("iframe"));
			frame.onload = () => {
				for (const type of ["mousedown","click","keydown","input","focus"]) {
					frame.contentWindow.addEventListener(type, e => window.seen.push("frame " + type), true);
				}
				done(true);
			};
			frame.srcdoc = '<button>`+label+`</button><input>';
		})`); err != nil {
			t.Fatal(err)
		}
	}
	element := func(selector string) *Element {
		t.Helper()
		handle, err := page.EvaluateHandle(ctx, `document.querySelector("iframe").contentDocument.querySelector("`+selector+`")`)
		if err != nil {
			t.Fatal(err)
		}
		found, err := handle.AsElement(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}

	load("old")
	button, field := element("button"), element("input")
	load("new")
	if _, err := page.Evaluate(ctx, `window.seen.length = 0`); err != nil {
		t.Fatal(err)
	}

	actions := elementActions(ctx, button, field)
	for _, action := range []string{"Focus", "ScrollIntoView", "Click", "Type", "Fill", "Press", "Screenshot"} {
		if err := actions[action](); err == nil {
			t.Errorf("%s on an element of the previous frame document succeeded", action)
		}
	}
	assertNoEvents(ctx, t, page)
}
