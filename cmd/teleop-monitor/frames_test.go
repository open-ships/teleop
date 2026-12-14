package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/internal/testutil"
	"github.com/open-ships/teleop/testkit"
)

type startupProvider struct{ source *testkit.FakeSource }

func (p startupProvider) Type() teleop.ControllerType { return p.source.Descriptor().Type }
func (p startupProvider) Discover(context.Context) ([]teleop.Descriptor, error) {
	return []teleop.Descriptor{p.source.Descriptor()}, nil
}
func (p startupProvider) Open(_ context.Context, _ teleop.DeviceID, opts ...teleop.OpenOption) (teleop.GameController, error) {
	c, err := teleop.NewController(p.source, opts...)
	// Eager startup would publish the queued press before Open returns.
	synctest.Wait()
	return c, err
}

func TestMonitorJSONIncludesButtonHeldAtOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := teleop.Descriptor{ID: "test", Type: "fixture"}
		src := testkit.NewFakeSource(d, 1)
		state := teleop.State{}
		state.SetButton(teleop.ButtonFaceEast, true)
		if err := src.Push(t.Context(), state); err != nil {
			t.Fatal(err)
		}
		registry := teleop.NewRegistry(startupProvider{source: src})
		c, sub, err := openMonitor(t.Context(), registry, d, true)
		if err != nil {
			t.Fatal(err)
		}
		defer testutil.Close(t, sub)
		synctest.Wait()
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := streamJSON(t.Context(), sub, &out); err != nil {
			t.Fatal(err)
		}
		decoder := json.NewDecoder(&out)
		var presses, releases int
		for {
			var line struct {
				Kind  teleop.EventKind `json:"kind"`
				Event json.RawMessage  `json:"event"`
			}
			if err := decoder.Decode(&line); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			if line.Kind != teleop.EventButton {
				continue
			}
			var button teleop.ButtonEvent
			if err := json.Unmarshal(line.Event, &button); err != nil {
				t.Fatal(err)
			}
			if button.Button != teleop.ButtonFaceEast {
				t.Fatal(button)
			}
			if button.Pressed && !button.Meta.Synthetic {
				presses++
			}
			if !button.Pressed && button.Meta.Synthetic {
				releases++
			}
		}
		if presses != 1 || releases != 1 || sub.Stats().Dropped != 0 {
			t.Fatalf("presses %d, releases %d, stats %+v", presses, releases, sub.Stats())
		}
	})
}

type displaySubscription struct {
	stubSubscription
	dropped uint64
}

func (s *displaySubscription) Stats() teleop.SubscriptionStats {
	return teleop.SubscriptionStats{Dropped: s.dropped}
}

func TestDisplayLossVisibleOnEachFrameIncludingCompactLayouts(t *testing.T) {
	sub := &displaySubscription{}
	model := newMonitorModel(t.Context(), func() {}, &stubController{}, sub, "")
	for _, size := range [][2]int{{96, 28}, {132, 42}, {32, 6}} {
		model.width, model.height = size[0], size[1]
		sub.dropped = 0
		if strings.Contains(model.render(), "8192") {
			t.Fatal("stale display count")
		}
		sub.dropped = 8192
		output := model.render()
		if !strings.Contains(output, "8192 display drops") || strings.Contains(output, "INPUT GAP") {
			t.Fatalf("size %v: %s", size, output)
		}
	}
}

func TestMonitorFramesAreBoundedAndFlushOnUrgentEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sub := &stubSubscription{err: teleop.ErrDisconnected}
		for range maxFrameEvents + 7 {
			sub.events = append(sub.events, teleop.ObservationEvent{})
		}
		sub.events = append(sub.events, teleop.GapEvent{Reason: "missing reports"}, teleop.ConnectionEvent{State: teleop.Disconnected})
		m := newMonitorModel(t.Context(), func() {}, &stubController{}, sub, "")
		start := time.Now()
		first := m.readFrame(start.Add(inputFrameInterval))()
		_, next := m.Update(first)
		if m.eventCount != maxFrameEvents || m.observations != maxFrameEvents || time.Since(start) != inputFrameInterval {
			t.Fatalf("first frame events %d observations %d duration %v", m.eventCount, m.observations, time.Since(start))
		}
		_, next = m.Update(next())
		if m.eventCount != maxFrameEvents+8 || m.lastGap != "missing reports" || time.Since(start) != inputFrameInterval {
			t.Fatalf("gap not delivered promptly: count %d gap %q", m.eventCount, m.lastGap)
		}
		_, next = m.Update(next())
		if m.eventCount != maxFrameEvents+9 || time.Since(start) != inputFrameInterval {
			t.Fatal("disconnect delayed")
		}
		m.Update(next())
		if !errors.Is(m.streamErr, teleop.ErrDisconnected) {
			t.Fatalf("disconnect error: %v", m.streamErr)
		}
	})
}
