package navigo

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	cdppage "github.com/albertocavalcante/navigo/cdp/proto/page"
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
