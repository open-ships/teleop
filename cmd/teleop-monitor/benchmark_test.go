package main

import (
	"context"
	"fmt"
	"testing"

	"github.com/open-ships/teleop"
)

// Measure the monitor model's handling and rendering costs only. Input waiting,
// terminal output, and the rest of the controller are excluded. One operation
// is a batch of the indicated event count, with one call to View per batch.
func BenchmarkMonitorRender(b *testing.B) {
	for _, size := range [][2]int{{96, 28}, {132, 42}} {
		for _, events := range []int{1, 8} {
			b.Run(fmt.Sprintf("%dx%d/%d-events", size[0], size[1], events), func(b *testing.B) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				c := &stubController{descriptor: teleop.Descriptor{Type: teleop.ControllerXbox, Name: "Xbox controller", Backend: "test", Transport: teleop.TransportUSB, Capability: teleop.Capabilities{AuditGrade: teleop.AuditExactBackendStream, Rumble: true}}}
				m := newMonitorModel(ctx, cancel, c, &stubSubscription{}, "")
				m.width, m.height = size[0], size[1]
				left, right := teleop.Stick{X: 0.1, Y: -0.25}, teleop.Stick{X: -0.25, Y: 0.75}
				native := []teleop.Event{
					teleop.ObservationEvent{Current: teleop.State{LeftStick: left}},
					teleop.StickEvent{Stick: teleop.LeftStick, Position: left},
					teleop.ObservationEvent{Current: teleop.State{LeftStick: right}},
					teleop.StickEvent{Stick: teleop.LeftStick, Position: right},
				}
				n := 0
				ingest := func() {
					m.addEvent(native[n%4], teleop.State{LeftStick: []teleop.Stick{left, right}[(n/2)%2]})
					n++
				}
				for range 128 {
					ingest()
				}
				b.ReportAllocs()
				for b.Loop() {
					for range events {
						ingest()
					}
					_ = m.View()
				}
			})
		}
	}
}
