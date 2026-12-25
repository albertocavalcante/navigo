package navigo

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const filesPage = `<title>files</title>
<input type="file" id="one">
<input type="file" id="many" multiple>
<input type="file" id="hidden" hidden>
<input type="file" id="off" disabled>
<fieldset disabled><input type="file" id="fieldset"></fieldset>
<input type="file" id="dir" webkitdirectory>
<input type="text" id="text">
<div id="host"></div>
<button id="open" onclick="document.querySelector('#hidden').click()">Upload</button>
<button id="openMany" onclick="document.querySelector('#many').click()">Upload several</button>
<button id="detached" onclick="window.made = Object.assign(document.createElement('input'), {type: 'file'}); made.click()">Detached</button>
<button id="nothing">Nothing</button>
<div id="closedHost"></div>
<iframe srcdoc="<input type=file hidden><button onclick='document.querySelector(&quot;input&quot;).click()'>In frame</button>"></iframe>
<script>
window.changes = [];
addEventListener("change", e => changes.push(e.target.id), true);
document.querySelector("#host").attachShadow({mode: "open"}).innerHTML = '<input type="file">';
const closed = document.querySelector("#closedHost").attachShadow({mode: "closed"});
closed.innerHTML = '<input type="file"><button style="width:100px;height:30px">Closed</button>';
window.closedInput = closed.querySelector("input");
closed.querySelector("button").onclick = () => closedInput.click();
</script>`

func localFilesPage(t *testing.T) (context.Context, *Page, string) {
	t.Helper()
	ctx, page, _, _ := localObserverPage(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(filesPage))
	}))
	t.Cleanup(server.Close)
	if _, err := page.Goto(ctx, server.URL); err != nil {
		t.Fatal(err)
	}
	return ctx, page, server.URL
}

// writeFiles creates a file per name whose content is its name, and returns
// their absolute paths.
func writeFiles(t *testing.T, names ...string) []string {
	t.Helper()
	dir := t.TempDir()
	paths := make([]string, len(names))
	for i, name := range names {
		paths[i] = filepath.Join(dir, name)
		if err := os.WriteFile(paths[i], []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return paths
}

func elementFor(ctx context.Context, t *testing.T, page *Page, expression string) *Element {
	t.Helper()
	handle, err := page.EvaluateHandle(ctx, expression)
	if err != nil {
		t.Fatal(err)
	}
	element, err := handle.AsElement(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return element
}

// assertFiles checks the names of a field's files and that the page can read
// them.
func assertFiles(ctx context.Context, t *testing.T, element *Element, want string) {
	t.Helper()
	got, err := element.handle.CallFunction(ctx, `async function() {
		const parts = [];
		for (const file of this.files) parts.push(file.name + "=" + await file.text());
		return parts.join(",");
	}`)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("files = %q, want %q", got, want)
	}
}

func TestSetFilesWithLocalChrome(t *testing.T) {
	ctx, page, _ := localFilesPage(t)
	paths := writeFiles(t, "a.txt", "b.txt")

	one := mustQuery(ctx, t, page, "#one")
	if err := one.SetFiles(ctx, paths[0]); err != nil {
		t.Fatalf("SetFiles(one) = %v", err)
	}
	assertFiles(ctx, t, one, "a.txt=a.txt")

	many := mustQuery(ctx, t, page, "#many")
	if err := many.SetFiles(ctx, paths...); err != nil {
		t.Fatalf("SetFiles(many) = %v", err)
	}
	assertFiles(ctx, t, many, "a.txt=a.txt,b.txt=b.txt")

	hidden := mustQuery(ctx, t, page, "#hidden")
	if err := hidden.SetFiles(ctx, paths[1]); err != nil {
		t.Fatalf("SetFiles(hidden) = %v", err)
	}
	assertFiles(ctx, t, hidden, "b.txt=b.txt")

	shadow := elementFor(ctx, t, page, `document.querySelector("#host").shadowRoot.querySelector("input")`)
	if err := shadow.SetFiles(ctx, paths[0]); err != nil {
		t.Fatalf("SetFiles(shadow) = %v", err)
	}
	assertFiles(ctx, t, shadow, "a.txt=a.txt")

	frame := elementFor(ctx, t, page, `document.querySelector("iframe").contentDocument.querySelector("input")`)
	if err := frame.SetFiles(ctx, paths[0]); err != nil {
		t.Fatalf("SetFiles(frame) = %v", err)
	}
	assertFiles(ctx, t, frame, "a.txt=a.txt")

	changes, err := page.Evaluate(ctx, `changes.join(",")`)
	if err != nil {
		t.Fatal(err)
	}
	if changes != "one,many,hidden" { // shadow and frame events do not reach the window
		t.Errorf("change events = %q", changes)
	}
}

func TestSetFilesRelativePathWithLocalChrome(t *testing.T) {
	ctx, page, _ := localFilesPage(t)
	paths := writeFiles(t, "rel.txt")
	t.Chdir(filepath.Dir(paths[0]))

	one := mustQuery(ctx, t, page, "#one")
	if err := one.SetFiles(ctx, "rel.txt"); err != nil {
		t.Fatalf("SetFiles(relative) = %v", err)
	}
	assertFiles(ctx, t, one, "rel.txt=rel.txt")
}

func TestSetFilesErrorsWithLocalChrome(t *testing.T) {
	ctx, page, _ := localFilesPage(t)
	paths := writeFiles(t, "a.txt", "b.txt")
	missing := filepath.Join(filepath.Dir(paths[0]), "missing.txt")

	for name, test := range map[string]struct {
		selector string
		paths    []string
		want     string
	}{
		"missing file":         {"#many", []string{paths[0], missing}, "missing.txt"},
		"directory":            {"#one", []string{filepath.Dir(paths[0])}, "not a regular file"},
		"empty path":           {"#one", []string{""}, "empty path"},
		"no paths":             {"#one", nil, "no files"},
		"text field":           {"#text", paths[:1], "not a file field"},
		"button":               {"#open", paths[:1], "not a file field"},
		"disabled":             {"#off", paths[:1], "disabled"},
		"disabled by fieldset": {"#fieldset", paths[:1], "disabled"},
		"directory field":      {"#dir", paths[:1], "directory"},
		"several on single":    {"#one", paths, "one file"},
	} {
		t.Run(name, func(t *testing.T) {
			element := mustQuery(ctx, t, page, test.selector)
			err := element.SetFiles(ctx, test.paths...)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("SetFiles() = %v, want an error containing %q", err, test.want)
			}
			if name == "missing file" && !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("SetFiles() = %v, want fs.ErrNotExist", err)
			}
		})
	}

	count, err := page.Evaluate(ctx, `changes.length`)
	if err != nil {
		t.Fatal(err)
	}
	if count != float64(0) {
		t.Errorf("refused calls changed %v fields", count)
	}
}

func TestSetFilesOnReplacedDocumentWithLocalChrome(t *testing.T) {
	ctx, page, url := localFilesPage(t)
	paths := writeFiles(t, "secret.txt")

	for name, target := range map[string]string{
		"same origin": url + "/b",
		"cross site":  strings.Replace(url, "127.0.0.1", "localhost", 1) + "/b",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := page.Goto(ctx, url); err != nil {
				t.Fatal(err)
			}
			old := mustQuery(ctx, t, page, "#one")
			if _, err := page.Goto(ctx, target); err != nil {
				t.Fatal(err)
			}
			mustQuery(ctx, t, page, "#one")
			if err := old.SetFiles(ctx, paths...); !errors.Is(err, ErrStaleReference) {
				t.Errorf("SetFiles() = %v, want ErrStaleReference", err)
			}
			count, err := page.Evaluate(ctx, `changes.length + document.querySelector("#one").files.length`)
			if err != nil || count != float64(0) {
				t.Errorf("new page was touched: %v, %v", count, err)
			}
		})
	}

	t.Run("navigated frame", func(t *testing.T) {
		if _, err := page.Goto(ctx, url); err != nil {
			t.Fatal(err)
		}
		old := elementFor(ctx, t, page, `document.querySelector("iframe").contentDocument.querySelector("input")`)
		if _, err := page.Evaluate(ctx, `new Promise(done => {
			const frame = document.querySelector("iframe");
			frame.onload = () => done(true);
			frame.srcdoc = "<input type=file>";
		})`); err != nil {
			t.Fatal(err)
		}
		if err := old.SetFiles(ctx, paths...); !errors.Is(err, ErrStaleReference) {
			t.Errorf("SetFiles() = %v, want ErrStaleReference", err)
		}
	})
}

func TestWaitForFileChooserWithLocalChrome(t *testing.T) {
	ctx, page, _ := localFilesPage(t)
	paths := writeFiles(t, "a.txt", "b.txt")

	click := func(expression string) func() error {
		element := elementFor(ctx, t, page, expression)
		return func() error { return element.Click(ctx) }
	}
	for name, test := range map[string]struct {
		button string
		paths  []string
		want   string
	}{
		"hidden field":       {`document.querySelector("#open")`, paths[:1], "a.txt=a.txt"},
		"several files":      {`document.querySelector("#openMany")`, paths, "a.txt=a.txt,b.txt=b.txt"},
		"field not in page":  {`document.querySelector("#detached")`, paths[:1], "a.txt=a.txt"},
		"closed shadow root": {`window.closedInput.nextElementSibling`, paths[:1], "a.txt=a.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			// Twice: the first wait must leave the page able to open another.
			for range 2 {
				field, err := page.WaitForFileChooser(ctx, click(test.button))
				if err != nil {
					t.Fatalf("WaitForFileChooser() = %v", err)
				}
				if err := field.SetFiles(ctx, test.paths...); err != nil {
					t.Fatalf("SetFiles() = %v", err)
				}
				assertFiles(ctx, t, field, test.want)
				if err := field.Release(ctx); err != nil {
					t.Fatal(err)
				}
			}
		})
	}

	t.Run("frame", func(t *testing.T) {
		field, err := page.WaitForFileChooser(ctx, click(`document.querySelector("iframe").contentDocument.querySelector("button")`))
		if err != nil {
			t.Fatalf("WaitForFileChooser() = %v", err)
		}
		if err := field.SetFiles(ctx, paths[0]); err != nil {
			t.Fatalf("SetFiles() = %v", err)
		}
		assertFiles(ctx, t, field, "a.txt=a.txt")
	})

	t.Run("no chooser", func(t *testing.T) {
		short, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		_, err := page.WaitForFileChooser(short, click(`document.querySelector("#nothing")`))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("WaitForFileChooser() = %v, want a deadline error", err)
		}
		// Interception is off again, so a later wait still works.
		if _, err := page.WaitForFileChooser(ctx, click(`document.querySelector("#open")`)); err != nil {
			t.Fatalf("WaitForFileChooser() after a timeout = %v", err)
		}
	})

	t.Run("concurrent waits", func(t *testing.T) {
		var wg sync.WaitGroup
		for button, id := range map[string]string{"#open": "hidden", "#openMany": "many"} {
			open := click(`document.querySelector("` + button + `")`)
			wg.Add(1)
			go func() {
				defer wg.Done()
				field, err := page.WaitForFileChooser(ctx, open)
				if err != nil {
					t.Errorf("WaitForFileChooser(%s) = %v", button, err)
					return
				}
				if got, _, err := field.Attribute(ctx, "id"); err != nil || got != id {
					t.Errorf("WaitForFileChooser(%s) field = %q, %v, want %q", button, got, err, id)
				}
			}()
		}
		wg.Wait()
	})

	t.Run("navigation", func(t *testing.T) {
		open := click(`document.querySelector("#open")`)
		_, err := page.WaitForFileChooser(ctx, func() error {
			if err := open(); err != nil {
				return err
			}
			_, err := page.Goto(ctx, "data:text/html,<input type=file>")
			return err
		})
		if !errors.Is(err, ErrStaleReference) {
			t.Fatalf("WaitForFileChooser() = %v, want ErrStaleReference", err)
		}
	})
}
