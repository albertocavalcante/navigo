package cdp

import (
	"sync"
	"testing"
)

func TestTrackedSubscriptionBackpressure(t *testing.T) {
	s := &Session{}
	slow := s.SubscribeTracked(1)
	healthy := s.SubscribeTracked(1)
	s.publish(Event{Method: "one"})
	<-healthy.Events
	s.publish(Event{Method: "two"})
	if delivered, dropped := slow.Counts(); delivered != 1 || dropped != 1 {
		t.Fatalf("slow: %d delivered, %d dropped", delivered, dropped)
	}
	if delivered, dropped := healthy.Counts(); delivered != 2 || dropped != 0 {
		t.Fatalf("healthy: %d delivered, %d dropped", delivered, dropped)
	}
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); slow.Cancel() }()
	}
	wg.Wait()
	s.closeSubscribers()
	healthy.Cancel()
}
