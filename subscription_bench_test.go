package teleop

import (
	"context"
	"testing"
)

func BenchmarkSubscriptionReadyQueue(b *testing.B) {
	s := newEventSubscription(nil, DeliveryLossless, 8)
	var e Event = ButtonEvent{Button: ButtonFaceEast}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		s.enqueue(e)
		if _, err := s.Next(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
