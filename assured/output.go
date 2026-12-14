package assured

import (
	"context"
	"errors"

	"github.com/open-ships/teleop"
)

// SetRumble synchronously records an attempt, performs the output, and records
// its outcome. If outcome evidence is unavailable, it immediately attempts to
// stop rumble so an unaudited effect cannot remain active.
func (session *Session) SetRumble(ctx context.Context, rumble teleop.Rumble) error {
	if err := session.active(ctx); err != nil {
		return err
	}
	session.outputMu.Lock()
	defer session.outputMu.Unlock()
	if err := session.active(ctx); err != nil {
		return err
	}

	attemptID, attemptErr := session.bridge.recordCommand(ctx, teleop.Command{
		Name:       "assured.rumble.attempt",
		Payload:    rumbleAttempt{Requested: rumble},
		Authorized: true,
	})
	if attemptErr != nil {
		return attemptErr
	}

	// A close between the attempt and the actual operation must still produce
	// an outcome. Cancellation here leaves the evidence context independent.
	rumbleCtx, cancel := context.WithCancel(ctx)
	session.stateMu.Lock()
	if session.closing {
		cancel()
	}
	session.cancelRumble = cancel
	session.stateMu.Unlock()
	operationErr := session.controller.SetRumble(rumbleCtx, rumble)
	cancel()
	session.stateMu.Lock()
	session.cancelRumble = nil
	session.stateMu.Unlock()
	outcomeCtx, cancelOutcome := session.safetyContext(ctx)
	_, outcomeErr := session.bridge.recordCommand(outcomeCtx, teleop.Command{
		Name: "assured.rumble.outcome",
		Payload: rumbleOutcome{
			Attempt:   attemptID.String(),
			Requested: rumble,
			Accepted:  operationErr == nil,
			Error:     errorText(operationErr),
		},
		Authorized: operationErr == nil,
		Reason:     errorText(operationErr),
		Causes:     []teleop.EventID{attemptID},
	})
	cancelOutcome()
	if outcomeErr == nil {
		return operationErr
	}

	stopCtx, cancelStop := session.safetyContext(ctx)
	stopErr := session.controller.SetRumble(stopCtx, teleop.Rumble{})
	_, stopEvidenceErr := session.bridge.recordCommand(stopCtx, teleop.Command{
		Name: "assured.rumble.safe_stop",
		Payload: rumbleOutcome{
			Attempt:   attemptID.String(),
			Requested: teleop.Rumble{},
			Accepted:  stopErr == nil,
			Error:     errorText(stopErr),
		},
		Authorized: stopErr == nil,
		Reason:     errorText(stopErr),
		Causes:     []teleop.EventID{attemptID},
	})
	cancelStop()
	return errors.Join(operationErr, outcomeErr, stopErr, stopEvidenceErr)
}

type rumbleAttempt struct {
	Requested teleop.Rumble `json:"requested"`
}

type rumbleOutcome struct {
	Attempt   string        `json:"attempt"`
	Requested teleop.Rumble `json:"requested"`
	Accepted  bool          `json:"accepted"`
	Error     string        `json:"error,omitempty"`
}
