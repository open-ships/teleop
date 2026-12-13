package assured

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/audit"
	"github.com/open-ships/teleop/safety"
)

type evidenceBridge struct {
	mu         sync.RWMutex
	controller *teleop.Controller
	recorder   *audit.Recorder
	identities map[safety.EvidenceID]teleop.EventID
	terminal   bool
	session    teleop.SessionID
	device     teleop.DeviceID

	terminalMu       sync.Mutex
	terminalSequence uint64
}

func (bridge *evidenceBridge) bind(
	controller *teleop.Controller,
	descriptor teleop.Descriptor,
) {
	bridge.mu.Lock()
	bridge.controller = controller
	bridge.identities = make(map[safety.EvidenceID]teleop.EventID)
	bridge.session = controller.Session()
	bridge.device = descriptor.ID
	bridge.mu.Unlock()
}

// enableTerminalRecording is the sole exception to routing Activity Evidence
// through Controller.RecordCommandSync. It is enabled only after Controller's
// Done channel proves that its sink queues have drained and its identity
// allocator can no longer accept work. A private stream then lets ordered
// shutdown evidence reach the still-open Recorder before footer finalization.
func (bridge *evidenceBridge) enableTerminalRecording() {
	bridge.mu.Lock()
	if bridge.controller != nil && channelClosed(bridge.controller.Done()) {
		bridge.terminal = true
	}
	bridge.mu.Unlock()
}

func (bridge *evidenceBridge) Commit(
	ctx context.Context,
	record safety.EvidenceRecord,
) (safety.EvidenceID, error) {
	reason := record.Detail
	if record.Error != "" {
		reason = record.Error
	}
	causes := append([]teleop.EventID(nil), record.Causes...)
	bridge.mu.RLock()
	parent, parentKnown := bridge.identities[record.ParentID]
	pendingParents := len(bridge.identities)
	bridge.mu.RUnlock()
	// Authority is serialized, so healthy traffic has only a handful of open
	// chains. Repeated partially recorded failures must fail closed, not grow
	// unbounded bookkeeping or evict identities and silently lose causality.
	if pendingParents >= maxPendingEvidenceParents && !parentKnown && evidenceCanBeParent(record.Kind) {
		return "", fmt.Errorf("%w: too many unfinished authority evidence chains", ErrEvidenceNotDurable)
	}
	if parentKnown && !containsEventID(causes, parent) {
		causes = append(causes, parent)
	}
	id, err := bridge.recordCommand(ctx, teleop.Command{
		Name:       string(record.Kind),
		Payload:    record.Clone(),
		Authorized: evidenceAuthorized(record),
		Reason:     reason,
		Causes:     causes,
	})
	if err != nil {
		return "", err
	}
	evidenceID := safety.EvidenceID(id.String())
	bridge.advanceIdentity(record.Kind, record.ParentID, evidenceID, id)
	return evidenceID, nil
}

const maxPendingEvidenceParents = 64

func (bridge *evidenceBridge) advanceIdentity(
	kind safety.EvidenceKind,
	parentID safety.EvidenceID,
	evidenceID safety.EvidenceID,
	eventID teleop.EventID,
) {
	bridge.mu.Lock()
	defer bridge.mu.Unlock()
	if parentID != "" {
		delete(bridge.identities, parentID)
	}
	if evidenceCanBeParent(kind) {
		bridge.identities[evidenceID] = eventID
	}
}

func evidenceCanBeParent(kind safety.EvidenceKind) bool {
	switch kind {
	case safety.EvidenceLifecycleAttempt,
		safety.EvidenceDecision,
		safety.EvidenceIntent,
		safety.EvidenceSent:
		return true
	default:
		return false
	}
}

func (bridge *evidenceBridge) recordCommand(
	ctx context.Context,
	command teleop.Command,
) (teleop.EventID, error) {
	bridge.mu.RLock()
	controller := bridge.controller
	terminal := bridge.terminal
	bridge.mu.RUnlock()
	if controller == nil {
		return teleop.EventID{}, fmt.Errorf("%w: evidence bridge is unbound", ErrControllerContract)
	}
	before := bridge.recorder.EvidenceStatus()
	var id teleop.EventID
	var err error
	if terminal {
		id, err = bridge.recordTerminalCommand(ctx, command)
	} else {
		id, err = controller.RecordCommandSync(ctx, command)
	}
	if err != nil {
		return teleop.EventID{}, err
	}
	after := bridge.recorder.EvidenceStatus()
	if err := validateDurability(after, before.AcceptedEvents+1); err != nil {
		return teleop.EventID{}, err
	}
	return id, nil
}

func (bridge *evidenceBridge) recordTerminalCommand(
	ctx context.Context,
	command teleop.Command,
) (teleop.EventID, error) {
	bridge.terminalMu.Lock()
	defer bridge.terminalMu.Unlock()
	if ctx == nil {
		return teleop.EventID{}, fmt.Errorf("%w: nil terminal evidence context", ErrInvalidConfig)
	}
	if err := ctx.Err(); err != nil {
		return teleop.EventID{}, err
	}
	if command.Name == "" {
		return teleop.EventID{}, fmt.Errorf("%w: terminal command name is empty", ErrInvalidConfig)
	}
	payload, err := json.Marshal(command.Payload)
	if err != nil {
		return teleop.EventID{}, fmt.Errorf("encode terminal command: %w", err)
	}
	monotonic, err := controllerMonotonic(bridge.controller)
	if err != nil {
		return teleop.EventID{}, err
	}
	now, err := controllerWallTime(bridge.controller)
	if err != nil {
		return teleop.EventID{}, err
	}
	now = now.UTC()
	id := teleop.EventID{
		Session:  bridge.session,
		Stream:   "assured-terminal",
		Sequence: bridge.terminalSequence + 1,
	}
	event := teleop.CommandEvent{
		Meta: teleop.Header{
			ID:                id,
			DeviceID:          bridge.device,
			ObservedAt:        now,
			ReceivedAt:        now,
			PublishedAt:       now,
			Monotonic:         monotonic,
			ReceivedMonotonic: monotonic,
			Causes:            append([]teleop.EventID(nil), command.Causes...),
		},
		Command:    command.Name,
		Payload:    payload,
		Authorized: command.Authorized,
		Reason:     command.Reason,
	}
	if err := bridge.recorder.Record(ctx, event); err != nil {
		return teleop.EventID{}, err
	}
	bridge.terminalSequence = id.Sequence
	return id, nil
}

func evidenceAuthorized(record safety.EvidenceRecord) bool {
	if record.Policy != nil {
		return record.Policy.Permit && record.Decision != nil && record.Decision.Permit
	}
	if record.Actuator != nil {
		return !record.Actuator.Fallback
	}
	if record.Decision != nil {
		return record.Decision.Permit
	}
	return record.Error == ""
}

func validateDurability(status audit.EvidenceStatus, minimum uint64) error {
	if status.Err != nil {
		return errors.Join(ErrEvidenceNotDurable, status.Err)
	}
	if status.Durability != "fsync-every-record" {
		return fmt.Errorf(
			"%w: recorder reports %q",
			ErrEvidenceNotDurable,
			status.Durability,
		)
	}
	if status.AcceptedEvents < minimum || status.LocallyDurableEvents < status.AcceptedEvents {
		return fmt.Errorf(
			"%w: accepted=%d durable=%d minimum=%d",
			ErrEvidenceNotDurable,
			status.AcceptedEvents,
			status.LocallyDurableEvents,
			minimum,
		)
	}
	return nil
}

func containsEventID(ids []teleop.EventID, target teleop.EventID) bool {
	for _, id := range ids {
		if id == target {
			return true
		}
	}
	return false
}
