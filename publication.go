package teleop

import (
	"errors"
	"fmt"
	"slices"
)

func (c *Controller) publish(event Event) error {
	if event == nil {
		return nil
	}
	if err := c.dispatch(event, true); err != nil {
		return err
	}
	return c.processStages([]Event{event}, 0)
}

// publishWithCommit admits event to the evidence pipeline, applies commit,
// exposes the event, and then runs processors in that order. Callers use it
// when externally readable state must never get ahead of authoritative event
// admission.
func (c *Controller) publishWithCommit(event Event, commit func()) error {
	if event == nil {
		return nil
	}
	if err := c.dispatchWithMode(
		event,
		true,
		c.options.synchronousAudit,
		commit,
	); err != nil {
		return err
	}
	return c.processStages([]Event{event}, 0)
}

// publishSynchronous waits for the sink callback barrier for event before
// exposing it to subscribers or processors. Per-sink FIFO ordering means that
// every event admitted before event has also crossed that sink's callback
// boundary when this returns successfully.
func (c *Controller) publishSynchronous(event Event) error {
	if event == nil {
		return nil
	}
	if err := c.dispatchSynchronous(event, true); err != nil {
		return err
	}
	if err := c.processStages([]Event{event}, 0); err != nil {
		return errors.Join(ErrCommandPublicationUncertain, err)
	}
	return nil
}

func (c *Controller) publishTerminal(event Event) {
	if event == nil || !c.dispatchTerminal(event) {
		return
	}
	visible := []Event{event}
	for index, processor := range c.options.processors {
		if c.processorDisabled[index] {
			continue
		}
		stageInputs := slices.Clone(visible)
		var derived []Event
		failed := false
		for _, input := range stageInputs {
			output, err := c.callProcessor(processor, input)
			if err != nil {
				c.processorDisabled[index] = true
				c.addTerminalError(err)
				failed = true
				break
			}
			derived = append(derived, output...)
		}
		if failed {
			continue
		}
		for _, output := range derived {
			if output == nil {
				continue
			}
			if !c.dispatchTerminal(output) {
				c.processorDisabled[index] = true
				break
			}
			visible = append(visible, output)
		}
	}
}

func (c *Controller) dispatchTerminal(event Event) bool {
	panicked, err := c.dispatchGuarded(event, false)
	// Keep delivering neutralization to healthy stages and subscribers even
	// if a sink is full. Close must still report the missing evidence.
	c.addTerminalError(err)
	return !panicked
}

func (c *Controller) dispatch(event Event, failFast bool) error {
	return c.dispatchWithMode(
		event,
		failFast,
		c.options.synchronousAudit,
		nil,
	)
}

func (c *Controller) dispatchSynchronous(event Event, failFast bool) error {
	return c.dispatchWithMode(event, failFast, true, nil)
}

func (c *Controller) dispatchWithMode(
	event Event,
	failFast bool,
	synchronous bool,
	commit func(),
) error {
	kind := event.Kind()
	id := event.Header().ID
	identityErr := c.validateNextPublished(id)
	if identityErr != nil && failFast {
		return identityErr
	}

	var dispatchErr error
	if synchronous {
		dispatchErr = c.recordSinks(event, id)
	} else {
		dispatchErr = c.enqueueSinks(event, id)
	}
	if dispatchErr != nil && failFast {
		// An authoritative sink that cannot accept the event invalidates the
		// live path. Do not expose an activity to subscribers when the evidence
		// pipeline has already reported that it cannot retain it.
		return dispatchErr
	}
	if commit != nil {
		commit()
	}

	// Advance the contiguous prefix before subscribers can observe the event.
	// This makes a command causally valid exactly when its caller can have
	// received the event ID, while retaining only one counter per stream.
	if identityErr == nil {
		identityErr = c.markPublished(id)
		if identityErr != nil && failFast {
			return identityErr
		}
	}

	// Only built-in events can become latches. Their owned copies can be
	// replayed by Subscribe without calling extension code under subsMu.
	var latch Event
	switch event.(type) {
	case ConnectionEvent, *ConnectionEvent, CapabilitiesEvent, *CapabilitiesEvent, ObservationEvent, *ObservationEvent:
		latch = cloneEvent(event)
	}
	c.subsMu.Lock()
	if latch != nil {
		switch kind {
		case EventConnection:
			c.connection = latch
		case EventCapabilities:
			c.capabilities = latch
		case EventObservation:
			c.observation = latch
		}
	}
	subscribers := make([]*eventSubscription, 0, len(c.subscribers))
	for subscriber := range c.subscribers {
		subscribers = append(subscribers, subscriber)
	}
	c.subsMu.Unlock()

	var latestDropped, losslessDropped uint64
	overflowed := make([]*eventSubscription, 0)
	for _, subscriber := range subscribers {
		lost, overflow := subscriber.enqueue(cloneEvent(event))
		if overflow {
			losslessDropped += lost
			overflowed = append(overflowed, subscriber)
		} else {
			latestDropped += lost
		}
	}
	if len(overflowed) > 0 {
		c.subsMu.Lock()
		for _, subscriber := range overflowed {
			delete(c.subscribers, subscriber)
		}
		c.subsMu.Unlock()
	}
	if identityErr != nil || dispatchErr != nil {
		return errors.Join(dispatchErr, identityErr)
	}
	if latestDropped > 0 {
		dispatchErr = c.recordSubscriptionGap(event, latestDropped, "DeliveryLatest coalesced a full queue")
	}
	if losslessDropped > 0 {
		dispatchErr = errors.Join(dispatchErr,
			c.recordSubscriptionGap(event, losslessDropped, "DeliveryLossless subscription overflowed"))
	}
	return dispatchErr
}

type subscriptionLoss struct {
	count uint64
	cause Event
}

// Only the run loop allocates delivery IDs. Concurrent late subscribers
// coalesce into one counter per policy, citing the latest triggering latch.
func (c *Controller) flushLatchLoss() error {
	c.subsMu.Lock()
	losses := c.latchLoss
	clear(c.latchLoss[:])
	c.subsMu.Unlock()
	for policy, loss := range losses {
		if loss.count == 0 {
			continue
		}
		reason := "DeliveryLossless overflowed during initial replay"
		if DeliveryPolicy(policy) == DeliveryLatest {
			reason = "DeliveryLatest coalesced during initial replay"
		}
		if err := c.recordSubscriptionGap(loss.cause, loss.count, reason); err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) recordSubscriptionGap(
	cause Event,
	dropped uint64,
	reason string,
) error {
	now := c.clock.Now()
	event := GapEvent{
		// Delivery diagnostics use their own stream. A processor may reserve
		// several input identities before the controller dispatches them; inserting
		// a subscription gap into that reserved input range would break its
		// contiguous publication order.
		Meta:    c.nextHeaderAt("delivery", now, now, 0, []EventID{cause.Header().ID}, true),
		Source:  "subscription",
		Dropped: dropped,
		Reason:  reason,
	}
	if err := c.validateNextPublished(event.Meta.ID); err != nil {
		return err
	}
	id := event.Meta.ID
	var err error
	if c.options.synchronousAudit {
		err = c.recordSinks(event, id)
	} else {
		err = c.enqueueSinks(event, id)
	}
	if err != nil {
		return err
	}
	return c.markPublished(event.Meta.ID)
}

func (c *Controller) validateNextPublished(id EventID) error {
	if id.Session != c.session {
		return fmt.Errorf(
			"%w: event session %s does not match controller session %s",
			ErrInvalidState,
			id.Session,
			c.session,
		)
	}
	c.publishedMu.RLock()
	want := c.published.Expected(id.Stream)
	c.publishedMu.RUnlock()
	if id.Stream == "" || id.Sequence == 0 {
		return fmt.Errorf("%w: invalid event ID", ErrInvalidState)
	}
	if want == 0 {
		return fmt.Errorf(
			"%w: event stream limit %d reached or stream %q exhausted",
			ErrInvalidState,
			MaxEventStreamsPerSession,
			id.Stream,
		)
	}
	if id.Sequence != want {
		return fmt.Errorf(
			"%w: stream %q sequence %d follows %d",
			ErrInvalidState,
			id.Stream,
			id.Sequence,
			want-1,
		)
	}
	return nil
}

func (c *Controller) markPublished(id EventID) error {
	c.publishedMu.Lock()
	defer c.publishedMu.Unlock()
	if id.Session != c.session || !c.published.Advance(id.Stream, id.Sequence) {
		return fmt.Errorf(
			"%w: event %s does not extend the published stream prefix",
			ErrInvalidState,
			id,
		)
	}
	return nil
}
