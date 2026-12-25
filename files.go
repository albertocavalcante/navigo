package navigo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	cdpdom "github.com/albertocavalcante/navigo/cdp/proto/dom"
	cdppage "github.com/albertocavalcante/navigo/cdp/proto/page"
)

// SetFiles selects files in an <input type="file">, replacing its selection,
// and fires the input and change events. The field may be hidden or outside the
// document, as the fields behind upload buttons often are.
//
// Relative paths are resolved against the working directory of this process.
// The browser reads the files itself, so it must see the same file system.
// Each path must be a regular file, and a field without the multiple attribute
// takes only one. Directory fields (webkitdirectory) are not supported.
func (e *Element) SetFiles(ctx context.Context, paths ...string) error {
	files, err := absoluteFiles(paths)
	if err != nil {
		return fmt.Errorf("set element files: %w", err)
	}

	value, err := e.handle.CallFunction(ctx, `function(count) {
		if (this.localName !== "input" || this.type !== "file") {
			return "element is not a file field";
		}
		// The document of an iframe that has navigated away has no window.
		if (!this.ownerDocument.defaultView) {
			return "stale";
		}
		if (this.matches(":disabled")) {
			return "file field is disabled";
		}
		if (this.webkitdirectory) {
			return "file field takes a directory, which is not supported";
		}
		if (count > 1 && !this.multiple) {
			return "file field takes only one file";
		}
		return "";
	}`, len(files))
	if err != nil {
		return fmt.Errorf("set element files: %w", err)
	}
	switch value {
	case "":
	case "stale":
		return fmt.Errorf("set element files: element's frame has navigated: %w", ErrStaleReference)
	default:
		return fmt.Errorf("set element files: %v", value)
	}

	objectID, err := e.objectID()
	if err != nil {
		return fmt.Errorf("set element files: %w", err)
	}

	if err := cdpdom.SetFileInputFiles(files).WithObjectID(objectID).Do(ctx, e.page.session); err != nil {
		return fmt.Errorf("set element files: %w", err)
	}

	return nil
}

// absoluteFiles makes the paths absolute and checks that each is a readable
// file. The browser checks neither: it selects a relative or missing path, and
// the page then fails to read it.
func absoluteFiles(paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, errors.New("no files given")
	}

	files := make([]string, len(paths))
	for i, path := range paths {
		if path == "" {
			return nil, errors.New("empty path")
		}
		// The path as given: the system's reading of it is the one to keep.
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%q is not a regular file", path)
		}
		absolute, err := absolutePath(path)
		if err != nil {
			return nil, err
		}
		// Only after the check above: opening a named pipe would block.
		file, err := os.Open(absolute)
		if err != nil {
			return nil, err
		}
		if err := file.Close(); err != nil {
			return nil, err
		}
		files[i] = absolute
	}

	return files, nil
}

// absolutePath is filepath.Abs, but it names the file the system would open.
// Abs cleans the path as text, so it takes "link/.." for the directory holding
// link, where the system goes to the parent of the link's target. The name of
// the file is kept, even if it is a link itself.
func absolutePath(path string) (string, error) {
	// Windows itself resolves ".." as text.
	if runtime.GOOS == "windows" {
		return filepath.Abs(path)
	}

	dir, name := filepath.Split(path)
	if !filepath.IsAbs(dir) {
		working, err := os.Getwd()
		if err != nil {
			return "", err
		}
		// Not filepath.Join, which would clean dir.
		dir = working + string(filepath.Separator) + dir
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}

	return filepath.Join(resolved, name), nil
}

// WaitForFileChooser calls open, which must do what makes the page open a file
// dialog, such as clicking an upload button, and returns the file field the
// dialog was for. No native dialog is shown. Use [Element.SetFiles] on the
// result, and release it.
//
//	field, err := page.WaitForFileChooser(ctx, func() error { return button.Click(ctx) })
//
// It waits until ctx ends, so give ctx a deadline. Calls on one page take turns,
// and open must not call it again. If the document that was current when the
// wait started is replaced, the error matches [ErrStaleReference]. Dialogs of
// cross-origin iframes that run in another process, and of the File System
// Access API, are not reported.
//
// Do not navigate the page during a wait if you can avoid it. In headless
// Chrome, many waits that raced a navigation have left the browser no longer
// answering, new tabs included. It also happened with the dialog handled by
// raw protocol calls instead of this method; see
// https://github.com/albertocavalcante/navigo/issues/83.
func (p *Page) WaitForFileChooser(ctx context.Context, open func() error) (field *Element, err error) {
	if open == nil {
		return nil, errors.New("wait for file chooser: nil open function")
	}

	unlock, err := p.lockFileChooser(ctx)
	if err != nil {
		return nil, fmt.Errorf("wait for file chooser: %w", err)
	}
	defer unlock()

	before, err := p.GetFrameTree(ctx)
	if err != nil {
		return nil, fmt.Errorf("wait for file chooser: %w", err)
	}

	// Deferred first: an enable that fails may still have reached the browser.
	defer func() {
		stopCtx, cancel := teardownContext(ctx)
		defer cancel()

		stopErr := cdppage.SetInterceptFileChooserDialog(false).Do(stopCtx, p.session)
		if stopErr == nil {
			return
		}
		if field != nil {
			releaseElements(ctx, []*Element{field})
			field = nil
		}
		err = errors.Join(err, fmt.Errorf("wait for file chooser: stop intercepting: %w", stopErr))
	}()
	if err := cdppage.SetInterceptFileChooserDialog(true).Do(ctx, p.session); err != nil {
		return nil, fmt.Errorf("wait for file chooser: %w", err)
	}

	events, cancel := p.session.SubscribeLossless()
	defer cancel()

	if err := open(); err != nil {
		return nil, fmt.Errorf("wait for file chooser: open: %w", err)
	}

	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for file chooser: %w", context.Cause(ctx))
		case event, ok := <-events:
			if !ok {
				return nil, errors.New("wait for file chooser: session closed")
			}
			if event.Method != cdppage.EventFileChooserOpened {
				continue
			}
			opened, err := cdppage.DecodeFileChooserOpened(event.Params)
			if err != nil {
				return nil, fmt.Errorf("wait for file chooser: %w", err)
			}
			field, err = p.fileField(ctx, *opened, before)
			if err != nil {
				return nil, fmt.Errorf("wait for file chooser: %w", err)
			}

			return field, nil
		}
	}
}

func (p *Page) lockFileChooser(ctx context.Context) (func(), error) {
	p.mu.Lock()
	if p.fileChooser == nil {
		p.fileChooser = make(chan struct{}, 1)
	}
	lock := p.fileChooser
	p.mu.Unlock()

	select {
	case lock <- struct{}{}:
		return func() { <-lock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// fileField returns the element of an opened chooser. Its backend node ID is
// only good in the document it came from, and another renderer process may give
// the same ID to another node, so it is refused if the page or the chooser's
// frame has loaded a new document since before.
func (p *Page) fileField(ctx context.Context, opened cdppage.FileChooserOpened, before *cdppage.FrameTree) (*Element, error) {
	if opened.BackendNodeID == 0 {
		return nil, errors.New("file chooser has no file field")
	}

	// Without an execution context, the node resolves in its own frame's.
	backendNodeID := cdpdom.BackendNodeID(opened.BackendNodeID)
	resolved, err := cdpdom.ResolveNode().WithBackendNodeID(backendNodeID).Do(ctx, p.session)
	if err != nil {
		return nil, fmt.Errorf("resolve file field: %w", err)
	}
	handle, err := newHandle(p, runtimeObjectFromDOM(resolved.Object), "resolve file field")
	if err != nil {
		return nil, err
	}
	field := &Element{page: p, handle: handle, backendNodeID: backendNodeID}

	after, err := p.GetFrameTree(ctx)
	if err == nil && (before.Frame.LoaderID != after.Frame.LoaderID || frameReloaded(before, after, opened.FrameID)) {
		err = fmt.Errorf("the page loaded a new document: %w", ErrStaleReference)
	}
	if err != nil {
		releaseElements(ctx, []*Element{field})
		return nil, err
	}

	return field, nil
}

// frameReloaded reports whether a frame that was in before has another document
// in after, or is gone. A frame added since then has not been reloaded.
func frameReloaded(before, after *cdppage.FrameTree, id cdppage.FrameID) bool {
	old := findFrame(before, id)
	if old == nil {
		return false
	}
	current := findFrame(after, id)

	return current == nil || current.LoaderID != old.LoaderID
}

func findFrame(tree *cdppage.FrameTree, id cdppage.FrameID) *cdppage.Frame {
	if tree.Frame.ID == id {
		return &tree.Frame
	}
	for i := range tree.ChildFrames {
		if frame := findFrame(&tree.ChildFrames[i], id); frame != nil {
			return frame
		}
	}

	return nil
}
