package main

import (
	"bytes"
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/generic"
	"github.com/open-ships/teleop/profiles"
)

func TestConflictingSavedMappingsRequireAnExplicitChoice(t *testing.T) {
	pad := newSetupPad("Pad")
	first := generic.NewMapping(pad.device, profiles.SNES)
	for i, c := range profiles.SNES.Controls {
		first.Bindings = append(first.Bindings, generic.Binding{Control: c.ID, Input: pad.device.Controls[i].ID, Mode: generic.Button})
	}
	second := first
	second.Bindings = append([]generic.Binding(nil), first.Bindings...)
	second.Bindings[0].Input, second.Bindings[1].Input = second.Bindings[1].Input, second.Bindings[0].Input
	store := mappingStore{directory: t.TempDir()}
	for filename, mapping := range map[string]generic.Mapping{"first.json": first, "second.json": second} {
		if err := mapping.Validate(pad.device, profiles.SNES); err != nil {
			t.Fatal(err)
		}
		if err := saveNewMapping(filepath.Join(store.directory, filename), mapping); err != nil {
			t.Fatal(err)
		}
	}
	other := first
	other.Match.Name = "Unrelated"
	if err := saveNewMapping(filepath.Join(store.directory, "other.json"), other); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.load()
	if err == nil || !strings.Contains(err.Error(), "first.json") || !strings.Contains(err.Error(), "second.json") ||
		len(loaded) != 1 || loaded[0].Match.Name != "Unrelated" {
		t.Fatalf("loaded %v, error %v", loaded, err)
	}
	overridden := replaceMapping(loaded, second)
	if len(overridden) != 2 || !sameBindings(overridden[1].Bindings, second.Bindings) {
		t.Fatal("explicit override lost")
	}
	reordered := slices.Clone(second.Bindings)
	slices.Reverse(reordered)
	if !sameBindings(reordered, second.Bindings) {
		t.Fatal("binding order caused false conflict")
	}
}

type mixedSetupPad struct {
	*setupPad
	sample int
}

func (p *mixedSetupPad) Read(ctx context.Context) (generic.RawState, error) {
	time.Sleep(10 * time.Millisecond)
	p.sample++
	raw := generic.RawState{"b": 0, "hat": -1}
	switch {
	case p.sample == 1:
		raw["b"], raw["hat"] = 1, 1
	case p.sample <= 10:
		// A residual button after an ambiguous movement must not be learned.
		raw["b"] = 1
	case p.sample > 25:
		raw["hat"] = 0
	}
	return raw, ctx.Err()
}

func TestSetupRetriesMixedInputFromNeutral(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pad := &mixedSetupPad{setupPad: newSetupPad("fixture")}
		pad.device.Controls = []generic.RawControl{
			{ID: "b", Kind: generic.RawButton, Maximum: 1},
			{ID: "hat", Kind: generic.RawHat, Maximum: 7},
		}
		var output bytes.Buffer
		b, err := learnControl(t.Context(), pad, generic.RawState{"b": 0, "hat": -1}, teleop.DPadUp, nil, &output)
		if err != nil || b.Input != "hat" || b.Mode != generic.HatUp || !strings.Contains(output.String(), "retry") {
			t.Fatalf("binding = %+v, error = %v, output = %q", b, err, output.String())
		}
	})
}
