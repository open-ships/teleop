package teleop

import (
	"fmt"
	"time"
)

// IndependentTransportAge returns the age of the last completed, verifiable
// source check on the same session clock as now. A pre-session check retains
// its actual age. Missing, future and unrepresentable samples are invalid.
func (m StateMeta) IndependentTransportAge(now time.Duration) (time.Duration, bool) {
	if !m.TransportSilenceVerifiable || m.IndependentCheckSequence == 0 || now < 0 {
		return 0, false
	}
	age := now - m.LastIndependentCheckMonotonic
	return age, age >= 0
}

// Sample the source outside the state lock. The clock must be read after the
// callback, since a completed check can be newer than a queued ticker value.
func (c *Controller) refreshTransportHealth() error {
	if c.healthSource == nil {
		return nil
	}
	health, err := readTransportHealth(c.healthSource)
	if err != nil {
		return err
	}
	now := c.clock.Now()

	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	m := &c.meta
	if health.Sequence < m.IndependentCheckSequence {
		return fmt.Errorf("%w: transport health sequence regressed from %d to %d", ErrInvalidState, m.IndependentCheckSequence, health.Sequence)
	}
	if health.Sequence > 0 && !health.Connected {
		m.Connected = false
		m.TransportSilenceVerifiable = false
		return ErrDisconnected
	}
	if health.Sequence == m.IndependentCheckSequence {
		// Losing the capability takes effect immediately. Regaining it
		// requires a new completed check, even if the adapter toggles a flag.
		m.TransportSilenceVerifiable = m.TransportSilenceVerifiable && health.SilenceVerifiable
		return nil
	}
	if health.CheckedAt.IsZero() || health.CheckedAt.After(now) {
		return fmt.Errorf("%w: transport health sequence %d has a missing or future check time", ErrInvalidState, health.Sequence)
	}
	checked := c.clocks.since(health.CheckedAt)
	if m.IndependentCheckSequence > 0 && checked < m.LastIndependentCheckMonotonic {
		return fmt.Errorf("%w: transport health time regressed from %s to %s", ErrInvalidState, m.LastIndependentCheckMonotonic, checked)
	}
	m.IndependentCheckSequence = health.Sequence
	m.LastIndependentCheckMonotonic = checked
	m.TransportSilenceVerifiable = health.SilenceVerifiable
	m.TransportCheckSequence++
	m.LastTransportCheckMonotonic = max(m.LastTransportCheckMonotonic, checked)
	return nil
}

func readTransportHealth(source TransportHealthSource) (health TransportHealth, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: transport health: %v", ErrCallbackPanic, recovered)
		}
	}()
	return source.TransportHealth(), nil
}
