package audit_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/action"
	"github.com/open-ships/teleop/audit"
	"github.com/open-ships/teleop/internal/testutil"
	"github.com/open-ships/teleop/testkit"
)

// A disconnect releases a held key synthetically. Replay through the standard
// observation extraction path must never turn that release into operator input.
func TestSourceReplayDoesNotInventAPhysicalRelease(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	newMapper := func() *action.Mapper {
		return action.New(action.OnButton("release", teleop.ButtonFaceSouth, teleop.PhaseReleased))
	}
	var data bytes.Buffer
	r := audit.NewRecorder(&data)
	src := testkit.NewFakeSource(teleop.Descriptor{}, 4)
	c, err := teleop.NewController(src, teleop.WithProcessor(newMapper()), teleop.WithAuditSink(r), teleop.WithDeferredStart())
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, r)
	defer testutil.Close(t, c)
	sub, err := c.Subscribe(teleop.SubscriptionOptions{Buffer: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, sub)
	state := teleop.State{}
	state.SetButton(teleop.ButtonFaceSouth, true)
	if err := src.Push(ctx, state); err != nil {
		t.Fatal(err)
	}
	for {
		event, err := sub.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if press, ok := event.(teleop.ButtonEvent); ok && press.Pressed {
			break
		}
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	records, err := audit.ReadAll(&data)
	if err != nil {
		t.Fatal(err)
	}
	exact, err := audit.Events(records)
	if err != nil {
		t.Fatal(err)
	}
	var syntheticReleases int
	for _, rec := range exact {
		if rec.Kind() == action.EventKind && rec.Header().Synthetic {
			syntheticReleases++
		}
	}
	if syntheticReleases != 1 {
		t.Fatalf("expected 1 original synthetic release, got %d", syntheticReleases)
	}
	observations, err := audit.Observations(records)
	if err != nil {
		t.Fatal(err)
	}
	if len(observations) != 1 {
		t.Fatalf("recovered %d source samples, want one physical press", len(observations))
	}
	replaySource := testkit.NewReplaySource(src.Descriptor(), observations)
	replay, err := teleop.NewController(replaySource, teleop.WithDeferredStart(), teleop.WithReplayBackpressure(), teleop.WithProcessor(newMapper()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := replay.Close(); !errors.Is(err, teleop.ErrDisconnected) {
			t.Errorf("replay ended with %v, want source disconnect", err)
		}
	}()
	played, err := replay.Subscribe(teleop.SubscriptionOptions{Buffer: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, played)
	var replayed int
	for {
		event, err := played.Next(ctx)
		if errors.Is(err, teleop.ErrDisconnected) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if release, ok := event.(action.Event); ok {
			replayed++
			if !release.Meta.Synthetic {
				t.Errorf("the only physical input was a press, but replay produced a non-synthetic release action")
			}
		}
	}
	if replayed != 1 {
		t.Fatalf("wanted exactly one replayed release, got %d", replayed)
	}
}

func TestSourceReplayStopsBeforeSyntheticResetAndRetainsGap(t *testing.T) {
	record := func(e teleop.Event) audit.Record {
		data, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		return audit.Record{Kind: e.Kind(), Header: e.Header(), Payload: data}
	}
	physical := record(teleop.ObservationEvent{Current: teleop.State{LeftTrigger: 0.5}})
	gap := record(teleop.GapEvent{Source: "source", Dropped: 1, Reason: "missing report"})
	for _, format := range []string{"teleop.synthetic.input stale", "device.invalid", "teleop.synthetic.disconnect"} {
		reset := record(teleop.ObservationEvent{Meta: teleop.Header{Synthetic: true}, Native: teleop.NativeInput{Format: format}})
		got, err := audit.Observations([]audit.Record{physical, gap, reset})
		var fault *audit.ReplayFaultError
		if len(got) != 1 || !errors.As(err, &fault) || !strings.Contains(fault.Reason, "missing report") {
			t.Fatalf("%s: prefix %v, fault %v", format, got, err)
		}
		got, err = audit.Observations([]audit.Record{physical, reset, physical})
		if len(got) != 1 || !errors.As(err, &fault) {
			t.Fatalf("%s: continued past synthetic reset: prefix %v, fault %v", format, got, err)
		}
	}
}
