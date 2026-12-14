package teleop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

func (c *Controller) processStages(inputs []Event, start int) error {
	visible := slices.Clone(inputs)
	for index := start; index < len(c.options.processors); index++ {
		if c.processorDisabled[index] {
			continue
		}
		processor := c.options.processors[index]
		stageInputs := slices.Clone(visible)
		derived := make([]Event, 0, len(stageInputs))
		for _, input := range stageInputs {
			output, err := c.callProcessor(processor, input)
			if err != nil {
				c.processorDisabled[index] = true
				return err
			}
			derived = append(derived, output...)
		}
		for _, output := range derived {
			if output == nil {
				continue
			}
			if panicked, err := c.dispatchGuarded(output, true); err != nil {
				if panicked {
					c.processorDisabled[index] = true
				}
				return err
			}
			visible = append(visible, output)
		}
	}
	return nil
}

func (c *Controller) advanceProcessor(index int, processor Processor, now time.Time) error {
	if c.processorDisabled[index] {
		return nil
	}
	var (
		derived []Event
		err     error
	)
	if contextual, ok := processor.(ContextAdvancingProcessor); ok {
		derived, err = callGuarded(c, func(ctx context.Context) ([]Event, error) {
			return contextual.AdvanceContext(ctx, c, now)
		})
	} else if advancing, ok := processor.(AdvancingProcessor); ok {
		derived, err = callGuarded(c, func(context.Context) ([]Event, error) {
			return advancing.Advance(now), nil
		})
	} else {
		return nil
	}
	if err != nil {
		c.processorDisabled[index] = true
		return err
	}
	for _, event := range derived {
		if event == nil {
			continue
		}
		if panicked, err := c.dispatchGuarded(event, true); err != nil {
			if panicked {
				c.processorDisabled[index] = true
			}
			return err
		}
	}
	return c.processStages(derived, index+1)
}

func (c *Controller) dispatchGuarded(
	event Event,
	failFast bool,
) (panicked bool, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: processor event: %v", ErrCallbackPanic, recovered)
			panicked = true
		}
	}()
	return false, c.dispatch(event, failFast)
}

func (c *Controller) callProcessor(processor Processor, event Event) ([]Event, error) {
	return callGuarded(c, func(ctx context.Context) ([]Event, error) {
		if contextual, ok := processor.(ContextProcessor); ok {
			return contextual.ProcessContext(ctx, c, cloneEvent(event))
		}
		return processor.Process(cloneEvent(event)), nil
	})
}

func callGuarded(
	c *Controller,
	callback func(context.Context) ([]Event, error),
) (events []Event, err error) {
	ctx, cancel := context.WithTimeout(c.pipelineCtx, c.options.callbackTimeout)
	defer cancel()
	result := make(chan struct {
		events []Event
		err    error
	}, 1)
	go func() {
		var outcome struct {
			events []Event
			err    error
		}
		defer func() {
			if recovered := recover(); recovered != nil {
				outcome.err = fmt.Errorf("%w: %v", ErrCallbackPanic, recovered)
			}
			result <- outcome
		}()
		outcome.events, outcome.err = callback(ctx)
	}()
	select {
	case outcome := <-result:
		return outcome.events, outcome.err
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, ErrCallbackTimeout
		}
		return nil, ErrClosed
	}
}
