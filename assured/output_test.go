package assured_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/assured"
	"github.com/open-ships/teleop/testkit"
)

type unformattableOutput struct {
	*testkit.FakeSource
	cause *outputFailure
}

type outputFailure struct{ release chan struct{} }

func (e *outputFailure) Error() string {
	<-e.release
	return "forced release"
}

func (s *unformattableOutput) SetRumble(ctx context.Context, r teleop.Rumble) error {
	if r != (teleop.Rumble{}) {
		return s.cause
	}
	return s.FakeSource.SetRumble(ctx, r)
}

func TestOutputErrorFormattingCannotBlockOrderedClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, _ := validConfig(t, &syncStore{}, &witnessAnchor{}, &acceptingActuator{})
		src := &unformattableOutput{exactSource(true), &outputFailure{make(chan struct{})}}
		defer close(src.cause.release)
		s, err := assured.OpenSource(t.Context(), src, cfg)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- s.SetRumble(t.Context(), teleop.Rumble{LowFrequency: 1}) }()
		synctest.Wait()
		select {
		case err := <-done:
			if !errors.Is(err, src.cause) {
				t.Fatal("original failure missing")
			}
		default:
			t.Fatal("SetRumble formatted a source error while holding the output lock")
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	})
}
