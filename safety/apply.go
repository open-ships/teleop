package safety

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/open-ships/teleop"
)

// Apply is the sole safe command-application path. It owns Guard evaluation,
// durable decision and intent recording, actuator sequencing and expiry,
// acknowledgement, outcome evidence, fallback, and loop heartbeat.
func (authority *Authority) Apply(
	ctx context.Context,
	request ApplyRequest,
) (ApplyResult, error) {
	if err := validContext(ctx); err != nil {
		return ApplyResult{}, err
	}
	requested, err := encodeCommand(request.Intent)
	if err != nil {
		failureDetail := boundedFailureDetail(
			fmt.Sprintf("invalid command intent %q", request.Intent.Name),
			err,
		)
		if acquireErr := authority.acquireSafety(ctx); acquireErr != nil {
			return ApplyResult{}, errors.Join(err, acquireErr)
		}
		defer authority.release()
		// Invalid input must not become a back door around lifecycle state. In
		// particular, Close is terminal: even a malformed later request may not
		// cause another actuator transmission.
		if readyErr := authority.requireReady(); readyErr != nil {
			return ApplyResult{}, errors.Join(err, readyErr)
		}
		authority.inhibit(failureDetail)
		fallback, fallbackErr := authority.executeFallbackLocked(
			ctx,
			Decision{State: StateSafe, Reasons: []Reason{ReasonOperator}},
			nil,
			failureDetail,
		)
		return fallback, errors.Join(err, fallbackErr)
	}
	request.Causes = slices.Clone(request.Causes)

	if err := authority.acquire(ctx); err != nil {
		return ApplyResult{Requested: requested}, err
	}
	defer authority.release()

	opCtx, cancel, decision, activeID, err := authority.beginApply(ctx)
	if err != nil {
		return ApplyResult{Requested: requested}, err
	}
	defer func() {
		cancel()
		authority.endApply(activeID)
	}()
	// Only the owning Controller has the contiguous publication index.
	// Custom low-level sources still validate their causes at evidence admission.
	if controller, ok := authority.source.(*teleop.Controller); ok && len(request.Causes) > 0 {
		if causeErr := controller.ValidateCommandCauses(request.Causes); causeErr != nil {
			authority.markActiveFallback(activeID)
			const detail = "application supplied an unpublished command cause"
			authority.inhibit(detail)
			trusted := authority.withDecisionInputCause(nil, decision)
			evidenceCtx, cancelEvidence := authority.safetyContext(ctx)
			_, recordErr := authority.commit(evidenceCtx, EvidenceRecord{
				Kind: EvidenceRejected, Requested: commandPointer(requested),
				Causes: trusted, RejectedCauses: request.Causes, Error: detail,
			})
			cancelEvidence()
			fallback, fallbackErr := authority.executeFallbackLocked(ctx, Decision{State: StateSafe, Reasons: []Reason{ReasonOperator}}, trusted, detail)
			fallback.Requested = requested
			return fallback, errors.Join(causeErr, recordErr, fallbackErr)
		}
	}
	request.Causes = authority.withDecisionInputCause(request.Causes, decision)

	var policyDecision *PolicyDecision
	if decision.Permit && authority.policy != nil {
		value, remaining, policyErr := authority.evaluatePolicy(opCtx, requested, decision)
		policyDecision = &value
		if policyErr != nil {
			authority.markActiveFallback(activeID)
			authority.inhibit("command policy refused intent")
			// Retain the exact refused command and grant independently of a
			// cancelled evaluation. Evidence failure never suppresses fallback.
			evidenceCtx, cancelEvidence := authority.safetyContext(ctx)
			_, evidenceErr := authority.recordPolicyDecision(evidenceCtx, decision, request.Causes, requested, value, "command policy refused intent")
			cancelEvidence()
			fallback, fallbackErr := authority.executeFallbackLocked(ctx, Decision{State: StateSafe, Reasons: []Reason{ReasonOperator}}, request.Causes, "command policy refused intent")
			fallback.Requested, fallback.Policy = requested, policyDecision
			return fallback, errors.Join(ErrCommandPolicy, policyErr, evidenceErr, fallbackErr)
		}
		limitedCtx, cancelPolicy := context.WithTimeout(opCtx, remaining)
		defer cancelPolicy()
		opCtx = limitedCtx
	}
	var decisionID EvidenceID
	var decisionErr error
	if policyDecision != nil {
		decisionID, decisionErr = authority.recordPolicyDecision(opCtx, decision, request.Causes, requested, *policyDecision, request.Detail)
	} else {
		decisionID, decisionErr = authority.recordDecision(opCtx, decision, request.Causes, request.Detail)
	}
	if decisionErr != nil {
		authority.markActiveFallback(activeID)
		authority.inhibit("decision evidence unavailable")
		fallback, fallbackErr := authority.executeFallbackLocked(
			ctx,
			decision,
			authority.withDecisionInputCause(nil, decision),
			"decision evidence unavailable",
		)
		fallback.Requested = requested
		fallback.Policy = policyDecision
		return fallback, errors.Join(decisionErr, fallbackErr)
	}

	selected := requested
	fallback := !decision.Permit
	reason := request.Detail
	if fallback {
		selected = authority.safe.Clone()
		reason = decisionReason(decision)
	}
	attempt := commandAttempt{fallback: fallback}
	if policyDecision != nil {
		attempt.grantExpiry = policyDecision.ExpiresAt
	}
	result, applyErr := authority.executeLocked(
		opCtx,
		requested,
		selected,
		decision,
		decisionID,
		request.Causes,
		&attempt,
		reason,
	)
	result.Policy = policyDecision

	if fallback {
		if applyErr != nil {
			authority.inhibit("engineered safe state failed")
		} else {
			authority.stateMu.Lock()
			authority.guard.Heartbeat()
			authority.stateMu.Unlock()
		}
		return result, applyErr
	}
	return authority.finishLive(ctx, activeID, decision, request.Causes, result, applyErr, attempt)
}

// finishLive serializes final validation and heartbeat with stop requests.
// Once Send may have started, loss of authority always requires a fresh arm,
// even if the higher-sequence fallback is acknowledged.
func (authority *Authority) finishLive(
	ctx context.Context, activeID uint64, decision Decision, causes []teleop.EventID,
	result ApplyResult, applyErr error, attempt commandAttempt,
) (ApplyResult, error) {
	authority.stateMu.Lock()
	current := authority.guard.Evaluate()
	changed := !sameDecisionInput(decision, current)
	if applyErr == nil && !changed {
		authority.guard.Heartbeat()
		authority.stateMu.Unlock()
		return result, nil
	}
	reason := "requested command outcome uncertain"
	if applyErr == nil {
		reason = "authority changed after actuator acknowledgement"
	} else if changed {
		reason = "authority changed during command application"
	}
	if changed {
		applyErr = errors.Join(ErrAuthorityRevoked, applyErr)
	}

	// Only our own preflight can prove non-transmission. An adapter's
	// errors.Is implementation or wrapped sentinel cannot grant this exception.
	preserve := attempt.superseded && authority.active == activeID && !authority.activeSending && ordinaryInputDecision(current)
	if !preserve {
		authority.guard.Disarm(reason)
	}
	authority.stateMu.Unlock()
	authority.markActiveFallback(activeID)
	if changed {
		decision = current
		causes = authority.withDecisionInputCause(causes, current)
	}
	safe, err := authority.executeFallbackLocked(ctx, decision, causes, reason)
	result.FallbackSequence = safe.CommandSequence
	result.FallbackAcknowledged = safe.Acknowledgment != nil && safe.Acknowledgment.Accepted
	if preserve {
		if err != nil || !result.FallbackAcknowledged {
			authority.inhibit("superseded intent fallback failed")
		} else {
			authority.stateMu.Lock()
			authority.guard.Heartbeat()
			authority.stateMu.Unlock()
		}
	}
	return result, errors.Join(applyErr, err)
}

func (authority *Authority) beginApply(
	ctx context.Context,
) (context.Context, context.CancelFunc, Decision, uint64, error) {
	authority.stateMu.Lock()
	defer authority.stateMu.Unlock()
	if authority.closed {
		return nil, nil, Decision{}, 0, ErrAuthorityClosed
	}
	if !authority.bound || authority.source == nil {
		return nil, nil, Decision{}, 0, ErrAuthorityUnbound
	}
	opCtx, cancel := authority.commandContext(ctx)
	authority.activeID++
	id := authority.activeID
	decision := authority.guard.Evaluate()
	authority.active = id
	authority.activeLive = decision.Permit
	authority.activeSending = false
	authority.activeInput = cloneAuthorityDecision(decision)
	authority.activeCancel = cancel
	return opCtx, cancel, decision, id, nil
}

func (authority *Authority) endApply(id uint64) {
	authority.stateMu.Lock()
	if authority.active == id {
		authority.active = 0
		authority.activeLive = false
		authority.activeSending = false
		authority.activeInput = Decision{}
		authority.activeCancel = nil
	}
	authority.stateMu.Unlock()
}

func (authority *Authority) markActiveFallback(id uint64) {
	authority.stateMu.Lock()
	if authority.active == id {
		authority.activeLive = false
		authority.activeInput = Decision{}
	}
	authority.stateMu.Unlock()
}

func (authority *Authority) cancelLiveApplyIfDecisionChanged() {
	authority.stateMu.Lock()
	defer authority.stateMu.Unlock()
	if !authority.activeLive || authority.activeCancel == nil {
		return
	}
	current := authority.guard.Evaluate()
	if sameDecisionInput(authority.activeInput, current) {
		return
	}
	if !authority.activeSending && ordinaryInputDecision(current) {
		// Finish the bounded evidence callback, then reject the superseded intent
		// at preflight. Canceling this callback would manufacture an evidence
		// failure from an ordinary release or newer observation. Faults and stops
		// still cancel immediately, and receiver lease expiry remains independent.
		return
	}
	// Cancel only the requested-command phase. Apply switches to an independent
	// safety context before its higher-sequence fallback, so an input fault or a
	// newer observation can never cancel the safe command it caused.
	authority.activeLive = false
	authority.activeInput = Decision{}
	authority.activeCancel()
}

func ordinaryInputDecision(decision Decision) bool {
	return decision.Permit || (decision.State == StateArmed && onlyDeadManEngagement(decision.Reasons))
}

// checkBeforeSend preserves strict input causality. It marks the last preflight
// under the same mutex used by input cancellation; after that point any failed
// operation is conservatively treated as possibly transmitted.
func (authority *Authority) checkBeforeSend(ctx context.Context, expected Decision, attempt *commandAttempt, sending bool) (Decision, error) {
	authority.stateMu.Lock()
	defer authority.stateMu.Unlock()
	current := authority.guard.Evaluate()
	if err := ctx.Err(); err != nil {
		return current, errors.Join(ErrAuthorityRevoked, err)
	}
	if !sameDecisionInput(expected, current) {
		if authority.activeLive && !authority.activeSending && ordinaryInputDecision(current) {
			attempt.superseded = true
			return current, errors.Join(ErrAuthorityRevoked, ErrIntentSuperseded)
		}
		return current, ErrAuthorityRevoked
	}
	if sending {
		authority.activeSending = true
	}
	return current, nil
}
