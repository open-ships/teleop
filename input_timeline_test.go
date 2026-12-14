package teleop_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/action"
	"github.com/open-ships/teleop/gesture"
	"github.com/open-ships/teleop/internal/testutil"
	"github.com/open-ships/teleop/testkit"
)

type gestureClock struct {
	mu    sync.Mutex
	now   time.Time
	ticks gestureTicker
}

func (c *gestureClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *gestureClock) step(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *gestureClock) NewTicker(time.Duration) teleop.Ticker { return c.ticks }

func TestDisconnectCancelsPendingGestures(t *testing.T) {
	for _, d := range []time.Duration{50 * time.Millisecond, 610 * time.Millisecond} {
		t.Run(d.String(), func(t *testing.T) {
			clk := &gestureClock{now: time.Unix(100, 0)}
			src := testkit.NewFakeSource(teleop.Descriptor{}, 1)
			a := teleop.ButtonFaceSouth
			c, err := teleop.NewController(src,
				teleop.WithDeferredStart(), teleop.WithClock(clk),
				teleop.WithProcessor(gesture.New(gesture.DefaultConfig())),
				teleop.WithProcessor(action.New(
					action.OnGesture("tap", gesture.Tap, a),
					action.OnGesture("hold", gesture.Hold, a),
				)))
			if err != nil {
				t.Fatal(err)
			}
			defer testutil.Close(t, c)
			sub, err := c.Subscribe(teleop.SubscriptionOptions{Buffer: 32})
			if err != nil {
				t.Fatal(err)
			}
			state := teleop.State{}
			state.SetButton(a, true)
			if err := src.PushObservation(t.Context(), teleop.Observation{State: state, ObservedAt: clk.Now()}); err != nil {
				t.Fatal(err)
			}
			nextEventOfKind(t, sub, teleop.EventButton)
			clk.step(d)
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			for {
				e, err := sub.Next(t.Context())
				if err != nil {
					break
				}
				if a, ok := e.(action.Event); ok {
					t.Errorf("no physical release or timer advancement, but got action %s %s synthetic=%t", a.Action, a.Phase, a.Meta.Synthetic)
				}
			}
		})
	}
}

type gestureTicker chan time.Time

func (t gestureTicker) C() <-chan time.Time { return t }

func (t gestureTicker) Stop() {}

type releaseSource struct {
	*testkit.FakeSource
	reads         int
	releaseQueued chan struct{}
}

func (s *releaseSource) Read(ctx context.Context) (teleop.Observation, error) {
	s.reads++
	if s.reads == 3 {
		close(s.releaseQueued)
	}
	return s.FakeSource.Read(ctx)
}

type pauseAfterPress struct{ entered, resume chan struct{} }

func (p pauseAfterPress) Process(e teleop.Event) []teleop.Event {
	if b, ok := e.(teleop.ButtonEvent); ok && b.Pressed {
		close(p.entered)
		<-p.resume
	}
	return nil
}

// Let the input reader enqueue an early release while a later stage is still
// processing the press. Both a timer and the input queue are ready when it returns.
func TestHoldTimerCannotOvertakeQueuedRelease(t *testing.T) {

	clk := &gestureClock{now: time.Unix(100, 0), ticks: make(gestureTicker, 1)}
	src := &releaseSource{FakeSource: testkit.NewFakeSource(teleop.Descriptor{}, 4), releaseQueued: make(chan struct{})}
	pause := pauseAfterPress{make(chan struct{}), make(chan struct{})}
	c, err := teleop.NewController(src,
		teleop.WithDeferredStart(), teleop.WithClock(clk),
		teleop.WithProcessor(gesture.New(gesture.DefaultConfig())),
		teleop.WithProcessor(pause))
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, c)
	sub, err := c.Subscribe(teleop.SubscriptionOptions{Buffer: 32})
	if err != nil {
		t.Fatal(err)
	}
	state := teleop.State{}
	state.SetButton(teleop.ButtonFaceSouth, true)
	if err := src.PushObservation(t.Context(), teleop.Observation{State: state, ObservedAt: clk.Now()}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-pause.entered:
	case <-time.After(time.Second):
		t.Fatal("processor did not run")
	}
	clk.step(100 * time.Millisecond)
	if err := src.PushObservation(t.Context(), teleop.Observation{ObservedAt: clk.Now()}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-src.releaseQueued:
	case <-time.After(time.Second):
		t.Fatal("release did not queue")
	}
	clk.step(525 * time.Millisecond)
	if got := c.InputMonotonic(); got != 0 || c.Monotonic() != 625*time.Millisecond {
		close(pause.resume)
		t.Fatalf("gesture time = %v, watchdog = %v", got, c.Monotonic())
	}
	clk.ticks <- clk.Now()
	close(pause.resume)
	e := nextEventOfKind(t, sub, gesture.EventKind).(gesture.Event)
	if e.Type != gesture.Tap || e.Duration != 100*time.Millisecond {
		t.Fatalf("unexpected gesture %v", e)
	}
}

func TestInvalidInputCancelsPendingHold(t *testing.T) {
	clk := &gestureClock{now: time.Unix(100, 0)}
	src := testkit.NewFakeSource(teleop.Descriptor{}, 4)
	a := teleop.ButtonFaceSouth
	c, err := teleop.NewController(src,
		teleop.WithDeferredStart(), teleop.WithClock(clk),
		teleop.WithProcessor(gesture.New(gesture.DefaultConfig())),
		teleop.WithProcessor(action.New(action.OnGesture("hold", gesture.Hold, a))))
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, c)
	sub, err := c.Subscribe(teleop.SubscriptionOptions{Buffer: 32})
	if err != nil {
		t.Fatal(err)
	}
	s := teleop.State{}
	s.SetButton(a, true)
	if err := src.PushObservation(t.Context(), teleop.Observation{State: s, ObservedAt: clk.Now()}); err != nil {
		t.Fatal(err)
	}
	nextEventOfKind(t, sub, teleop.EventButton)
	clk.step(610 * time.Millisecond)
	s.LeftTrigger = 2
	if err := src.PushObservation(t.Context(), teleop.Observation{State: s, ObservedAt: clk.Now()}); err != nil {
		t.Fatal(err)
	}
	nextEventOfKind(t, sub, teleop.EventError)
	nextEventOfKind(t, sub, teleop.EventButton)
	if _, err := c.RecordCommandSync(t.Context(), teleop.Command{Name: "barrier"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for {
		e, err := sub.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if e.Kind() == teleop.EventCommand {
			break
		}
		if !e.Header().Synthetic || e.Kind() == gesture.EventKind || e.Kind() == action.EventKind {
			t.Errorf("rejected observation generated an unexpected %s event", e.Kind())
		}
	}
}

func TestStaleNeutralizationEndsRealHoldOnce(t *testing.T) {
	clock := &gestureClock{now: time.Unix(100, 0), ticks: make(gestureTicker, 1)}
	src := testkit.NewFakeSource(teleop.Descriptor{}, 1)
	c, err := teleop.NewController(src,
		teleop.WithClock(clock), teleop.WithDeferredStart(),
		teleop.WithLiveness(0, 800*time.Millisecond),
		teleop.WithNeutralizeOnStale(true),
		teleop.WithProcessor(gesture.New(gesture.DefaultConfig())),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, c)
	sub, err := c.Subscribe(teleop.SubscriptionOptions{Buffer: 32})
	if err != nil {
		t.Fatal(err)
	}
	held := teleop.State{}
	held.SetButton(teleop.ButtonFaceSouth, true)
	if err := src.Push(t.Context(), held); err != nil {
		t.Fatal(err)
	}
	nextEventOfKind(t, sub, teleop.EventButton)
	clock.step(600 * time.Millisecond)
	clock.ticks <- clock.Now()
	start := nextEventOfKind(t, sub, gesture.EventKind).(gesture.Event)
	if start.Type != gesture.Hold || start.Phase != teleop.PhaseStarted || start.Meta.Synthetic {
		t.Fatalf("start = %+v", start)
	}
	clock.step(200 * time.Millisecond)
	clock.ticks <- clock.Now()
	neutral := nextEventOfKind(t, sub, teleop.EventObservation)
	end := nextEventOfKind(t, sub, gesture.EventKind).(gesture.Event)
	if end.Type != gesture.Hold || end.Phase != teleop.PhaseEnded || !end.Meta.Synthetic ||
		len(end.Meta.Causes) != 2 || end.Meta.Causes[0] != start.Meta.ID || end.Meta.Causes[1] != neutral.Header().ID {
		t.Fatalf("end = %+v", end)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	for {
		e, err := sub.Next(t.Context())
		if err != nil {
			break
		}
		if e.Kind() == gesture.EventKind {
			t.Fatalf("duplicate gesture = %+v", e)
		}
	}
}
