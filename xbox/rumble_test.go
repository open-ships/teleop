package xbox

import "testing"

// The Linux and Windows drivers share the 16-bit strength conversion.
func TestRumbleMagnitude(t *testing.T) {
	for strength, want := range map[float32]uint16{0: 0, 0.5: 32768, 1: 65535} {
		if got := rumbleMagnitude(strength); got != want {
			t.Errorf("rumbleMagnitude(%v) = %d, want %d", strength, got, want)
		}
	}
}
