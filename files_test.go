package navigo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	cdpdom "github.com/albertocavalcante/navigo/cdp/proto/dom"
	cdppage "github.com/albertocavalcante/navigo/cdp/proto/page"
	cdpruntime "github.com/albertocavalcante/navigo/cdp/proto/runtime"
)

func TestAbsoluteFilesRefusesUnreadableFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "locked")
	if err := os.WriteFile(path, nil, 0o000); err != nil {
		t.Fatal(err)
	}
	if file, err := os.Open(path); err == nil {
		_ = file.Close()
		t.Skip("file permissions are not enforced here")
	}

	if _, err := absoluteFiles([]string{path}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("absoluteFiles() = %v, want fs.ErrPermission", err)
	}
}

// Interception suppresses the native dialog, so every way out of a wait must
// turn it off again.
func TestWaitForFileChooserStopsIntercepting(t *testing.T) {
	t.Parallel()

	errOpen := errors.New("open failed")
	for name, test := range map[string]struct {
		open func(cancel context.CancelFunc) error
		want error
	}{
		"open fails":    {func(context.CancelFunc) error { return errOpen }, errOpen},
		"context ended": {func(cancel context.CancelFunc) error { cancel(); return nil }, context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			page, transport := newWaitTestPage(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			done := make(chan error, 1)
			go func() {
				_, err := page.WaitForFileChooser(ctx, func() error { return test.open(cancel) })
				done <- err
			}()

			serveScript(t, transport, []scriptedReply{
				{method: cdppage.CommandGetFrameTree, result: `{"frameTree":{"frame":{"id":"frame-1","loaderId":"l1"}}}`},
				{method: cdppage.CommandSetInterceptFileChooserDialog, result: `{}`},
				{method: cdppage.CommandSetInterceptFileChooserDialog, result: `{}`},
			})
			if err := <-done; !errors.Is(err, test.want) {
				t.Fatalf("WaitForFileChooser() = %v, want %v", err, test.want)
			}
		})
	}
}

// ".." after a symlinked directory leaves the link's target, not the directory
// that holds the link, so the path must not be cleaned as text.
func TestAbsoluteFilesResolvesDotDotAsTheSystemDoes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows resolves .. before it follows links")
	}

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "target", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "target", "x.txt")
	for path, content := range map[string]string{want: "meant", filepath.Join(root, "x.txt"): "other"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "target", "sub"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)

	// Not filepath.Join, which would clean the path.
	for _, path := range []string{root + "/link/../x.txt", "link/../x.txt"} {
		files, err := absoluteFiles([]string{path})
		if err != nil || len(files) != 1 || files[0] != want {
			t.Errorf("absoluteFiles(%q) = %v, %v, want %q", path, files, err, want)
		}
	}
}

// A navigation between the chooser event and the field being resolved must
// refuse the field.
func TestWaitForFileChooserRefusesFieldOfNewDocument(t *testing.T) {
	t.Parallel()

	const (
		before       = `{"frameTree":{"frame":{"id":"frame-1","loaderId":"l1"},"childFrames":[{"frame":{"id":"child","loaderId":"c1"}}]}}`
		mainReloaded = `{"frameTree":{"frame":{"id":"frame-1","loaderId":"l2"},"childFrames":[{"frame":{"id":"new","loaderId":"n1"}}]}}`
		childChanged = `{"frameTree":{"frame":{"id":"frame-1","loaderId":"l1"},"childFrames":[{"frame":{"id":"child","loaderId":"c2"}}]}}`
		childGone    = `{"frameTree":{"frame":{"id":"frame-1","loaderId":"l1"}}}`
	)
	for name, test := range map[string]struct {
		frame string // the chooser's
		after string
	}{
		// The chooser's frame is new, so only the page's loader ID tells.
		"page loaded a new document":  {"new", mainReloaded},
		"frame loaded a new document": {"child", childChanged},
		"frame is gone":               {"child", childGone},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			page, transport := newWaitTestPage(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			done := make(chan error, 1)
			go func() {
				_, err := page.WaitForFileChooser(ctx, func() error {
					transport.reads <- fmt.Appendf(nil, `{"method":%q,"params":{"frameId":%q,"mode":"selectSingle","backendNodeId":5}}`,
						cdppage.EventFileChooserOpened, test.frame)
					return nil
				})
				done <- err
			}()

			serveScript(t, transport, []scriptedReply{
				{method: cdppage.CommandGetFrameTree, result: before},
				{method: cdppage.CommandSetInterceptFileChooserDialog, result: `{}`},
				{method: cdpdom.CommandResolveNode, result: `{"object":{"type":"object","subtype":"node","objectId":"field"}}`},
				{method: cdppage.CommandGetFrameTree, result: test.after},
				{method: cdpruntime.CommandReleaseObject, result: `{}`},
				{method: cdppage.CommandSetInterceptFileChooserDialog, result: `{}`},
			})
			if err := <-done; !errors.Is(err, ErrStaleReference) {
				t.Fatalf("WaitForFileChooser() = %v, want ErrStaleReference", err)
			}
		})
	}
}
