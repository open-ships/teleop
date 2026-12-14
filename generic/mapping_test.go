package generic

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/profiles"
)

func fixture() (Device, Mapping, RawState) {
	device := Device{Descriptor: teleop.Descriptor{ID: "test:1", Type: ControllerType, Name: "SNES fixture", Backend: "test", VendorID: 121, ProductID: 17, Capability: teleop.Capabilities{AuditGrade: teleop.AuditSampledState}}}
	raw := RawState{}
	for _, id := range []string{"b1", "b2", "b3", "b4", "b5", "b6", "b7", "b8"} {
		device.Controls = append(device.Controls, RawControl{ID: id, Kind: RawButton, Maximum: 1})
		raw[id] = 0
	}
	device.Controls = append(device.Controls, RawControl{ID: "x", Kind: RawAxis, Maximum: 255}, RawControl{ID: "y", Kind: RawAxis, Maximum: 255})
	raw["x"] = 127
	raw["y"] = 127
	mapping := NewMapping(device, profiles.SNES)
	for i, c := range profiles.SNES.Controls[:8] {
		mapping.Bindings = append(mapping.Bindings, Binding{Control: c.ID, Input: device.Controls[i].ID, Mode: Button})
	}
	mapping.Bindings = append(mapping.Bindings,
		Binding{Control: teleop.DPadUp, Input: "y", Mode: AxisNegative},
		Binding{Control: teleop.DPadDown, Input: "y", Mode: AxisPositive},
		Binding{Control: teleop.DPadLeft, Input: "x", Mode: AxisNegative},
		Binding{Control: teleop.DPadRight, Input: "x", Mode: AxisPositive},
	)
	return device, mapping, raw
}
func TestSNESMappingSimultaneousControlsAndRelease(t *testing.T) {
	device, mapping, raw := fixture()
	if err := mapping.Validate(device, profiles.SNES); err != nil {
		t.Fatal(err)
	}
	raw["b1"] = 1
	raw["b5"] = 1
	raw["x"] = 255
	raw["y"] = 0
	prepared, err := mapping.prepare(device, profiles.SNES, mapping.Match)
	if err != nil {
		t.Fatal(err)
	}
	state, err := prepared.apply(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !state.Button(teleop.ButtonFaceSouth) || !state.Button(teleop.ButtonBumperLeft) || !state.DPad.Up || !state.DPad.Right || state.DPad.Left || state.DPad.Down {
		t.Fatalf("incorrect simultaneous input: %+v", state)
	}
	_, _, raw = fixture()
	state, err = prepared.apply(raw)
	if err != nil || state.Button(teleop.ButtonFaceSouth) || state.DPad != (teleop.DPad{}) {
		t.Fatalf("release: %+v %v", state, err)
	}
	if state.LeftStick != (teleop.Stick{}) || state.LeftTrigger != 0 {
		t.Fatal("D-pad invented analog controls")
	}
}
func TestHatDirectionsAndNull(t *testing.T) {
	for _, positions := range []int64{4, 8} {
		for _, minimum := range []int64{0, 1} {
			c := RawControl{ID: "hat", Kind: RawHat, Minimum: minimum, Maximum: minimum + positions - 1}
			for value := minimum - 1; value <= minimum+positions; value++ {
				index := value - minimum
				if positions == 4 {
					index *= 2
				}
				valid := value >= c.Minimum && value <= c.Maximum
				expected := []bool{valid && (index == 7 || index == 0 || index == 1), valid && index >= 1 && index <= 3, valid && index >= 3 && index <= 5, valid && index >= 5 && index <= 7}
				for i, mode := range []BindingMode{HatUp, HatRight, HatDown, HatLeft} {
					if got := pressed(c, value, mode); got != expected[i] {
						t.Fatalf("positions=%d min=%d value=%d mode=%s: %v", positions, minimum, value, mode, got)
					}
				}
			}
		}
	}
}
func TestDetectBindingRejectsAmbiguityAndLearnsAxes(t *testing.T) {
	d, _, baseline := fixture()
	_, _, current := fixture()
	current["b2"] = 1
	b, err := DetectBinding(d, baseline, current, teleop.ButtonFaceEast)
	if err != nil || b.Input != "b2" || b.Mode != Button {
		t.Fatalf("button: %+v %v", b, err)
	}
	current["b3"] = 1
	if _, err := DetectBinding(d, baseline, current, teleop.ButtonFaceEast); err == nil {
		t.Fatal("accepted ambiguous press")
	}
	_, _, current = fixture()
	current["x"] = 0
	b, err = DetectBinding(d, baseline, current, teleop.DPadLeft)
	if err != nil || b.Input != "x" || b.Mode != AxisNegative {
		t.Fatalf("axis: %+v %v", b, err)
	}
	current["x"] = 126
	if _, err := DetectBinding(d, baseline, current, teleop.DPadLeft); err == nil {
		t.Fatal("learned center noise")
	}
}
func TestMappingRejectsInvalidInputAndWrongDevice(t *testing.T) {
	d, m, raw := fixture()
	for _, change := range []func(*Device, *Mapping){
		func(d *Device, m *Mapping) { d.Descriptor.ProductID++ },
		func(d *Device, m *Mapping) { d.Controls[0].ID = "other" },
		func(d *Device, m *Mapping) { m.Bindings = m.Bindings[:len(m.Bindings)-1] },
		func(d *Device, m *Mapping) { m.Bindings[0].Input = "unknown" },
		func(d *Device, m *Mapping) { m.Bindings[0].Mode = HatUp },
		func(d *Device, m *Mapping) { m.Bindings[0].Control = teleop.StickLeft },
		func(d *Device, m *Mapping) { m.Bindings[0] = m.Bindings[1] },
		func(d *Device, m *Mapping) { m.Bindings[0].Input = m.Bindings[1].Input },
	} {
		dd, mm := d.Clone(), m.clone()
		change(&dd, &mm)
		if err := mm.Validate(dd, profiles.SNES); err == nil {
			t.Fatalf("accepted invalid mapping: %+v", mm)
		}
	}
	prepared, err := m.prepare(d, profiles.SNES, m.Match)
	if err != nil {
		t.Fatal(err)
	}
	raw["x"] = 999
	if _, err := prepared.apply(raw); !errors.Is(err, teleop.ErrInvalidState) {
		t.Fatalf("accepted out-of-range axis: %v", err)
	}
	delete(raw, "x")
	if _, err := prepared.apply(raw); !errors.Is(err, teleop.ErrInvalidState) {
		t.Fatalf("accepted incomplete sample: %v", err)
	}
}
func TestMappingPersistenceAndReconnectIdentity(t *testing.T) {
	d, m, _ := fixture()
	var buf bytes.Buffer
	if err := SaveMapping(&buf, m); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadMapping(&buf)
	if err != nil {
		t.Fatal(err)
	}
	d.Descriptor.ID = "test:reattached"
	if err := loaded.Validate(d, profiles.SNES); err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(m)
	for _, data := range []string{string(encoded) + " {}", strings.Replace(string(encoded), `"version":1`, `"version":2`, 1), strings.Replace(string(encoded), `"version":1`, `"unexpected":true,"version":1`, 1), strings.Repeat(" ", 1<<20+1)} {
		if _, err := LoadMapping(strings.NewReader(data)); err == nil {
			t.Fatal("accepted malformed mapping file")
		}
	}
}

func TestLoadMappingRejectsDuplicateJSONFields(t *testing.T) {
	_, mapping, _ := fixture()
	encoded, _ := json.Marshal(mapping)
	duplicate := strings.Replace(string(encoded), `"version":1`, `"version":1,"version":2`, 1)
	if _, err := LoadMapping(strings.NewReader(duplicate)); err == nil {
		t.Fatal("accepted ambiguous JSON")
	}
}

func TestHatSetupLearnsCardinalsAndRejectsDiagonals(t *testing.T) {
	device := Device{Controls: []RawControl{{ID: "hat", Kind: RawHat, Minimum: 1, Maximum: 8}}}
	baseline := RawState{"hat": 0}
	for value, want := range map[int64]BindingMode{1: HatUp, 3: HatRight, 5: HatDown, 7: HatLeft} {
		binding, err := DetectBinding(device, baseline, RawState{"hat": value}, teleop.DPadUp)
		if err != nil || binding.Mode != want {
			t.Fatalf("%d: %+v %v", value, binding, err)
		}
	}
	if _, err := DetectBinding(device, baseline, RawState{"hat": 2}, teleop.DPadUp); err == nil {
		t.Fatal("learned diagonal")
	}
}

// Reference implementation for equivalence tests of prepared bindings.
func (m Mapping) apply(d Device, raw RawState) (teleop.State, error) {
	if err := validateRaw(d, raw); err != nil {
		return teleop.State{}, err
	}
	controls := map[string]RawControl{}
	for _, c := range d.Controls {
		controls[c.ID] = c
	}
	var state teleop.State
	for _, b := range m.Bindings {
		state.SetButton(b.Control, pressed(controls[b.Input], raw[b.Input], b.Mode))
	}
	return state, nil
}

func TestLoadMappingRejectsCaseAliasesAtEveryLevel(t *testing.T) {
	_, m, _ := fixture()
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"profile", "backend", "input"} {
		key := `"` + field + `":`
		for _, replacement := range []string{strings.ToUpper(key), strings.ToUpper(key) + `"alias",` + key} {
			bad := strings.Replace(string(data), key, replacement, 1)
			if _, err := LoadMapping(strings.NewReader(bad)); err == nil {
				t.Errorf("accepted %s", replacement)
			}
		}
	}
}

func TestProfileRequiresCanonicalControlKinds(t *testing.T) {
	for _, id := range []teleop.ControlID{teleop.StickLeft, teleop.StickRight, teleop.TriggerLeft, teleop.TriggerRight, teleop.DPadUp} {
		p := profiles.Profile{ID: "custom", Controls: []teleop.ControlDescriptor{{ID: id, Kind: teleop.ControlButton}}}
		if err := validateProfile(p); !errors.Is(err, teleop.ErrInvalidState) {
			t.Errorf("accepted %q as button", id)
		}
	}
}

func TestPreparedMappingMatchesReferenceForHatAxisAndExtension(t *testing.T) {
	d, m, base := fixture()
	profile := profiles.SNES.Clone()
	profile.Controls = append(profile.Controls, teleop.ControlDescriptor{ID: "custom.press", Kind: teleop.ControlButton})
	d.Controls = append(d.Controls, RawControl{ID: "hat", Kind: RawHat, Maximum: 7})
	m.Match = NewMapping(d, profile).Match
	m.Bindings = append(m.Bindings, Binding{Control: "custom.press", Input: "hat", Mode: HatRight})
	base["hat"] = -1
	if err := m.Validate(d, profile); err != nil {
		t.Fatal(err)
	}
	prepared, err := m.prepare(d, profile, m.Match)
	if err != nil {
		t.Fatal(err)
	}
	for hat := int64(-1); hat <= 8; hat++ {
		for _, axis := range []int64{0, 63, 127, 192, 255} {
			raw := maps.Clone(base)
			raw["hat"], raw["x"], raw["b2"] = hat, axis, 1
			want, err := m.apply(d, raw)
			if err != nil {
				t.Fatal(err)
			}
			got, err := prepared.apply(raw)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("raw %v got %+v, want %+v: %v", raw, got, want, err)
			}
		}
	}
	mixed := maps.Clone(base)
	mixed["b1"], mixed["hat"] = 1, 1
	if _, err := DetectBinding(d, base, mixed, teleop.DPadUp); !errors.Is(err, ErrAmbiguousInput) {
		t.Fatalf("diagonal and button: %v", err)
	}
}
