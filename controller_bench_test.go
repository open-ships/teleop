package teleop_test

import (
	"context"
	"testing"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/action"
	"github.com/open-ships/teleop/gesture"
	"github.com/open-ships/teleop/internal/testutil"
	"github.com/open-ships/teleop/testkit"
)

type discardCanonicalSink struct{}

func (discardCanonicalSink) Record(context.Context, teleop.Event) error                   { return nil }
func (discardCanonicalSink) RecordCanonical(context.Context, teleop.CanonicalEvent) error { return nil }

// BenchmarkControllerPipeline includes a fake source, event publication and a
// draining subscription. The synchronous sink discards its canonical bytes.
func BenchmarkControllerPipeline(b *testing.B) {
	for _, variant := range []string{"subscription", "gesture-and-action", "synchronous-canonical"} {
		b.Run(variant, func(b *testing.B) {
			opts := []teleop.OpenOption{teleop.WithDeferredStart()}
			count := 2
			switch variant {
			case "gesture-and-action":
				binds := []action.Binding{action.OnTrigger("left-trigger", teleop.LeftTrigger)}
				for _, ctrl := range teleop.StandardButtonIDs() {
					binds = append(binds, action.OnButton("press", ctrl, teleop.PhasePressed))
				}
				opts = append(opts, teleop.WithProcessor(gesture.New(gesture.Config{})), teleop.WithProcessor(action.New(binds...)))
				count = 3
			case "synchronous-canonical":
				opts = append(opts, teleop.WithAuditSink(discardCanonicalSink{}), teleop.WithSynchronousAudit())
			}
			src := testkit.NewFakeSource(teleop.Descriptor{}, 4)
			c, err := teleop.NewController(src, opts...)
			if err != nil {
				b.Fatal(err)
			}
			defer testutil.Close(b, c)
			sub, err := c.Subscribe(teleop.SubscriptionOptions{Buffer: 64})
			if err != nil {
				b.Fatal(err)
			}
			defer testutil.Close(b, sub)
			ctx := b.Context()
			for range 2 {
				if _, err := sub.Next(ctx); err != nil {
					b.Fatal(err)
				}
			}
			n := 0
			b.ReportAllocs()
			for b.Loop() {
				n++
				// Keep trigger below the default gesture threshold. Each input generates
				// one observation, one trigger edge and optionally one mapped action.
				if err := src.Push(ctx, teleop.State{LeftTrigger: float32(1+n%2) / 10}); err != nil {
					b.Fatal(err)
				}
				for range count {
					if _, err := sub.Next(ctx); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
