package teleop

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-ships/teleop/internal/eventorder"
)

// StateMeta describes the freshness and lifecycle of Snapshot.
type StateMeta struct {
	ObservedAt  time.Time
	ReceivedAt  time.Time
	PublishedAt time.Time

	// ReceivedMonotonic is the session-relative monotonic reading taken when
	// the latest observation arrived. Enforce a command timeout against this
	// and Controller.Monotonic rather than against ReceivedAt: a wall-clock
	// step can make stale input appear fresh.
	ReceivedMonotonic time.Duration

	Sequence  uint64
	Connected bool
	Stale     bool
	Synthetic bool
	// Invalid reports that the latest physical observation contained a
	// non-finite or out-of-range analog value. The canonical state is neutral
	// when this is true; callers must not treat that neutralization as a valid
	// operator command.
	Invalid bool

	// LastStateChangeMonotonic is the session-relative time at which the
	// canonical state last changed. It is intentionally distinct from transport
	// health: a steady operator command may leave this value unchanged while a
	// polling backend continues checking its documented connection seam.
	LastStateChangeMonotonic time.Duration
	// LastTransportCheckMonotonic is the most recent transport evidence accepted
	// by the controller: either a delivered observation or a completed
	// source-level connection check. TransportCheckSequence distinguishes a valid
	// zero reading at session start from a source that has never checked in.
	LastTransportCheckMonotonic time.Duration
	TransportCheckSequence      uint64
	// TransportSilenceVerifiable is true only when the source supplies independent
	// periodic checks at its documented OS/framework seam even when state is
	// unchanged. It does not imply a fresh physical-device or radio response.
	// When false, elapsed silence is explicitly unverifiable.
	TransportSilenceVerifiable bool

	// IndependentCheckSequence is the source's completed health-check generation.
	// Zero means no independent check. Input reports never advance these fields.
	IndependentCheckSequence uint64
	// LastIndependentCheckMonotonic can be negative when a source performed
	// its initial check just before the controller session began.
	LastIndependentCheckMonotonic time.Duration
}

// TransportHealth is an InputSource Adapter's latest independently sampled
// connection evidence at that adapter's documented OS/framework seam.
// Sequence must increase after every completed check; CheckedAt records when it
// completed. A zero sequence means no check has completed. Connected=false with
// a nonzero sequence means the source could not affirm connection at that seam
// (and is a confirmed disconnect when SilenceVerifiable is true), not proof
// about a physical radio path beyond what the operating-system API tested.
type TransportHealth struct {
	Sequence          uint64
	CheckedAt         time.Time
	Connected         bool
	SilenceVerifiable bool
}

// TransportHealthSource is the optional liveness seam implemented by an
// InputSource Adapter that can check transport health independently of state
// changes. TransportHealth must be safe for concurrent use with Read and must
// not block. The source must document exactly which OS/framework condition it
// freshly checks. Change-driven adapters may omit it, making silence explicitly
// unverifiable without requiring duplicate observations in the audit stream.
type TransportHealthSource interface {
	TransportHealth() TransportHealth
}

// GameController is an open controller session. Implementations are created by
// a Provider; the zero value is not usable.
type GameController interface {
	Descriptor() Descriptor
	Capabilities() Capabilities
	Snapshot() State
	SnapshotWithMeta() (State, StateMeta)
	Subscribe(SubscriptionOptions) (Subscription, error)
	SetRumble(context.Context, Rumble) error
	RecordCommand(context.Context, Command) error
	Session() SessionID
	Done() <-chan struct{}
	Err() error
	Close() error
}

const (
	defaultIngestBuffer    = 512
	defaultSinkBuffer      = 2048
	defaultCallbackTimeout = 2 * time.Second
	defaultShutdownTimeout = time.Second
	advanceInterval        = 25 * time.Millisecond
)

// Controller implements one open, normalized, loss-accounted controller
// session.
type Controller struct {
	source     InputSource
	descriptor Descriptor
	options    controllerOptions
	session    SessionID
	clock      Clock

	sourceCtx    context.Context
	cancelSource context.CancelFunc
	pipelineCtx  context.Context
	cancelPipe   context.CancelFunc

	startOnce       sync.Once
	closeOnce       sync.Once
	sourceCloseOnce sync.Once
	done            chan struct{}
	ingest          chan sourceResult
	admittingInput  atomic.Bool
	external        chan commandRequest
	fatal           chan error

	// commandMu closes admission atomically with terminal queue draining. A
	// successful send while commandAccepting is true is therefore either handled
	// by the run loop or observed by drainCommands; it cannot land after the
	// terminal drain. commandSpace wakes synchronous callers when a queue slot is
	// released without making asynchronous RecordCommand block.
	commandMu        sync.Mutex
	commandAccepting bool
	commandSpace     chan struct{}
	commandClosed    chan struct{}

	// clocks detects wall-clock steps. Only the run loop may call observe;
	// since is read-only and safe from any goroutine.
	clocks *clockMonitor

	stateMu sync.RWMutex
	state   State
	meta    StateMeta

	eventMu   sync.Mutex
	allocated eventorder.HighWater

	// published tracks one contiguous high-water mark per stream. Keeping this
	// distinct from allocated matters: NewHeader allocates identities, while a
	// command cause becomes valid only after the corresponding event is admitted.
	publishedMu sync.RWMutex
	published   eventorder.HighWater

	subsMu       sync.Mutex
	subscribers  map[*eventSubscription]struct{}
	terminalErr  error
	latchLoss    [DeliveryLatest + 1]subscriptionLoss
	lossReady    chan struct{}
	connection   Event
	capabilities Event
	observation  Event

	sourceCloseMu  sync.Mutex
	sourceCloseErr error
	sourceClosed   chan struct{}
	rumbleMu       sync.Mutex

	sinks []*sinkRunner

	processorDisabled []bool
	lastLiveness      time.Time
	startedAt         time.Time
	healthSource      TransportHealthSource
}

type sourceResult struct {
	observation Observation
	receivedAt  time.Time
	err         error
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }
func (systemClock) NewTicker(interval time.Duration) Ticker {
	return systemTicker{Ticker: time.NewTicker(interval)}
}

type systemTicker struct{ *time.Ticker }

func (ticker systemTicker) C() <-chan time.Time { return ticker.Ticker.C }

// NewController opens the lifecycle around source and starts ingest
// immediately. An attached audit sink therefore records the session even when
// the caller never takes a snapshot or subscribes.
func NewController(source InputSource, options ...OpenOption) (*Controller, error) {
	if source == nil {
		return nil, fmt.Errorf("%w: nil input source", ErrUnavailable)
	}
	configured := controllerOptions{
		context:         context.Background(),
		clock:           systemClock{},
		ingestBuffer:    defaultIngestBuffer,
		sinkBuffer:      defaultSinkBuffer,
		callbackTimeout: defaultCallbackTimeout,
		shutdownTimeout: defaultShutdownTimeout,
	}
	for _, option := range options {
		if option != nil {
			option(&configured)
		}
	}
	if configured.context == nil {
		configured.context = context.Background()
	}
	if configured.clock == nil {
		configured.clock = systemClock{}
	}
	descriptor := source.Descriptor().Clone()
	if _, ok := source.(RumbleSource); !ok {
		descriptor.Capability.Rumble = false
	}
	sourceCtx, cancelSource := context.WithCancel(configured.context)
	pipelineCtx, cancelPipe := context.WithCancel(context.Background())
	controller := &Controller{
		source:           source,
		descriptor:       descriptor,
		options:          configured,
		clock:            configured.clock,
		sourceCtx:        sourceCtx,
		cancelSource:     cancelSource,
		pipelineCtx:      pipelineCtx,
		cancelPipe:       cancelPipe,
		done:             make(chan struct{}),
		ingest:           make(chan sourceResult, configured.ingestBuffer),
		external:         make(chan commandRequest, configured.ingestBuffer),
		fatal:            make(chan error, len(configured.sinks)+2),
		commandAccepting: true,
		commandClosed:    make(chan struct{}),
		clocks: newClockMonitor(
			configured.clock.Now(),
			configured.clockStepThreshold,
		),
		lossReady:    make(chan struct{}, 1),
		subscribers:  make(map[*eventSubscription]struct{}),
		allocated:    eventorder.New(MaxEventStreamsPerSession),
		published:    eventorder.New(MaxEventStreamsPerSession),
		sourceClosed: make(chan struct{}),
		processorDisabled: make(
			[]bool,
			len(configured.processors),
		),
	}
	if healthSource, ok := source.(TransportHealthSource); ok {
		controller.healthSource = healthSource
	}
	if _, err := rand.Read(controller.session[:]); err != nil {
		cancelSource()
		cancelPipe()
		_ = source.Close()
		return nil, fmt.Errorf("create controller session: %w", err)
	}
	for index, sink := range configured.sinks {
		runner := newSinkRunner(controller, index, sink, configured.sinkBuffer)
		controller.sinks = append(controller.sinks, runner)
		go runner.run()
	}
	if !configured.deferredStart {
		controller.start()
	}
	return controller, nil
}

func (c *Controller) start() {
	c.startOnce.Do(func() { go c.run() })
}

// Descriptor returns an isolated copy of the open device descriptor.
func (c *Controller) Descriptor() Descriptor { return c.descriptor.Clone() }

// Capabilities returns an isolated copy of the device capabilities.
func (c *Controller) Capabilities() Capabilities {
	return c.descriptor.Capability.Clone()
}

// Session returns the cryptographically random identity of this open session.
func (c *Controller) Session() SessionID { return c.session }

// Done closes after terminal disconnect and bounded sink/source cleanup has
// either completed or produced a terminal timeout error.
func (c *Controller) Done() <-chan struct{} { return c.done }

// Err returns the terminal controller error after Done closes, or nil while
// the controller is active.
func (c *Controller) Err() error {
	c.subsMu.Lock()
	defer c.subsMu.Unlock()
	return c.terminalErr
}

// Snapshot returns the latest state. On stale input or disconnect it returns a
// synthesized neutral state.
func (c *Controller) Snapshot() State {
	state, _ := c.SnapshotWithMeta()
	return state
}

// SnapshotWithMeta returns the state and enough timing information to enforce
// a dead-man policy without relying on event delivery.
func (c *Controller) SnapshotWithMeta() (State, StateMeta) {
	c.start()
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.state.Clone(), c.meta
}

func (c *Controller) run() {
	defer close(c.done)
	defer c.cancelPipe()
	defer func() {
		if recovered := recover(); recovered != nil {
			c.terminate(fmt.Errorf("%w: controller pipeline: %v", ErrCallbackPanic, recovered))
		}
	}()
	go c.readLoop()

	now := c.clock.Now()
	c.startedAt = now
	connection := ConnectionEvent{
		Meta:       c.nextHeaderAt("input", now, now, 0, nil, false),
		State:      Connected,
		Descriptor: c.Descriptor(),
	}
	if err := c.publishWithCommit(connection, func() {
		c.stateMu.Lock()
		c.meta.Connected = true
		c.meta.PublishedAt = connection.Meta.PublishedAt
		c.stateMu.Unlock()
	}); err != nil {
		c.terminate(err)
		return
	}
	if err := c.publish(CapabilitiesEvent{
		Meta:         c.nextHeaderAt("input", now, now, 0, nil, false),
		Capabilities: c.Capabilities(),
	}); err != nil {
		c.terminate(err)
		return
	}
	var ticker Ticker
	tickInterval := c.tickInterval()
	if tickInterval > 0 {
		ticker = c.clock.NewTicker(tickInterval)
		defer ticker.Stop()
	}
	var ticks <-chan time.Time
	if ticker != nil {
		ticks = ticker.C()
	}

	for {
		select {
		case result := <-c.ingest:
			if result.err != nil {
				c.terminate(normalizeSourceError(result.err, c.sourceCtx.Err() != nil))
				return
			}
			if err := c.handleObservation(result.observation, result.receivedAt); err != nil {
				c.terminate(err)
				return
			}
		case request := <-c.external:
			c.signalCommandSpace()
			if err := c.handleCommand(request); err != nil {
				c.terminate(err)
				return
			}
		case <-c.lossReady:
			if err := c.flushLatchLoss(); err != nil {
				c.terminate(err)
				return
			}
		case err := <-c.fatal:
			c.terminate(err)
			return
		case now := <-ticks:
			if err := c.onTick(now); err != nil {
				c.terminate(err)
				return
			}
		case <-c.sourceCtx.Done():
			c.terminate(ErrClosed)
			return
		}
	}
}

func (c *Controller) readLoop() {
	defer func() {
		if recovered := recover(); recovered != nil {
			c.requestFatal(fmt.Errorf("%w: input source read: %v", ErrCallbackPanic, recovered))
		}
	}()
	for {
		observation, err := c.source.Read(c.sourceCtx)
		// Include the window between capturing receipt time and enqueue.
		// A timer must see either this flag or the buffered sample.
		c.admittingInput.Store(true)
		result := sourceResult{
			observation: observation,
			receivedAt:  c.clock.Now(),
			err:         err,
		}
		if c.options.replayBackpressure {
			select {
			case c.ingest <- result:
			case <-c.sourceCtx.Done():
				return
			}
		} else {
			select {
			case c.ingest <- result:
			case <-c.sourceCtx.Done():
				return
			default:
				c.requestFatal(ErrPipelineOverflow)
				return
			}
		}
		c.admittingInput.Store(false)
		if err != nil {
			return
		}
	}
}

func (c *Controller) handleObservation(observation Observation, receivedAt time.Time) error {
	if err := c.checkClock(receivedAt); err != nil {
		return err
	}
	if observation.ObservedAt.IsZero() {
		observation.ObservedAt = receivedAt
	}
	state, invalid := sanitizeState(observation.State)
	if invalid {
		invalid := ErrorEvent{
			Meta: c.nextHeaderAt(
				"input",
				observation.ObservedAt,
				receivedAt,
				observation.DeviceTimestamp,
				nil,
				true,
			),
			Message: ErrInvalidState.Error() + ": invalid analog observation was neutralized in full",
			Err:     ErrInvalidState,
		}
		if err := c.publish(invalid); err != nil {
			return err
		}
	}
	if observation.Gap != nil {
		if err := c.publish(GapEvent{
			Meta: c.nextHeaderAt(
				"input",
				observation.ObservedAt,
				receivedAt,
				observation.DeviceTimestamp,
				nil,
				false,
			),
			Source:  c.descriptor.Backend,
			Dropped: observation.Gap.Dropped,
			Reason:  observation.Gap.Reason,
		}); err != nil {
			return err
		}
	}

	c.stateMu.RLock()
	previous := c.state.Clone()
	previousMeta := c.meta
	c.stateMu.RUnlock()

	observationEvent := ObservationEvent{
		Meta: c.nextHeaderAt(
			"input",
			observation.ObservedAt,
			receivedAt,
			observation.DeviceTimestamp,
			nil,
			invalid,
		),
		Native:   observation.Native.clone(),
		Previous: previous,
		Current:  state,
	}

	// Commit state and metadata atomically only after every authoritative sink
	// has accepted the corresponding observation. This prevents Snapshot from
	// exposing a control state that the evidence pipeline already rejected.
	lastStateChange := previousMeta.LastStateChangeMonotonic
	if previousMeta.Sequence == 0 || !reflect.DeepEqual(previous, state) {
		lastStateChange = observationEvent.Meta.ReceivedMonotonic
	}
	nextMeta := StateMeta{
		ObservedAt:                    observation.ObservedAt,
		ReceivedAt:                    receivedAt,
		PublishedAt:                   observationEvent.Meta.PublishedAt,
		ReceivedMonotonic:             observationEvent.Meta.ReceivedMonotonic,
		Sequence:                      observationEvent.Meta.ID.Sequence,
		Connected:                     true,
		Synthetic:                     invalid,
		Invalid:                       invalid,
		LastStateChangeMonotonic:      lastStateChange,
		LastTransportCheckMonotonic:   max(previousMeta.LastTransportCheckMonotonic, observationEvent.Meta.ReceivedMonotonic),
		TransportCheckSequence:        previousMeta.TransportCheckSequence + 1,
		TransportSilenceVerifiable:    previousMeta.TransportSilenceVerifiable,
		IndependentCheckSequence:      previousMeta.IndependentCheckSequence,
		LastIndependentCheckMonotonic: previousMeta.LastIndependentCheckMonotonic,
	}
	if err := c.publishWithCommit(observationEvent, func() {
		c.stateMu.Lock()
		c.state = state.Clone()
		c.meta = nextMeta
		c.stateMu.Unlock()
	}); err != nil {
		return err
	}
	cause := []EventID{observationEvent.Meta.ID}
	for _, event := range diffEvents(previous, state, func() Header {
		return c.nextHeaderAt(
			"input",
			observation.ObservedAt,
			receivedAt,
			observation.DeviceTimestamp,
			cause,
			invalid,
		)
	}) {
		if err := c.publish(event); err != nil {
			return err
		}
	}

	return nil
}

func (c *Controller) onTick(now time.Time) error {
	if err := c.checkClock(now); err != nil {
		return err
	}
	if err := c.refreshTransportHealth(); err != nil {
		return err
	}
	c.stateMu.RLock()
	meta := c.meta
	c.stateMu.RUnlock()
	if meta.ReceivedAt.IsZero() {
		meta.ReceivedAt = c.startedAt
	}
	age := max(now.Sub(meta.ReceivedAt), 0)
	stale := c.options.staleAfter > 0 && age >= c.options.staleAfter
	if stale && !meta.Stale && c.options.neutralizeOnStale {
		if err := c.neutralize(now, "input stale"); err != nil {
			return err
		}
	}
	if c.options.livenessInterval > 0 &&
		(c.lastLiveness.IsZero() || now.Sub(c.lastLiveness) >= c.options.livenessInterval) {
		status := LivenessHealthy
		if stale {
			status = LivenessStale
		}
		var transportAge time.Duration
		if meta.TransportCheckSequence > 0 {
			transportAge = max(
				c.clocks.since(now)-meta.LastTransportCheckMonotonic,
				0,
			)
		}
		if err := c.publish(LivenessEvent{
			Meta:                          c.nextHeaderAt("input", now, now, 0, nil, true),
			State:                         status,
			LastObserved:                  meta.ObservedAt,
			LastReceived:                  meta.ReceivedAt,
			Age:                           age,
			LastStateChangeMonotonic:      meta.LastStateChangeMonotonic,
			TransportCheckSequence:        meta.TransportCheckSequence,
			LastTransportCheckMonotonic:   meta.LastTransportCheckMonotonic,
			TransportAge:                  transportAge,
			TransportSilenceVerifiable:    meta.TransportSilenceVerifiable,
			IndependentCheckSequence:      meta.IndependentCheckSequence,
			LastIndependentCheckMonotonic: meta.LastIndependentCheckMonotonic,
		}); err != nil {
			return err
		}
		c.lastLiveness = now
	}
	c.stateMu.Lock()
	c.meta.Stale = stale
	c.stateMu.Unlock()

	for index, processor := range c.options.processors {
		if err := c.advanceProcessor(index, processor, now); err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) neutralize(now time.Time, reason string) error {
	c.stateMu.RLock()
	previous := c.state.Clone()
	c.stateMu.RUnlock()

	observation := ObservationEvent{
		Meta: c.nextHeaderAt("input", now, now, 0, nil, true),
		Native: NativeInput{
			Format: "teleop.synthetic." + reason,
		},
		Previous: previous,
		Current:  State{},
	}
	if err := c.publishWithCommit(observation, func() {
		c.stateMu.Lock()
		c.state = State{}
		c.meta.Stale = true
		c.meta.Synthetic = true
		c.meta.PublishedAt = observation.Meta.PublishedAt
		c.meta.Sequence = observation.Meta.ID.Sequence
		c.stateMu.Unlock()
	}); err != nil {
		return err
	}
	cause := []EventID{observation.Meta.ID}
	for _, event := range diffEvents(previous, State{}, func() Header {
		return c.nextHeaderAt("input", now, now, 0, cause, true)
	}) {
		if err := c.publish(event); err != nil {
			return err
		}
	}
	return nil
}

// neutralizeTerminal guarantees canonical safety events first. Terminal
// processing skips failed stages, lets healthy stages close active state, and
// never lets one failed sink suppress subscriber delivery.
func (c *Controller) neutralizeTerminal(now time.Time, reason string) {
	c.stateMu.Lock()
	previous := c.state.Clone()
	c.state = State{}
	c.meta.Stale = true
	c.meta.Synthetic = true
	c.stateMu.Unlock()

	observation := ObservationEvent{
		Meta: c.nextHeaderAt("input", now, now, 0, nil, true),
		Native: NativeInput{
			Format: "teleop.synthetic." + reason,
		},
		Previous: previous,
		Current:  State{},
	}
	c.publishTerminal(observation)
	cause := []EventID{observation.Meta.ID}
	for _, event := range diffEvents(previous, State{}, func() Header {
		return c.nextHeaderAt("input", now, now, 0, cause, true)
	}) {
		c.publishTerminal(event)
	}
	c.stateMu.Lock()
	c.meta.PublishedAt = observation.Meta.PublishedAt
	c.meta.Sequence = observation.Meta.ID.Sequence
	c.stateMu.Unlock()
}

func (c *Controller) terminate(err error) {
	if err == nil {
		err = ErrDisconnected
	}
	c.closeCommandAdmission()
	// Publish commands the application already handed over. RecordCommand
	// reports success once a command is queued, so discarding the queue here
	// would silently drop a command from the record after telling the caller
	// it was accepted. They are published before the terminal neutral state so
	// the log keeps them in the order they were issued.
	c.drainCommands()

	now := c.clock.Now()
	c.neutralizeTerminal(now, "disconnect")

	if !errors.Is(err, ErrClosed) && !errors.Is(err, ErrDisconnected) && !errors.Is(err, io.EOF) {
		c.publishTerminal(ErrorEvent{
			Meta:    c.nextHeaderAt("input", now, now, 0, nil, true),
			Message: err.Error(),
			Err:     err,
		})
	}
	reason := err.Error()
	c.stateMu.Lock()
	c.meta.Connected = false
	c.meta.Stale = true
	c.meta.Synthetic = true
	c.meta.PublishedAt = now
	c.stateMu.Unlock()
	c.publishTerminal(ConnectionEvent{
		Meta:       c.nextHeaderAt("input", now, now, 0, nil, true),
		State:      Disconnected,
		Reason:     reason,
		Descriptor: c.Descriptor(),
	})

	c.cancelSource()
	go c.closeSource()
	c.finishSubscriptions(err)
	c.addTerminalError(c.flushLatchLoss())
	deadline := time.Now().Add(c.options.shutdownTimeout)
	c.addTerminalError(c.stopSinks(deadline))
	c.addTerminalError(c.waitSourceClose(deadline))
}

func normalizeSourceError(err error, closing bool) error {
	if closing || errors.Is(err, context.Canceled) || errors.Is(err, ErrClosed) {
		return ErrClosed
	}
	if errors.Is(err, io.EOF) || errors.Is(err, ErrDisconnected) {
		return ErrDisconnected
	}
	return errors.Join(ErrDisconnected, err)
}

func (c *Controller) tickInterval() time.Duration {
	interval := time.Duration(0)
	if c.healthSource != nil {
		interval = advanceInterval
	}
	if c.options.livenessInterval > 0 {
		if interval == 0 || c.options.livenessInterval < interval {
			interval = c.options.livenessInterval
		}
	}
	if c.options.staleAfter > 0 &&
		(interval == 0 || c.options.staleAfter < interval) {
		interval = c.options.staleAfter
	}
	for _, processor := range c.options.processors {
		_, contextual := processor.(ContextAdvancingProcessor)
		_, legacy := processor.(AdvancingProcessor)
		if (contextual || legacy) && (interval == 0 || advanceInterval < interval) {
			interval = advanceInterval
		}
	}
	return interval
}

func (c *Controller) nextHeaderAt(
	stream string,
	observedAt time.Time,
	receivedAt time.Time,
	deviceTimestamp int64,
	causes []EventID,
	synthetic bool,
) Header {
	c.eventMu.Lock()
	sequence := c.allocated.Expected(stream)
	if sequence != 0 && !c.allocated.Advance(stream, sequence) {
		sequence = 0
	}
	c.eventMu.Unlock()
	if receivedAt.IsZero() {
		receivedAt = c.clock.Now()
	}
	publishedAt := c.clock.Now()
	return Header{
		ID: EventID{
			Session:  c.session,
			Stream:   stream,
			Sequence: sequence,
		},
		DeviceID:          c.descriptor.ID,
		ObservedAt:        observedAt,
		ReceivedAt:        receivedAt,
		PublishedAt:       publishedAt,
		Monotonic:         c.clocks.since(publishedAt),
		ReceivedMonotonic: c.clocks.since(receivedAt),
		DeviceTimestamp:   deviceTimestamp,
		Causes:            slices.Clone(causes),
		Synthetic:         synthetic,
	}
}

// checkClock publishes a ClockEvent when the host wall clock has stepped
// relative to the monotonic clock. Callers must be the run loop: clockMonitor
// state is not concurrency safe.
func (c *Controller) checkClock(now time.Time) error {
	sample := c.clocks.observe(now)
	if !sample.Stepped {
		return nil
	}
	return c.publish(ClockEvent{
		Meta:   c.nextHeaderAt("input", now, now, 0, nil, true),
		Step:   sample.Step,
		Steps:  c.clocks.stepCount(),
		Reason: "host wall clock stepped relative to monotonic clock",
	})
}

// NewHeader implements ProcessingContext.
func (c *Controller) NewHeader(
	stream string,
	observedAt time.Time,
	deviceTimestamp int64,
	causes ...EventID,
) Header {
	if stream == "" {
		stream = "derived"
	}
	return c.nextHeaderAt(
		stream,
		observedAt,
		c.clock.Now(),
		deviceTimestamp,
		causes,
		false,
	)
}

// Now implements ProcessingContext.
func (c *Controller) Now() time.Time { return c.clock.Now() }

// Monotonic returns the controller's current session-relative monotonic
// reading. Subtracting StateMeta.ReceivedMonotonic from it yields an input age
// that a wall-clock adjustment cannot falsify, which is the measurement a
// command timeout must be built on.
func (c *Controller) Monotonic() time.Duration {
	return c.clocks.since(c.clock.Now())
}

func (c *Controller) requestFatal(err error) {
	if err == nil {
		return
	}
	select {
	case c.fatal <- err:
	default:
	}
}

func (c *Controller) addTerminalError(err error) {
	if err == nil {
		return
	}
	c.subsMu.Lock()
	c.terminalErr = errors.Join(c.terminalErr, err)
	c.subsMu.Unlock()
}

func (c *Controller) closeSource() {
	c.sourceCloseOnce.Do(func() {
		err := func() (err error) {
			defer func() {
				if recovered := recover(); recovered != nil {
					err = fmt.Errorf("%w: input source close: %v", ErrCallbackPanic, recovered)
				}
			}()
			return c.source.Close()
		}()
		c.sourceCloseMu.Lock()
		c.sourceCloseErr = err
		c.sourceCloseMu.Unlock()
		close(c.sourceClosed)
	})
}

func (c *Controller) waitSourceClose(deadline time.Time) error {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return fmt.Errorf("%w: close input source", ErrCallbackTimeout)
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-c.sourceClosed:
		c.sourceCloseMu.Lock()
		defer c.sourceCloseMu.Unlock()
		return c.sourceCloseErr
	case <-timer.C:
		return fmt.Errorf("%w: close input source", ErrCallbackTimeout)
	}
}

// Close requests a neutralizing disconnect and waits for bounded cleanup. It
// returns the terminal pipeline or source-close error when one occurred.
func (c *Controller) Close() error {
	c.closeOnce.Do(func() {
		c.start()
		c.cancelSource()
		go c.closeSource()
	})
	timer := time.NewTimer(c.options.callbackTimeout + c.options.shutdownTimeout)
	defer timer.Stop()
	select {
	case <-c.done:
	case <-timer.C:
		return ErrCallbackTimeout
	}

	err := c.Err()
	if err != nil && err != ErrClosed {
		return err
	}
	return nil
}

// InputMonotonic returns the time to which a processor may advance gesture
// recognition during AdvanceContext. While input is pending it stops at the
// last committed receipt. Watchdogs and safety deadlines must use Monotonic.
func (c *Controller) InputMonotonic() time.Duration {
	// Sample time first. Any input received after the pending check will
	// then be at least this recent. The run loop owns dequeue while advancing.
	now := c.Monotonic()
	if c.admittingInput.Load() || len(c.ingest) > 0 {
		c.stateMu.RLock()
		now = min(now, c.meta.ReceivedMonotonic)
		c.stateMu.RUnlock()
	}
	return now
}

func sanitizeState(state State) (State, bool) {
	state = state.Clone()
	invalid := false
	validate := func(value, minimum, maximum float32) {
		if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
			invalid = true
			return
		}
		if value < minimum || value > maximum {
			invalid = true
		}
	}
	validate(state.LeftStick.X, -1, 1)
	validate(state.LeftStick.Y, -1, 1)
	validate(state.RightStick.X, -1, 1)
	validate(state.RightStick.Y, -1, 1)
	validate(state.LeftTrigger, 0, 1)
	validate(state.RightTrigger, 0, 1)
	for id, pressed := range state.Buttons.Extensions {
		if !pressed {
			delete(state.Buttons.Extensions, id)
		}
	}
	if invalid {
		return State{}, true
	}
	return state, false
}
