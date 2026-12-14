package assured_test

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/assured"
	"github.com/open-ships/teleop/internal/testutil"
	"github.com/open-ships/teleop/safety"
)

func TestTransportReadinessNeedsCurrentIndependentCheck(t *testing.T) {
	for _, tc := range []struct {
		name       string
		generation uint64
		offset     time.Duration
	}{
		{"no completed check", 0, 0},
		{"stale at startup", 1, -time.Hour},
		{"future", 1, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg, _ := validConfig(t, &syncStore{}, &witnessAnchor{}, &acceptingActuator{})
				src := exactSource(false)
				src.SetTransportHealth(teleop.TransportHealth{Sequence: tc.generation, CheckedAt: time.Now().Add(tc.offset), Connected: true, SilenceVerifiable: true})
				if err := src.Push(t.Context(), teleop.State{}); err != nil {
					t.Fatal(err)
				}
				s, err := assured.OpenSource(t.Context(), src, cfg)
				if s != nil {
					_ = s.Close()
					t.Fatal("unexpected startup without a fresh independent check")
				}
				if !errors.Is(err, assured.ErrTransportUnverifiable) {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestChangingInputCannotExtendIndependentCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, _ := validConfig(t, &syncStore{}, &witnessAnchor{}, &acceptingActuator{})
		cfg.Maritime.LoopWatchdog = 2 * time.Second
		src := exactSource(false)
		if err := src.Push(t.Context(), teleop.State{}); err != nil {
			t.Fatal(err)
		}
		s, err := assured.OpenSource(t.Context(), src, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer testutil.Close(t, s)
		if err := s.Arm(t.Context(), "test"); err != nil {
			t.Fatal(err)
		}
		state := teleop.State{}
		state.SetButton(teleop.ButtonBumperRight, true)
		for i := range 6 {
			state.LeftStick.X = float32(i+1) / 10
			if err := src.Push(t.Context(), state); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if i == 0 {
				out, err := s.Apply(t.Context(), safety.ApplyRequest{Intent: safety.Command{Name: "live"}})
				if err != nil || out.Fallback {
					t.Fatalf("healthy control failed, result=%+v err=%v", out, err)
				}
			}
			time.Sleep(cfg.Maritime.TransportTimeout / 5)
		}
		_, meta := s.SnapshotWithMeta()
		if meta.IndependentCheckSequence != 1 || meta.TransportCheckSequence <= 1 {
			t.Fatalf("unexpected evidence %+v", meta)
		}
		out, err := s.Apply(t.Context(), safety.ApplyRequest{Intent: safety.Command{Name: "live"}})
		if err != nil || !out.Fallback || !out.Decision.Has(safety.ReasonTransportTimeout) {
			t.Fatalf("expired check result=%+v err=%v", out, err)
		}
	})
}

func TestTransportExpiresDuringStartupWitness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := exactSource(false)
		if err := src.Push(t.Context(), teleop.State{}); err != nil {
			t.Fatal(err)
		}
		anchor := &delayedAnchor{witnessAnchor: &witnessAnchor{}, delay: 550 * time.Millisecond}
		cfg, _ := validConfig(t, &syncStore{}, anchor, &acceptingActuator{})
		cfg.CheckpointInterval = 10 * time.Second
		cfg.WitnessTimeout = 4 * time.Second
		cfg.ShutdownTimeout = 4 * time.Second
		session, err := assured.OpenSource(t.Context(), src, cfg)
		if session != nil {
			_ = session.Close()
			t.Fatal("stale transport passed startup witness")
		}
		if !errors.Is(err, assured.ErrTransportUnverifiable) || len(anchor.snapshot()) == 0 {
			t.Fatalf("expected a transport failure after witnessing, got %v", err)
		}
	})
}
