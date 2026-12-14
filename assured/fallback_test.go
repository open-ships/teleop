package assured_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/assured"
	"github.com/open-ships/teleop/audit"
	"github.com/open-ships/teleop/internal/testutil"
	"github.com/open-ships/teleop/safety"
)

func TestRejectedCausesCannotHideFallback(t *testing.T) {
	actuator, store := &acceptingActuator{}, &syncStore{}
	cfg, public := validConfig(t, store, &witnessAnchor{}, actuator)
	src := exactSource(false)
	if err := src.Push(t.Context(), teleop.State{}); err != nil {
		t.Fatal(err)
	}
	s, err := assured.OpenSource(t.Context(), src, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, s)
	invalid := []teleop.EventID{
		{Session: s.ID(), Stream: "input", Sequence: 99999},
		{Session: teleop.SessionID{7}, Stream: "input", Sequence: 1},
		{Session: s.ID(), Stream: "input"},
	}
	var sequences []uint64
	for _, cause := range invalid {
		out, err := s.Apply(t.Context(), safety.ApplyRequest{Intent: safety.Command{Name: "test"}, Causes: []teleop.EventID{cause}})
		if !errors.Is(err, teleop.ErrInvalidState) || !out.Fallback || out.Acknowledgment == nil || !out.Acknowledgment.Accepted {
			t.Fatalf("invalid cause: %+v %v", out, err)
		}
		sequences = append(sequences, out.CommandSequence)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	records, _, err := audit.ReadTrusted(bytes.NewReader(store.bytes()), public)
	if err != nil {
		t.Fatal(err)
	}
	var rejected []teleop.EventID
	kinds := map[uint64][]safety.EvidenceKind{}
	for _, r := range records {
		if r.Kind != teleop.EventCommand {
			continue
		}
		var command teleop.CommandEvent
		if err := json.Unmarshal(r.Payload, &command); err != nil {
			t.Fatal(err)
		}
		var e safety.EvidenceRecord
		if err := json.Unmarshal(command.Payload, &e); err != nil {
			t.Fatal(err)
		}
		if len(e.RejectedCauses) > 0 {
			if e.Kind != safety.EvidenceRejected || command.Authorized {
				t.Fatalf("incorrect rejection: %+v", e)
			}
			rejected = append(rejected, e.RejectedCauses...)
		}
		for _, c := range invalid {
			if slices.Contains(e.Causes, c) || slices.Contains(command.Meta.Causes, c) {
				t.Fatalf("unpublished parent %+v", c)
			}
		}
		kinds[e.CommandSequence] = append(kinds[e.CommandSequence], e.Kind)
	}
	if !slices.Equal(rejected, invalid) {
		t.Fatalf("rejected causes %+v", rejected)
	}
	for _, seq := range sequences {
		want := []safety.EvidenceKind{safety.EvidenceIntent, safety.EvidenceSent, safety.EvidenceAcknowledged}
		if !slices.Equal(kinds[seq], want) {
			t.Fatalf("sequence %d: %v", seq, kinds[seq])
		}
	}
}

func TestSafeCommandPreservesAbsentAndExplicitNullPayload(t *testing.T) {
	for _, wire := range []string{"", "null"} {
		t.Run("payload="+wire, func(t *testing.T) {
			actuator, store := &acceptingActuator{}, &syncStore{}
			cfg, public := validConfig(t, store, &witnessAnchor{}, actuator)
			safe := safety.Command{Name: "pause"}
			if wire != "" {
				safe.Payload = json.RawMessage(wire)
			}
			cfg.Authority.EngineeredSafeState = safe
			s, err := assured.OpenSource(t.Context(), exactSource(false), cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			_, v, err := audit.ReadTrusted(bytes.NewReader(store.bytes()), public)
			if err != nil {
				t.Fatal(err)
			}
			profile := v.Provenance.Config[assured.ProvenanceConfigKey].(map[string]any)
			manifest := profile["authority"].(map[string]any)["engineered_safe_state"].(map[string]any)
			if _, present := manifest["payload"]; present != (wire != "") {
				t.Fatalf("manifest: %+v", manifest)
			}
			for _, sent := range actuator.snapshot() {
				if string(sent.Command.Payload) != wire {
					t.Fatalf("sent payload = %q, want %q", sent.Command.Payload, wire)
				}
			}
		})
	}
}
