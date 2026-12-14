package safety

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/open-ships/teleop"
)

// A policy transition is justified by one acknowledged command. Expiry
// in either the wire clock or elapsed host time invalidates a live baseline.
// The safe state has no live lease.
type acknowledgedBaseline struct {
	command      *EncodedCommand
	appliedAt    time.Time
	expiresAt    time.Time
	hostDeadline time.Time
}

func (b acknowledgedBaseline) expired(now time.Time) bool {
	return !b.expiresAt.IsZero() && (!now.Before(b.expiresAt) || !time.Now().Before(b.hostDeadline))
}

// commandAttempt is private to one serialized execution. Only the last
// preflight and durable unsent-intent path can establish supersession.
type commandAttempt struct {
	fallback    bool
	grantExpiry time.Time
	superseded  bool
}

func (authority *Authority) executeFallbackLocked(
	ctx context.Context,
	decision Decision,
	causes []teleop.EventID,
	reason string,
) (ApplyResult, error) {
	// Evidence and physical actuation deliberately receive independent budgets.
	// A journal adapter that consumes (or ignores) its deadline must never spend
	// the only lease window available for the higher-sequence safe command.
	decisionCtx, cancelDecision := authority.safetyContext(ctx)
	decisionID, decisionErr := authority.recordDecision(
		decisionCtx,
		decision,
		causes,
		reason,
	)
	cancelDecision()
	if decisionErr != nil {
		// A rejected parent must never poison the independent fallback chain.
		causes = authority.withDecisionInputCause(nil, decision)
	}
	executionCtx, cancelExecution := authority.safetyContext(ctx)
	defer cancelExecution()
	result, applyErr := authority.executeLocked(
		executionCtx,
		authority.safe,
		authority.safe,
		decision,
		decisionID,
		causes,
		&commandAttempt{fallback: true},
		reason,
	)
	return result, errors.Join(decisionErr, applyErr)
}

func (authority *Authority) executeLocked(
	ctx context.Context,
	requested EncodedCommand,
	applied EncodedCommand,
	decision Decision,
	decisionID EvidenceID,
	causes []teleop.EventID,
	attempt *commandAttempt,
	reason string,
) (ApplyResult, error) {
	fallback := attempt.fallback
	authority.commandSequence++
	sequence := authority.commandSequence
	result := ApplyResult{
		Decision:           cloneAuthorityDecision(decision),
		Requested:          requested.Clone(),
		Applied:            applied.Clone(),
		Fallback:           fallback,
		CommandSequence:    sequence,
		DecisionEvidenceID: decisionID,
	}

	intentCtx := ctx
	var cancelIntent context.CancelFunc
	if fallback {
		intentCtx, cancelIntent = authority.safetyContext(ctx)
	}
	intentID, intentErr := authority.commit(intentCtx, EvidenceRecord{
		Kind:            EvidenceIntent,
		CommandSequence: sequence,
		ParentID:        decisionID,
		DecisionID:      decisionID,
		Causes:          causes,
		Requested:       commandPointer(requested),
		Applied:         commandPointer(applied),
		Detail:          reason,
	})
	if cancelIntent != nil {
		cancelIntent()
	}
	result.IntentEvidenceID = intentID
	abortUnsent := func(cause error) (ApplyResult, error) {
		parent := intentID
		if parent == "" {
			parent = decisionID
		}
		abortCtx, cancelAbort := authority.safetyContext(ctx)
		defer cancelAbort()
		id, abortErr := authority.commit(abortCtx, EvidenceRecord{
			Kind: EvidenceFailure, CommandSequence: sequence, ParentID: parent,
			DecisionID: decisionID, Causes: causes, Requested: commandPointer(requested),
			Detail: "intent not transmitted", Error: errorText(cause),
		})
		if abortErr != nil {
			// Preservation also requires a durable record of the unsent intent.
			attempt.superseded = false
		}
		result.OutcomeEvidenceID = id
		return result, errors.Join(cause, abortErr)
	}
	if intentErr != nil && !fallback {
		return abortUnsent(intentErr)
	}
	if !fallback {
		// Intent durability is a FIFO barrier behind every earlier canonical input
		// event. Re-evaluate after that barrier, immediately before entering the
		// actuator boundary, so a fault processed while evidence was committing
		// cannot inherit the earlier permit decision.
		current, err := authority.checkBeforeSend(ctx, decision, attempt, false)
		if err != nil {
			result.Decision = cloneAuthorityDecision(current)
			return abortUnsent(err)
		}
	}

	clockCtx := ctx
	var cancelClock context.CancelFunc
	if fallback {
		clockCtx, cancelClock = authority.safetyContext(ctx)
	}
	// The callback can sample the clock and then block before returning.
	// Start measuring elapsed time at its earliest possible sample.
	issueStarted := time.Now()
	issuedAt, clockErr := authority.currentTime(clockCtx)
	if cancelClock != nil {
		cancelClock()
	}
	if clockErr != nil {
		if !fallback {
			return abortUnsent(errors.Join(intentErr, clockErr))
		}
		// A clock callback is outside the trusted safety core. Its failure cannot
		// prevent a best-effort Engineered Safe State with a bounded lease.
		issuedAt = time.Now().UTC()
		intentErr = errors.Join(intentErr, clockErr)
	}
	if fallback {
		// The wall-clock callback is another external seam. Only after it returns
		// (or times out and falls back to the system clock) do we start the budget
		// that bounds physical Send and Await.
		actuationCtx, cancelActuation := authority.safetyContext(ctx)
		defer cancelActuation()
		ctx = actuationCtx
	}
	// Context deadlines use the host clock. Translate the remaining budget
	// into the configured issuance clock, then cap the actual wire lease at
	// the policy grant. The predecessor only has to survive through Send.
	remaining := authority.ttl
	if deadline, ok := ctx.Deadline(); ok {
		remaining = min(remaining, time.Until(deadline))
	}
	if !attempt.grantExpiry.IsZero() {
		remaining = min(remaining, attempt.grantExpiry.Sub(issuedAt))
	}
	expiresAt := issuedAt.Add(remaining)
	envelope := ActuatorCommand{
		ControllerSession: authority.session,
		Sequence:          sequence,
		Command:           applied.Clone(),
		IssuedAt:          issuedAt,
		ExpiresAt:         expiresAt,
		TTL:               max(expiresAt.Sub(issuedAt), 0),
		Fallback:          fallback,
		Reason:            reason,
		DecisionID:        decisionID,
		IntentID:          intentID,
	}
	if envelope.TTL <= 0 {
		err := fmt.Errorf("%w: command lease expired before send", ErrActuatorTimeout)
		recordErr := authority.recordActuatorError(
			ctx,
			envelope,
			intentID,
			decisionID,
			causes,
			err,
		)
		return result, errors.Join(intentErr, recordErr)
	}
	if !fallback {
		// The configured clock is also an external callback and may have consumed
		// most of the command budget. Check once more at the last in-process point
		// before Send. A revocation after this boundary is handled by cancellation,
		// receiver sequence/expiry, and a newer fallback; software cannot make the
		// transport call and an asynchronous stop physically atomic.
		current, err := authority.checkBeforeSend(ctx, decision, attempt, true)
		if err != nil {
			result.Decision = cloneAuthorityDecision(current)
			return abortUnsent(err)
		}
		if !attempt.grantExpiry.IsZero() && authority.baseline.expired(issuedAt) {
			return abortUnsent(fmt.Errorf("%w: previous command lease expired before send", ErrCommandPolicy))
		}
	}

	sendCall := authority.liveSendCall
	awaitCall := authority.liveAwaitCall
	if fallback {
		sendCall = authority.safeSendCall
		awaitCall = authority.safeAwaitCall
	}
	// Once a send can start, the old acknowledged state is no longer a proven
	// baseline. Only a validated positive receipt can re-establish it.
	authority.baseline = acknowledgedBaseline{}
	receipt, sendErr := callActuatorSend(authority.actuator, sendCall, ctx, envelope)
	if sendErr != nil || receipt == nil {
		if sendErr == nil {
			sendErr = fmt.Errorf("%w: actuator returned nil receipt", ErrActuatorUncertain)
		}
		recordErr := authority.recordActuatorError(
			ctx,
			envelope,
			intentID,
			decisionID,
			causes,
			sendErr,
		)
		return result, errors.Join(intentErr, recordErr)
	}

	sentRecord := EvidenceRecord{
		Kind:            EvidenceSent,
		CommandSequence: sequence,
		// A fallback waits for the receiver before committing this record so
		// evidence latency cannot consume its lease. Preserve the actual issuance
		// chronology instead of letting commit time look like transmission time.
		RecordedAt: envelope.IssuedAt,
		ParentID:   intentID,
		DecisionID: decisionID,
		Causes:     causes,
		Requested:  commandPointer(requested),
		Applied:    commandPointer(applied),
		Actuator:   actuatorCommandPointer(envelope),
	}

	var (
		ack     ActuatorAcknowledgment
		ackErr  error
		sentID  EvidenceID
		sentErr error
	)
	await := func() {
		ack, ackErr = callActuatorAwait(receipt, awaitCall, ctx)
		if ackErr == nil {
			validationTime, clockErr := authority.currentTime(ctx)
			if clockErr != nil {
				ackErr = clockErr
			} else {
				ackErr = validateAcknowledgment(
					envelope,
					ack,
					validationTime,
					authority.requireAppliedAcknowledgment,
				)
			}
		}
	}
	if fallback {
		// Once a safe command has crossed Send, wait for its receipt before an
		// evidence callback can consume the remainder of its receiver lease.
		await()
	}
	sentCtx := ctx
	var cancelSent context.CancelFunc
	if fallback {
		sentCtx, cancelSent = authority.safetyContext(ctx)
	}
	sentID, sentErr = authority.commit(sentCtx, sentRecord)
	if cancelSent != nil {
		cancelSent()
	}
	if sentErr != nil && !fallback {
		recordErr := authority.recordActuatorError(ctx, envelope, intentID, decisionID, causes,
			&callbackFailure{detail: "sent evidence unavailable", cause: sentErr})
		return result, errors.Join(intentErr, recordErr)
	}
	if !fallback {
		await()
	}
	if ackErr != nil {
		recordErr := authority.recordActuatorError(
			ctx,
			envelope,
			sentID,
			decisionID,
			causes,
			ackErr,
		)
		return result, errors.Join(intentErr, sentErr, recordErr)
	}
	result.Acknowledgment = &ack
	if ack.Accepted && !ack.AppliedAt.IsZero() {
		authority.baseline = acknowledgedBaseline{command: commandPointer(applied), appliedAt: ack.AppliedAt}
		if !fallback {
			authority.baseline.expiresAt = envelope.ExpiresAt
			authority.baseline.hostDeadline = issueStarted.Add(envelope.TTL)
		}
	}

	kind := EvidenceAcknowledged
	var outcomeErr error
	if !ack.Accepted {
		kind = EvidenceRejected
		outcomeErr = fmt.Errorf("%w: %s", ErrActuatorRejected, ack.Detail)
	}
	outcomeCtx := ctx
	var cancelOutcome context.CancelFunc
	if fallback {
		outcomeCtx, cancelOutcome = authority.safetyContext(ctx)
	}
	outcomeID, evidenceErr := authority.commit(outcomeCtx, EvidenceRecord{
		Kind:            kind,
		CommandSequence: sequence,
		ParentID:        sentID,
		DecisionID:      decisionID,
		Causes:          causes,
		Requested:       commandPointer(requested),
		Applied:         commandPointer(applied),
		Actuator:        actuatorCommandPointer(envelope),
		Acknowledgment:  acknowledgmentPointer(ack),
		Error:           errorText(outcomeErr),
	})
	if cancelOutcome != nil {
		cancelOutcome()
	}
	result.OutcomeEvidenceID = outcomeID
	return result, errors.Join(intentErr, sentErr, outcomeErr, evidenceErr)
}
