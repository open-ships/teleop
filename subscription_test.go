package teleop

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

func TestSubscriptionWaitersShareWakeup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newEventSubscription(nil, DeliveryLossless, 8)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		canceled := make(chan error, 1)
		go func() { _, err := s.Next(ctx); canceled <- err }()
		results := make(chan error, 8)
		for range cap(results) {
			go func() { _, err := s.Next(t.Context()); results <- err }()
		}
		synctest.Wait()
		cancel()
		synctest.Wait()
		if err := <-canceled; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		for range 3 {
			s.enqueue(ButtonEvent{})
		}
		synctest.Wait()
		if len(results) != 3 {
			t.Fatalf("got %d wakeups, want three deliveries", len(results))
		}
		for range 3 {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
		s.terminate(ErrClosed)
		for range 5 {
			if err := <-results; !errors.Is(err, ErrClosed) {
				t.Fatal(err)
			}
		}
		if st := s.Stats(); st.Delivered != 3 || st.Dropped != 0 || !st.Closed {
			t.Fatal(st)
		}
	})
}
