package teleop_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/audit"
	"github.com/open-ships/teleop/internal/testutil"
	"github.com/open-ships/teleop/testkit"
)

type deliverySink struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	mu      sync.Mutex
	events  []teleop.Event
}

func (s *deliverySink) Record(ctx context.Context, e teleop.Event) error {
	if s.entered != nil {
		s.once.Do(func() {
			close(s.entered)
			select {
			case <-s.release:
			case <-ctx.Done():
			}
		})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e)
	return nil
}

func (s *deliverySink) seen() []teleop.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]teleop.Event(nil), s.events...)
}

func nextEventOfKind(t *testing.T, sub teleop.Subscription, kind teleop.EventKind) teleop.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for {
		e, err := sub.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if e.Kind() == kind {
			return e
		}
	}
}

// A slow but successful callback holds one event. The next two fit exactly.
// Close publishes terminal events while the sink queue is full.
func TestCloseReportsMissingTerminalEvidence(t *testing.T) {
	src := testkit.NewFakeSource(teleop.Descriptor{}, 1)
	sink := &deliverySink{entered: make(chan struct{}), release: make(chan struct{})}
	c, err := teleop.NewController(src, teleop.WithDeferredStart(), teleop.WithAuditSink(sink), teleop.WithPipelineBuffers(16, 2))
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	unblock := func() { once.Do(func() { close(sink.release) }) }
	defer func() { unblock(); _ = c.Close() }()
	sub, err := c.Subscribe(teleop.SubscriptionOptions{Buffer: 16})
	if err != nil {
		t.Fatal(err)
	}
	nextEventOfKind(t, sub, teleop.EventCapabilities)
	select {
	case <-sink.entered:
	case <-time.After(time.Second):
		t.Fatal("sink did not enter")
	}
	if err := c.RecordCommand(t.Context(), teleop.Command{Name: "marker"}); err != nil {
		t.Fatal(err)
	}
	nextEventOfKind(t, sub, teleop.EventCommand)
	done := make(chan error, 1)
	go func() { done <- c.Close() }()
	// The terminal connection reaches this subscriber before the sink is released.
	neutral := nextEventOfKind(t, sub, teleop.EventObservation).(teleop.ObservationEvent)
	ev := nextEventOfKind(t, sub, teleop.EventConnection).(teleop.ConnectionEvent)
	if ev.State != teleop.Disconnected {
		t.Fatal(ev.State)
	}
	unblock()
	closeErr := <-done
	var kinds []teleop.EventKind
	for _, e := range sink.seen() {
		kinds = append(kinds, e.Kind())
		if e.Header().ID == neutral.Meta.ID || e.Header().ID == ev.Meta.ID {
			t.Fatal("blocked sink unexpectedly admitted a terminal record")
		}
	}
	if !errors.Is(closeErr, teleop.ErrPipelineOverflow) || !strings.Contains(closeErr.Error(), "sink 0") || !strings.Contains(closeErr.Error(), neutral.Meta.ID.String()) {
		t.Fatalf("disconnect omitted by sink, Close=%v, Err=%v, sink kinds=%v", closeErr, c.Err(), kinds)
	}
}

func TestInitialReplayReportsSubscriptionLoss(t *testing.T) {
	for _, p := range []teleop.DeliveryPolicy{teleop.DeliveryLatest, teleop.DeliveryLossless} {
		t.Run(map[teleop.DeliveryPolicy]string{teleop.DeliveryLatest: "latest", teleop.DeliveryLossless: "lossless"}[p], func(t *testing.T) {
			src := testkit.NewFakeSource(teleop.Descriptor{}, 1)
			sink := &deliverySink{}
			c, err := teleop.NewController(src, teleop.WithDeferredStart(), teleop.WithAuditSink(sink), teleop.WithSynchronousAudit())
			if err != nil {
				t.Fatal(err)
			}
			defer testutil.Close(t, c)
			watch, err := c.Subscribe(teleop.SubscriptionOptions{Buffer: 32})
			if err != nil {
				t.Fatal(err)
			}
			if err := src.Push(t.Context(), teleop.State{}); err != nil {
				t.Fatal(err)
			}
			nextEventOfKind(t, watch, teleop.EventObservation)
			late, err := c.Subscribe(teleop.SubscriptionOptions{Buffer: 1, Delivery: p})
			if err != nil {
				t.Fatal(err)
			}
			stats := late.Stats()
			_ = late.Close()
			if _, err := c.RecordCommandSync(t.Context(), teleop.Command{Name: "barrier"}); err != nil {
				t.Fatal(err)
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			var reported uint64
			for _, e := range sink.seen() {
				if g, ok := e.(teleop.GapEvent); ok && g.Source == "subscription" {
					reported += g.Dropped
				}
			}
			if stats.Dropped == 0 || stats.Dropped != reported {
				t.Fatalf("subscription Dropped=%d, sink GapEvents account for %d", stats.Dropped, reported)
			}
		})
	}
}

type panicKindEvent struct{ meta teleop.Header }

func (e panicKindEvent) Header() teleop.Header { return e.meta }

func (panicKindEvent) Kind() teleop.EventKind { panic("test callback error") }

type panicKindProcessor struct{}

func (p panicKindProcessor) Process(teleop.Event) []teleop.Event { return nil }

func (p panicKindProcessor) ProcessContext(_ context.Context, pc teleop.ProcessingContext, e teleop.Event) ([]teleop.Event, error) {
	if _, ok := e.(teleop.CapabilitiesEvent); ok {
		return []teleop.Event{panicKindEvent{pc.NewHeader("custom", pc.Now(), 0)}}, nil
	}
	return nil, nil
}

func TestPanickingEventKindDoesNotBlockShutdown(t *testing.T) {
	for _, withRecorder := range []bool{false, true} {
		options := []teleop.OpenOption{
			teleop.WithProcessor(panicKindProcessor{}),
			teleop.WithCallbackTimeout(100 * time.Millisecond),
			teleop.WithShutdownTimeout(100 * time.Millisecond),
		}
		if withRecorder {
			r := audit.NewRecorder(io.Discard)
			defer testutil.Close(t, r)
			options = append(options, teleop.WithAuditSink(r))
		}
		c, err := teleop.NewController(testkit.NewFakeSource(teleop.Descriptor{}, 1), options...)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-c.Done():
			if !errors.Is(c.Err(), teleop.ErrCallbackPanic) {
				t.Fatal(c.Err())
			}
		case <-time.After(time.Second):
			t.Fatalf("Done never closed after Kind panic, Close=%v", c.Close())
		}
	}
}

type cancelDuringMarshal struct{ cancel context.CancelFunc }

func (p cancelDuringMarshal) MarshalJSON() ([]byte, error) { p.cancel(); return []byte("42"), nil }

func TestCancellationDuringCommandEncodingPreventsAdmission(t *testing.T) {
	sink := &deliverySink{}
	c, err := teleop.NewController(testkit.NewFakeSource(teleop.Descriptor{}, 1), teleop.WithAuditSink(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, c)
	syncCtx, cancelSync := context.WithCancel(t.Context())
	defer cancelSync()
	if _, err := c.RecordCommandSync(syncCtx, teleop.Command{Name: "already-canceled", Payload: cancelDuringMarshal{cancelSync}}); !errors.Is(err, context.Canceled) || errors.Is(err, teleop.ErrCommandPublicationUncertain) {
		t.Fatalf("synchronous admission error = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sendErr := c.RecordCommand(ctx, teleop.Command{Name: "already-canceled", Payload: cancelDuringMarshal{cancel}})
	if _, err := c.RecordCommandSync(t.Context(), teleop.Command{Name: "barrier"}); err != nil {
		t.Fatal(err)
	}
	for _, e := range sink.seen() {
		if v, ok := e.(teleop.CommandEvent); ok && v.Command == "already-canceled" {
			t.Fatalf("command accepted after cancellation during serialization, RecordCommand=%v", sendErr)
		}
	}
	if !errors.Is(sendErr, context.Canceled) {
		t.Fatalf("error=%v", sendErr)
	}
}
