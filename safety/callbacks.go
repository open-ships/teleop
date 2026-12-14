package safety

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/open-ships/teleop"
)

func (authority *Authority) currentTime(ctx context.Context) (time.Time, error) {
	if ctx == nil {
		return time.Time{}, fmt.Errorf("%w: nil clock context", ErrAuthorityClock)
	}
	if err := ctx.Err(); err != nil {
		return time.Time{}, errors.Join(ErrAuthorityClock, err)
	}
	if err := acquireCallbackGateContext(ctx, authority.clockCall); err != nil {
		return time.Time{}, errors.Join(ErrAuthorityClock, err)
	}
	type outcome struct {
		now time.Time
		err error
	}
	result := make(chan outcome, 1)
	go func() {
		value := outcome{}
		defer func() {
			if recovered := recover(); recovered != nil {
				value.now = time.Time{}
				value.err = errors.Join(
					ErrAuthorityClock,
					teleop.ErrCallbackPanic,
					errors.New("clock callback panic"),
				)
			}
			releaseCallbackGate(authority.clockCall)
			result <- value
		}()
		value.now = authority.now().UTC()
		if value.now.IsZero() {
			value.err = fmt.Errorf("%w: clock returned zero time", ErrAuthorityClock)
		}
	}()
	select {
	case value := <-result:
		return value.now, value.err
	case <-ctx.Done():
		return time.Time{}, errors.Join(ErrAuthorityClock, ctx.Err())
	}
}

func callEvidenceCommit(
	evidence Evidence,
	gate chan struct{},
	ctx context.Context,
	record EvidenceRecord,
) (EvidenceID, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !acquireCallbackGate(gate) {
		return "", fmt.Errorf(
			"%w: prior evidence callback is still outstanding",
			ErrEvidence,
		)
	}
	type outcome struct {
		id  EvidenceID
		err error
	}
	result := make(chan outcome, 1)
	// The buffered handoff lets Authority honor ctx even if a defective adapter
	// ignores it. The gate bounds a stranded worker to one; later evidence calls
	// fail immediately so a safety fallback can continue without another leak.
	go func() {
		value := outcome{}
		defer func() {
			if recovered := recover(); recovered != nil {
				value.id = ""
				value.err = errors.Join(
					ErrEvidence,
					teleop.ErrCallbackPanic,
					errors.New("evidence adapter panic"),
				)
			}
			releaseCallbackGate(gate)
			result <- value
		}()
		value.id, value.err = evidence.Commit(ctx, record.Clone())
		if value.err != nil {
			value.err = &callbackFailure{detail: "evidence commit failed", cause: value.err}
		}
	}()
	select {
	case value := <-result:
		return value.id, value.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func callActuatorSend(
	actuator Actuator,
	gate chan struct{},
	ctx context.Context,
	command ActuatorCommand,
) (ActuatorReceipt, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !acquireCallbackGate(gate) {
		return nil, fmt.Errorf(
			"%w: prior actuator send is still outstanding",
			ErrActuatorUncertain,
		)
	}
	type outcome struct {
		receipt ActuatorReceipt
		err     error
	}
	result := make(chan outcome, 1)
	// Requested and fallback sends use separate one-worker gates: one uncertain
	// live send cannot suppress its newer safe fallback, while repeated failures
	// cannot grow an unbounded set of abandoned workers.
	go func() {
		value := outcome{}
		defer func() {
			if recovered := recover(); recovered != nil {
				value.receipt = nil
				value.err = errors.Join(
					ErrActuatorUncertain,
					teleop.ErrCallbackPanic,
					errors.New("actuator send panic"),
				)
			}
			releaseCallbackGate(gate)
			result <- value
		}()
		value.receipt, value.err = actuator.Send(ctx, command.Clone())
		value.err = actuatorCallbackError("actuator send failed", value.err)
	}()
	select {
	case value := <-result:
		return value.receipt, value.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func callActuatorAwait(
	receipt ActuatorReceipt,
	gate chan struct{},
	ctx context.Context,
) (ActuatorAcknowledgment, error) {
	if err := ctx.Err(); err != nil {
		return ActuatorAcknowledgment{}, err
	}
	if !acquireCallbackGate(gate) {
		return ActuatorAcknowledgment{}, fmt.Errorf(
			"%w: prior actuator receipt wait is still outstanding",
			ErrActuatorUncertain,
		)
	}
	type outcome struct {
		ack ActuatorAcknowledgment
		err error
	}
	result := make(chan outcome, 1)
	go func() {
		value := outcome{}
		defer func() {
			if recovered := recover(); recovered != nil {
				value.ack = ActuatorAcknowledgment{}
				value.err = errors.Join(
					ErrActuatorUncertain,
					teleop.ErrCallbackPanic,
					errors.New("actuator receipt panic"),
				)
			}
			releaseCallbackGate(gate)
			result <- value
		}()
		value.ack, value.err = receipt.Await(ctx)
		value.err = actuatorCallbackError("actuator receipt failed", value.err)
	}()
	select {
	case value := <-result:
		return value.ack, value.err
	case <-ctx.Done():
		return ActuatorAcknowledgment{}, ctx.Err()
	}
}

func newCallbackGate() chan struct{} {
	gate := make(chan struct{}, 1)
	gate <- struct{}{}
	return gate
}

func acquireCallbackGate(gate chan struct{}) bool {
	select {
	case <-gate:
		return true
	default:
		return false
	}
}

func acquireCallbackGateContext(ctx context.Context, gate chan struct{}) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-gate:
		return nil
	}
}

func releaseCallbackGate(gate chan struct{}) { gate <- struct{}{} }

// callbackFailure retains the original error for errors.Is and errors.As
// callers. Recording a failure or formatting a joined result must never
// call an adapter's arbitrary Error method on the fallback path.
type callbackFailure struct {
	detail   string
	cause    error
	timedOut bool
}

func (e *callbackFailure) Error() string { return e.detail }
func (e *callbackFailure) Unwrap() error { return e.cause }

func actuatorCallbackError(detail string, err error) error {
	if err == nil {
		return nil
	}
	// A wrapped deadline may have a user-defined Is or Unwrap method.
	// Classify it under the same deadline and gate as Send or Await.
	return &callbackFailure{detail: detail, cause: err,
		timedOut: errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrActuatorTimeout)}
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return safeErrorText(err)
}

func boundedFailureDetail(prefix string, err error) string {
	const maximumRunes = 1024
	detail := prefix
	if err != nil {
		detail += ": " + safeErrorText(err)
	}
	runes := []rune(detail)
	if len(runes) <= maximumRunes {
		return detail
	}
	return string(runes[:maximumRunes-1]) + "…"
}

func safeErrorText(err error) (result string) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result = fmt.Sprintf("error text panic: %v", recovered)
		}
	}()
	return err.Error()
}
