package generic

import (
	"fmt"
	"maps"
	"testing"

	"github.com/open-ships/teleop/profiles"
)

// Separate conversion from platform sampling and event delivery.
func BenchmarkMapping(b *testing.B) {
	for _, size := range []int{10, 32, 64} {
		device, mapping, raw := fixture()
		for len(device.Controls) < size {
			id := fmt.Sprint("extra", len(device.Controls))
			device.Controls = append(device.Controls, RawControl{ID: id, Kind: RawButton, Maximum: 1})
			raw[id] = 0
		}
		mapping.Match = NewMapping(device, profiles.SNES).Match
		prepared, err := mapping.prepare(device, profiles.SNES, mapping.Match)
		if err != nil {
			b.Fatal(err)
		}
		previous := maps.Clone(raw)
		b.Run(fmt.Sprintf("%d/held", size), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if !maps.Equal(previous, raw) {
					b.Fatal("sample changed")
				}
			}
		})
		b.Run(fmt.Sprintf("%d/lookup", size), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := mapping.apply(device, raw); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("%d/prepared", size), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := prepared.apply(raw); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
