package navigo

import (
	"context"
	"fmt"
	"testing"
	"time"

	cdplog "github.com/albertocavalcante/navigo/cdp/proto/log"
)

// Every event of a burst is either delivered or counted as dropped.
func TestDiagnosticObserversAccountForEveryEvent(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tests := []struct {
		name    string
		script  []scriptedReply
		event   string
		observe func(*testing.T, *Page) (receive func() bool, dropped func() uint64)
	}{
		{
			"log",
			[]scriptedReply{{method: cdplog.CommandEnable, result: `{}`}},
			`{"method":"Log.entryAdded","params":{"entry":{"source":"javascript","level":"error","text":"boom","timestamp":1}}}`,
			func(t *testing.T, page *Page) (func() bool, func() uint64) {
				o, err := page.ObserveLog(ctx)
				if err != nil {
					t.Errorf("ObserveLog() error = %v", err)
					return nil, nil
				}
				return receiver(o.Events()), o.Dropped
			},
		},
		{
			"console", nil,
			`{"method":"Runtime.consoleAPICalled","params":{"type":"log","args":[],"executionContextId":7,"timestamp":1}}`,
			func(t *testing.T, page *Page) (func() bool, func() uint64) {
				o, err := page.ObserveConsole(ctx)
				if err != nil {
					t.Errorf("ObserveConsole() error = %v", err)
					return nil, nil
				}
				return receiver(o.Events()), o.Dropped
			},
		},
		{
			"exceptions", nil,
			`{"method":"Runtime.exceptionThrown","params":{"timestamp":1,"exceptionDetails":{"exceptionId":9,"text":"Uncaught","lineNumber":1,"columnNumber":1}}}`,
			func(t *testing.T, page *Page) (func() bool, func() uint64) {
				o, err := page.ObserveExceptions(ctx)
				if err != nil {
					t.Errorf("ObserveExceptions() error = %v", err)
					return nil, nil
				}
				return receiver(o.Events()), o.Dropped
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			page, transport := newWaitTestPage(t)
			var (
				receive func() bool
				dropped func() uint64
			)
			observed := make(chan struct{})
			go func() {
				defer close(observed)
				receive, dropped = tt.observe(t, page)
			}()
			serveScript(t, transport, tt.script)
			<-observed
			if receive == nil {
				t.FailNow()
			}

			for range burst {
				transport.reads <- fmt.Append(nil, tt.event)
			}
			awaitPublished(t, page, transport, func(sent []byte) { t.Fatalf("unexpected request %s", sent) })

			// Read only once the burst is decoded: the default output queue
			// holds 32 events and the rest are dropped.
			const queued = 32
			deadline := time.Now().Add(time.Second)
			for dropped() < burst-queued {
				if time.Now().After(deadline) {
					t.Fatalf("dropped %d, want %d", dropped(), burst-queued)
				}
				time.Sleep(time.Millisecond)
			}
			received := 0
			for receive() {
				received++
			}
			if received != queued || dropped() != burst-queued {
				t.Fatalf("received %d, dropped %d, want %d and %d", received, dropped(), queued, burst-queued)
			}
		})
	}
}

// receiver reports whether an event could be taken from events.
func receiver[E any](events <-chan E) func() bool {
	return func() bool {
		select {
		case <-events:
			return true
		case <-time.After(time.Millisecond):
			return false
		}
	}
}

// Events the session had received before Close must still reach the reader.
func TestDiagnosticObserverCloseKeepsReceivedEvents(t *testing.T) {
	t.Parallel()

	const events = 2000
	ctx := context.Background()
	tests := []struct {
		name            string
		enable, disable string
		event           string
		observe         func(*testing.T, *Page) (closeObserver func(), drain func() int)
	}{
		{
			"log", cdplog.CommandEnable, cdplog.CommandDisable,
			`{"method":"Log.entryAdded","params":{"entry":{"source":"javascript","level":"error","text":"boom","timestamp":1}}}`,
			func(t *testing.T, page *Page) (func(), func() int) {
				o, err := page.ObserveLog(ctx, WithLogObserverBuffer(events))
				if err != nil {
					t.Errorf("ObserveLog() error = %v", err)
					return nil, nil
				}
				return o.Close, drainer(o.Events())
			},
		},
		{
			"console", "", "",
			`{"method":"Runtime.consoleAPICalled","params":{"type":"log","args":[],"executionContextId":7,"timestamp":1}}`,
			func(t *testing.T, page *Page) (func(), func() int) {
				o, err := page.ObserveConsole(ctx, WithConsoleObserverBuffer(events))
				if err != nil {
					t.Errorf("ObserveConsole() error = %v", err)
					return nil, nil
				}
				return o.Close, drainer(o.Events())
			},
		},
		{
			"exceptions", "", "",
			`{"method":"Runtime.exceptionThrown","params":{"timestamp":1,"exceptionDetails":{"exceptionId":9,"text":"Uncaught","lineNumber":1,"columnNumber":1}}}`,
			func(t *testing.T, page *Page) (func(), func() int) {
				o, err := page.ObserveExceptions(ctx, WithExceptionObserverBuffer(events))
				if err != nil {
					t.Errorf("ObserveExceptions() error = %v", err)
					return nil, nil
				}
				return o.Close, drainer(o.Events())
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			page, transport := newWaitTestPage(t)
			var (
				closeObserver func()
				drain         func() int
			)
			observed := make(chan struct{})
			go func() {
				defer close(observed)
				closeObserver, drain = tt.observe(t, page)
			}()
			if tt.enable != "" {
				replyOK(transport, awaitSent(t, transport, tt.enable))
			}
			<-observed
			if closeObserver == nil {
				t.FailNow()
			}

			for range events {
				transport.reads <- []byte(tt.event)
			}
			awaitPublished(t, page, transport, func(sent []byte) { t.Fatalf("unexpected request %s", sent) })

			closed := make(chan struct{})
			go func() {
				defer close(closed)
				closeObserver()
			}()
			if tt.disable != "" {
				replyOK(transport, awaitSent(t, transport, tt.disable))
			}
			<-closed

			if got := drain(); got != events {
				t.Fatalf("received %d of %d events", got, events)
			}
		})
	}
}

// drainer counts the events left until the channel closes.
func drainer[E any](events <-chan E) func() int {
	return func() int {
		count := 0
		for {
			select {
			case _, ok := <-events:
				if !ok {
					return count
				}
				count++
			case <-time.After(time.Second):
				return count
			}
		}
	}
}
