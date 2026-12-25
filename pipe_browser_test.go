//go:build !windows

package navigo

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/albertocavalcante/navigo/launcher"
)

func TestPipeWithLocalChrome(t *testing.T) {
	if os.Getenv("NAVIGO_TEST_CHROME") != "1" {
		t.Skip("set NAVIGO_TEST_CHROME=1 to run against a local Chrome")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	process, err := launcher.Local{}.Launch(ctx, launcher.Options{Headless: true, Pipe: true})
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	defer func() { _ = process.Close() }()

	browser, err := ConnectTransport(ctx, process.Transport())
	if err != nil {
		t.Fatalf("ConnectTransport() error = %v", err)
	}
	defer func() { _ = browser.Close() }()
	t.Logf("connected to %s", browser.Version().Browser)

	page, err := browser.NewPage(ctx)
	if err != nil {
		t.Fatalf("NewPage() error = %v", err)
	}
	if _, gotoErr := page.Goto(ctx, "data:text/html,<h1>over a pipe</h1>"); gotoErr != nil {
		t.Fatalf("Goto() error = %v", gotoErr)
	}

	// Far above the pipe's capacity and the read buffer, in both directions.
	const size = 16 << 20
	got, err := page.Evaluate(ctx, `"`+strings.Repeat("a", size)+`"`)
	if err != nil {
		t.Fatalf("Evaluate() error = %v", err)
	}
	if text, ok := got.(string); !ok || len(text) != size {
		t.Fatalf("Evaluate() = %T of %d bytes, want %d", got, len(text), size)
	}
	image, err := page.Screenshot(ctx)
	if err != nil || !bytes.HasPrefix(image, []byte("\x89PNG")) {
		t.Fatalf("Screenshot() = (%d bytes, %v), want a PNG", len(image), err)
	}

	if err := browser.Close(); err != nil {
		t.Errorf("Browser.Close() error = %v", err)
	}
	// Closing the pipe is enough to end the browser.
	exited := make(chan error, 1)
	go func() { exited <- process.Wait() }()
	select {
	case err := <-exited:
		if err != nil {
			t.Errorf("Wait() error = %v, want a clean exit", err)
		}
	case <-time.After(15 * time.Second):
		t.Error("the browser outlived Browser.Close()")
	}
}

func TestGuardRefusesPipeWithLocalChrome(t *testing.T) {
	if os.Getenv("NAVIGO_TEST_CHROME") != "1" {
		t.Skip("set NAVIGO_TEST_CHROME=1 to run against a local Chrome")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	process, err := launcher.Local{}.Launch(ctx, launcher.Options{Headless: true, Pipe: true})
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	defer func() { _ = process.Close() }()
	browser, err := ConnectTransport(ctx, process.Transport())
	if err != nil {
		t.Fatalf("ConnectTransport() error = %v", err)
	}
	defer func() { _ = browser.Close() }()

	err = browser.Guard(ctx, func(context.Context, GuardedRequest) bool { return true }, nil)
	if !errors.Is(err, ErrGuardLost) || !strings.Contains(err.Error(), "one connection") {
		t.Errorf("Guard() error = %v, want ErrGuardLost naming the connection", err)
	}
	expectExit(t, process)
}
