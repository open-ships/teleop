package teleop

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

type sinkRunner struct {
	controller *Controller
	sink       EventSink
	canonical  CanonicalEventSink
	queue      chan sinkRecord
	done       chan struct{}
	stopOnce   sync.Once

	mu  sync.Mutex
	err error
}

type sinkRecord struct {
	event     Event
	canonical CanonicalEvent
	complete  chan error
}

func newSinkRunner(controller *Controller, sink EventSink, buffer int) *sinkRunner {
	runner := &sinkRunner{
		controller: controller,
		sink:       sink,
		queue:      make(chan sinkRecord, buffer),
		done:       make(chan struct{}),
	}
	runner.canonical, _ = sink.(CanonicalEventSink)
	return runner
}

func (runner *sinkRunner) run() {
	defer close(runner.done)
	var failure error
	for record := range runner.queue {
		if failure == nil {
			failure = runner.record(record)
		}
		if record.complete != nil {
			record.complete <- failure
			close(record.complete)
		}
		if failure != nil {
			runner.mu.Lock()
			first := runner.err == nil
			if first {
				runner.err = failure
			}
			runner.mu.Unlock()
			if first {
				runner.controller.requestFatal(fmt.Errorf("record controller event: %w", failure))
			}
		}
	}
}

func (runner *sinkRunner) record(record sinkRecord) error {
	ctx, cancel := context.WithTimeout(
		runner.controller.pipelineCtx,
		runner.controller.options.callbackTimeout,
	)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		var err error
		defer func() {
			if recovered := recover(); recovered != nil {
				err = fmt.Errorf("%w: %v", ErrCallbackPanic, recovered)
			}
			result <- err
		}()
		if runner.canonical != nil {
			err = runner.canonical.RecordCanonical(ctx, record.canonical)
			return
		}
		err = runner.sink.Record(ctx, record.event)
	}()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ErrCallbackTimeout
		}
		return ErrClosed
	}
}

func (runner *sinkRunner) enqueue(record sinkRecord) error {
	runner.mu.Lock()
	err := runner.err
	runner.mu.Unlock()
	if err != nil {
		return err
	}
	select {
	case runner.queue <- record:
		return nil
	default:
		return ErrPipelineOverflow
	}
}

func (runner *sinkRunner) stop() {
	runner.stopOnce.Do(func() { close(runner.queue) })
}

func (runner *sinkRunner) Err() error {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	return runner.err
}

func (c *Controller) stopSinks(deadline time.Time) error {
	for _, sink := range c.sinks {
		sink.stop()
	}
	var result error
	for _, sink := range c.sinks {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			result = errors.Join(result, fmt.Errorf("%w: drain event sinks", ErrCallbackTimeout))
			break
		}
		timer := time.NewTimer(remaining)
		select {
		case <-sink.done:
		case <-timer.C:
			result = errors.Join(result, fmt.Errorf("%w: drain event sinks", ErrCallbackTimeout))
			return result
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		result = errors.Join(result, sink.Err())
	}
	return result
}

func (c *Controller) enqueueSinks(event Event) error {
	_, err := c.admitSinkRecords(event, false)
	return err
}

// recordSinks admits event to every sink and waits for every callback. Sink
// callbacks remain bounded by the controller callback timeout.
func (c *Controller) recordSinks(event Event) error {
	completions, err := c.admitSinkRecords(event, true)
	var result error
	result = errors.Join(result, err)
	for _, completion := range completions {
		result = errors.Join(result, <-completion)
	}
	return result
}

func (c *Controller) admitSinkRecords(
	event Event,
	synchronous bool,
) ([]<-chan error, error) {
	var (
		canonical    CanonicalEvent
		hasCanonical bool
	)
	for _, sink := range c.sinks {
		if sink.canonical != nil {
			frozen, err := FreezeEvent(event)
			if err != nil {
				return nil, err
			}
			canonical = frozen
			hasCanonical = true
			break
		}
	}

	completions := make([]<-chan error, 0, len(c.sinks))
	var result error
	for _, sink := range c.sinks {
		record := sinkRecord{}
		if sink.canonical != nil {
			if !hasCanonical {
				return completions, fmt.Errorf("%w: canonical sink without frozen event", ErrInvalidState)
			}
			record.canonical = canonical
		} else {
			record.event = cloneEvent(event)
		}
		if synchronous {
			record.complete = make(chan error, 1)
		}
		if err := sink.enqueue(record); err != nil {
			result = errors.Join(result, err)
			continue
		}
		if record.complete != nil {
			completions = append(completions, record.complete)
		}
	}
	return completions, result
}
