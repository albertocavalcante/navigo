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

			var received uint64
			deadline := time.Now().Add(time.Second)
			for received+dropped() != burst {
				if receive() {
					received++
				}
				if time.Now().After(deadline) {
					t.Fatalf("received %d, dropped %d, want %d in total", received, dropped(), burst)
				}
			}
			if dropped() == 0 {
				t.Error("an unread burst dropped nothing; the test proves nothing")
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
