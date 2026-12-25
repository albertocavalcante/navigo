package cdp

import (
	"strconv"
	"testing"
	"time"
)

func receive(t *testing.T, events <-chan Event) (Event, bool) {
	t.Helper()

	select {
	case event, open := <-events:
		return event, open
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the subscription")
		return Event{}, false
	}
}

func TestSubscribeLosslessKeepsEveryEventInOrder(t *testing.T) {
	t.Parallel()

	s := &Session{}
	events, cancel := s.SubscribeLossless()
	defer cancel()

	for i := range 500 {
		s.publish(Event{Method: strconv.Itoa(i)})
	}
	s.closeSubscribers()

	for i := range 500 {
		if event, open := receive(t, events); !open || event.Method != strconv.Itoa(i) {
			t.Fatalf("event %d = %q, open %t", i, event.Method, open)
		}
	}
	if event, open := receive(t, events); open {
		t.Fatalf("received %q after the session ended, want a closed channel", event.Method)
	}
}

func TestSubscribeLosslessCancelClosesAnUnreadChannel(t *testing.T) {
	t.Parallel()

	for _, sessionEnded := range []bool{false, true} {
		s := &Session{}
		events, cancel := s.SubscribeLossless()
		for range 10 {
			s.publish(Event{Method: "queued"})
		}
		if sessionEnded {
			s.closeSubscribers()
		}
		cancel()
		cancel()
		s.publish(Event{Method: "after cancel"})

		// An event already being handed over may still arrive.
		for open := true; open; {
			var event Event
			if event, open = receive(t, events); open && event.Method != "queued" {
				t.Fatalf("received %q after cancel", event.Method)
			}
		}
	}
}

func TestSubscribeLosslessOnEndedSessionIsClosed(t *testing.T) {
	t.Parallel()

	s := &Session{}
	s.closeSubscribers()
	events, cancel := s.SubscribeLossless()
	defer cancel()

	if _, open := receive(t, events); open {
		t.Fatal("channel is open, want closed")
	}
}

func TestSubscribeDrainedCancelKeepsTheQueue(t *testing.T) {
	t.Parallel()

	session := NewConn(newFakeTransport()).Session("s")
	events, cancel := session.SubscribeDrained()
	for range 100 {
		session.publish(Event{Method: "Test.event"})
	}
	cancel()
	session.publish(Event{Method: "Test.late"})

	count := 0
	deadline := time.After(3 * time.Second)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				if count != 100 {
					t.Fatalf("received %d events, want 100", count)
				}
				return
			}
			if event.Method != "Test.event" {
				t.Fatalf("received %s after cancel", event.Method)
			}
			count++
		case <-deadline:
			t.Fatalf("channel still open after %d events", count)
		}
	}
}
