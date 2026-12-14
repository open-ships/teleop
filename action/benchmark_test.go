package action_test

import (
	"fmt"
	"testing"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/action"
)

var mappedEvents []action.Event

func BenchmarkMapper(b *testing.B) {
	event := teleop.ButtonEvent{Meta: teleop.Header{ID: teleop.EventID{Session: teleop.SessionID{1}, Stream: "input", Sequence: 1}}, Button: teleop.ButtonFaceSouth, Phase: teleop.PhasePressed, Pressed: true}
	for _, size := range []int{12, 64, 128} {
		for _, matches := range []int{0, 1, 4, size} {
			b.Run(fmt.Sprintf("%d-bindings/%d-matches", size, matches), func(b *testing.B) {
				bindings := make([]action.Binding, size)
				for i := range bindings {
					ctrl := teleop.ButtonFaceEast
					if i >= size-matches {
						ctrl = event.Button
					}
					bindings[i] = action.OnButton(action.ID(fmt.Sprintf("do-%d", i)), ctrl, event.Phase)
				}
				m := action.New(bindings...)
				b.ReportAllocs()
				for b.Loop() {
					mappedEvents = m.Map(event)
				}
				if len(mappedEvents) != matches {
					b.Fatal(len(mappedEvents))
				}
			})
		}
	}
}
