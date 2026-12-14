package teleop

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// DeliveryPolicy controls what happens when a subscription cannot keep up.
type DeliveryPolicy uint8

const (
	// DeliveryLossless terminates the subscription with
	// ErrSubscriptionOverflow instead of silently losing an event.
	DeliveryLossless DeliveryPolicy = iota
	// DeliveryLatest coalesces a full queue to the newest event and accounts for
	// every discarded event in SubscriptionStats and the authoritative stream.
	DeliveryLatest
)

// SubscriptionOptions configures a bounded event subscription.
type SubscriptionOptions struct {
	Delivery DeliveryPolicy
	Buffer   int
}

// SubscriptionStats is a snapshot of subscription delivery and loss.
type SubscriptionStats struct {
	Enqueued  uint64
	Delivered uint64
	Dropped   uint64
	Buffered  int
	Closed    bool
	Err       error
}

// Subscription is a bounded, context-aware controller event stream.
type Subscription interface {
	Next(context.Context) (Event, error)
	Stats() SubscriptionStats
	Close() error
}

type eventSubscription struct {
	controller *Controller
	policy     DeliveryPolicy
	limit      int

	mu        sync.Mutex
	queue     []Event
	head      int
	size      int
	notify    chan struct{}
	closed    bool
	err       error
	enqueued  uint64
	delivered uint64
	dropped   uint64
}

func newEventSubscription(
	controller *Controller,
	policy DeliveryPolicy,
	limit int,
) *eventSubscription {
	return &eventSubscription{
		controller: controller,
		policy:     policy,
		limit:      limit,
		queue:      make([]Event, limit),
	}
}

func (s *eventSubscription) enqueue(event Event) (dropped uint64, fatal bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, false
	}
	if s.size == s.limit {
		if s.policy == DeliveryLatest {
			dropped = uint64(s.size)
			s.dropped += dropped
			for index := range s.queue {
				s.queue[index] = nil
			}
			s.head = 0
			s.size = 0
		} else {
			s.closed = true
			s.err = ErrSubscriptionOverflow
			s.dropped++
			s.broadcastLocked()
			return 1, true
		}
	}
	index := (s.head + s.size) % s.limit
	s.queue[index] = event
	s.size++
	s.enqueued++
	s.broadcastLocked()
	return dropped, false
}

func (s *eventSubscription) broadcastLocked() {
	if s.notify != nil {
		close(s.notify)
		s.notify = nil
	}
}

func (s *eventSubscription) Next(ctx context.Context) (Event, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.mu.Lock()
		if s.size > 0 {
			event := s.queue[s.head]
			s.queue[s.head] = nil
			s.head = (s.head + 1) % s.limit
			s.size--
			s.delivered++
			s.mu.Unlock()
			return event, nil
		}
		if s.closed {
			err := s.err
			if err == nil {
				err = ErrClosed
			}
			s.mu.Unlock()
			return nil, err
		}
		if s.notify == nil {
			s.notify = make(chan struct{})
		}
		notify := s.notify
		s.mu.Unlock()

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-notify:
		}
	}
}

func (s *eventSubscription) Stats() SubscriptionStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return SubscriptionStats{
		Enqueued:  s.enqueued,
		Delivered: s.delivered,
		Dropped:   s.dropped,
		Buffered:  s.size,
		Closed:    s.closed,
		Err:       s.err,
	}
}

func (s *eventSubscription) terminate(err error) {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		s.err = err
	}
	s.broadcastLocked()
	s.mu.Unlock()
}

func (s *eventSubscription) Close() error {
	s.terminate(ErrClosed)
	s.controller.removeSubscription(s)
	return nil
}

// Subscribe attaches a bounded stream and immediately replays the latched
// connection, capabilities, and latest observation events.
func (c *Controller) Subscribe(options SubscriptionOptions) (Subscription, error) {
	if options.Buffer <= 0 {
		options.Buffer = 1024
	}
	if options.Delivery != DeliveryLossless && options.Delivery != DeliveryLatest {
		return nil, fmt.Errorf("%w: unknown delivery policy %d", ErrUnsupported, options.Delivery)
	}
	subscription := newEventSubscription(c, options.Delivery, options.Buffer)

	c.subsMu.Lock()
	if c.terminalErr != nil {
		err := c.terminalErr
		c.subsMu.Unlock()
		return nil, err
	}
	c.subscribers[subscription] = struct{}{}
	latched := []Event{c.connection, c.capabilities, c.observation}
	for _, event := range latched {
		if event == nil {
			continue
		}
		dropped, overflow := subscription.enqueue(cloneEvent(event))
		if dropped != 0 {
			loss := &c.latchLoss[options.Delivery]
			loss.count += dropped
			loss.cause = event
			select {
			case c.lossReady <- struct{}{}:
			default:
			}
		}
		if overflow {
			delete(c.subscribers, subscription)
			break
		}
	}
	c.subsMu.Unlock()
	c.start()
	return subscription, nil
}

func (c *Controller) finishSubscriptions(err error) {
	c.subsMu.Lock()
	if c.terminalErr != nil {
		err = errors.Join(err, c.terminalErr)
	}
	c.terminalErr = err
	subscribers := make([]*eventSubscription, 0, len(c.subscribers))
	for subscriber := range c.subscribers {
		subscribers = append(subscribers, subscriber)
	}
	c.subscribers = make(map[*eventSubscription]struct{})
	c.subsMu.Unlock()
	for _, subscriber := range subscribers {
		subscriber.terminate(err)
	}
}

func (c *Controller) removeSubscription(subscription *eventSubscription) {
	c.subsMu.Lock()
	delete(c.subscribers, subscription)
	c.subsMu.Unlock()
}
