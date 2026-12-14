package assured

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/audit"
	"github.com/open-ships/teleop/safety"
)

// Assured Session errors are intentionally distinguishable so operators can
// surface a missing guarantee rather than presenting a generic open failure.
var (
	ErrInvalidConfig         = errors.New("teleop/assured: invalid configuration")
	ErrAuditGrade            = errors.New("teleop/assured: exact backend audit stream required")
	ErrTransportUnverifiable = errors.New("teleop/assured: transport silence is unverifiable")
	ErrControllerContract    = errors.New("teleop/assured: controller lacks assured-session contract")
	ErrEvidenceNotDurable    = errors.New("teleop/assured: evidence is not locally durable")
	ErrSessionClosed         = errors.New("teleop/assured: session closed")
)

// ProvenanceConfigKey is reserved for the normalized Assured Session control
// profile injected into Provenance.Config. Callers must not supply this key.
const ProvenanceConfigKey = "teleop.assured.v1"

type assuredProvenanceProfile struct {
	// The v1 wire spelling is retained for existing incident tooling. It records
	// the effective strict profile for both Config.Safety and legacy Maritime.
	Maritime   assuredSafetyProfile    `json:"maritime"`
	Authority  assuredAuthorityProfile `json:"authority"`
	Evidence   assuredEvidenceProfile  `json:"evidence"`
	Processors []string                `json:"processors,omitempty"`
}

type assuredSafetyProfile struct {
	CommandTimeout      time.Duration    `json:"command_timeout_ns"`
	TransportTimeout    time.Duration    `json:"transport_timeout_ns"`
	DeadMan             teleop.ControlID `json:"dead_man"`
	DeadManReactuation  time.Duration    `json:"dead_man_reactuation_ns"`
	LoopWatchdog        time.Duration    `json:"loop_watchdog_ns"`
	ArmStickTolerance   float32          `json:"arm_stick_tolerance"`
	ArmTriggerTolerance float32          `json:"arm_trigger_tolerance"`
}

type assuredAuthorityProfile struct {
	PolicyType                   string             `json:"policy_type"`
	EngineeredSafeState          assuredSafeCommand `json:"engineered_safe_state"`
	CommandTTL                   time.Duration      `json:"command_ttl_ns"`
	RequireAppliedAcknowledgment bool               `json:"require_applied_acknowledgment"`
	ClockSource                  string             `json:"clock_source"`
}

type assuredSafeCommand struct {
	Name    string          `json:"name"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

type assuredEvidenceProfile struct {
	FlushEveryEvent     bool          `json:"flush_every_event"`
	SynchronousAudit    bool          `json:"synchronous_audit"`
	PipelineAttestation bool          `json:"pipeline_attestation"`
	RequiredWitness     bool          `json:"required_witness"`
	CheckpointInterval  time.Duration `json:"checkpoint_interval_ns"`
	CheckpointEvery     uint64        `json:"checkpoint_every"`
	WitnessTimeout      time.Duration `json:"witness_timeout_ns"`
	ShutdownTimeout     time.Duration `json:"shutdown_timeout_ns"`
	LivenessInterval    time.Duration `json:"liveness_interval_ns"`
}

// Config contains the guarantees required to create an Assured Session.
// Resources in Config are owned by the returned Session once controller open
// begins; startup rollback closes the Recorder and EvidenceStore in the same
// order as normal shutdown.
//
// An Assured Session deliberately has no permissive defaults. In particular,
// it requires an Ed25519 signer, an external Anchor in a separate custody
// domain, required application/operator provenance fields, a strict Guard,
// a receiver-enforced actuator lease, and sync-capable local evidence.
type Config struct {
	// EvidenceStore is the sync-capable local journal. Signer authenticates its
	// tree heads; Anchor must publish those heads in a separate custody domain.
	EvidenceStore EvidenceStore
	Signer        crypto.Signer
	Anchor        audit.Anchor
	// Provenance must identify the application/version, operator,
	// authorization, and application control configuration. Assured reserves
	// ProvenanceConfigKey and injects its normalized effective control profile.
	Provenance audit.Provenance

	// Safety is the validated, domain-neutral strict interlock profile.
	// Set either Safety or legacy Maritime, never both. Values are not merged.
	Safety safety.StrictConfig
	// Maritime is the original spelling of Safety. Its guarantees are identical.
	//
	// Deprecated: use Safety.
	Maritime safety.StrictConfig
	// Authority supplies the application-defined safe command and receiver
	// lease; Actuator is the sole system-under-control output adapter.
	Authority safety.AuthorityConfig
	Actuator  safety.Actuator
	// Processors run after Safety Authority and in the given order (for example,
	// gestures then actions). Instances must be non-nil pointers. Their exact
	// identities and order are sealed; application configuration must retain
	// their effective bindings and thresholds in Provenance.Config.
	Processors []teleop.Processor

	// CheckpointInterval controls how often locally durable evidence is signed
	// and offered to the external witness while the recorder is healthy.
	// CheckpointEvery additionally limits the nominal lag by event volume; zero
	// selects audit's conservative default. Neither is an outage-time bound.
	CheckpointInterval time.Duration
	CheckpointEvery    uint64
	// WitnessTimeout bounds each Anchor call and startup witness wait.
	WitnessTimeout time.Duration
	// ShutdownTimeout bounds Authority safe-state work and controller drain.
	// Recorder finalization still waits for each already-bounded Anchor call and
	// for the configured writer, Sync, and signer callbacks so the EvidenceStore
	// is never closed underneath a footer write. Those latter interfaces have no
	// cancellation contract; deployments needing a hard bound must supervise
	// them out of process.
	ShutdownTimeout time.Duration
}

// Session is a single fail-closed controller session. It intentionally does
// not expose the underlying Controller, Guard, Recorder, or output adapters;
// doing so would create paths around durable evidence and safety authority.
type Session struct {
	controller *teleop.Controller
	authority  *safety.Authority
	recorder   *audit.Recorder
	store      EvidenceStore
	bridge     *evidenceBridge

	publicKey       ed25519.PublicKey
	witnessTimeout  time.Duration
	shutdownTimeout time.Duration

	stateMu sync.Mutex
	closing bool

	outputMu     sync.Mutex
	cancelRumble context.CancelFunc // stateMu protects the current operation

	closeOnce sync.Once
	closeDone chan struct{}
	closeErr  error
}

// ID exposes the immutable session identity for independently issued operator
// grants. It grants no access to the controller or output adapter.
func (session *Session) ID() teleop.SessionID { return session.authority.Session() }

// OpenSource opens source with the Recorder and Authority processor attached
// before ingest starts. Exact-backend audit delivery and independently
// verifiable transport health are mandatory. ctx bounds startup; the returned
// Session owns its lifetime through Close, including evidenced safe shutdown.
func OpenSource(
	ctx context.Context,
	source teleop.InputSource,
	config Config,
) (*Session, error) {
	if source == nil || nilInterface(source) {
		return nil, fmt.Errorf("%w: nil input source", ErrInvalidConfig)
	}
	prepared, err := prepareConfig(config)
	if err != nil {
		return nil, err
	}
	config = prepared
	descriptor, descriptorErr := sourceDescriptor(source)
	if descriptorErr != nil {
		return nil, descriptorErr
	}
	if err := validateDescriptor(descriptor); err != nil {
		return nil, err
	}
	if _, ok := source.(teleop.TransportHealthSource); !ok {
		return nil, ErrTransportUnverifiable
	}
	return open(ctx, config, func(required []teleop.OpenOption) (teleop.GameController, error) {
		controller, err := openInputSource(source, required)
		return controller, err
	})
}

// OpenProvider opens id through provider without exposing the resulting raw
// controller. The provider must return the concrete *teleop.Controller created
// with the supplied options; wrappers cannot prove that Assured's recorder,
// processor, clock, and synchronous barriers are the ones serving the Session.
// ctx bounds startup; use Session.Close for the returned session's lifetime.
func OpenProvider(
	ctx context.Context,
	provider teleop.Provider,
	id teleop.DeviceID,
	config Config,
) (*Session, error) {
	if provider == nil || nilInterface(provider) {
		return nil, fmt.Errorf("%w: nil provider", ErrInvalidConfig)
	}
	if id == "" {
		return nil, fmt.Errorf("%w: empty device ID", ErrInvalidConfig)
	}
	prepared, err := prepareConfig(config)
	if err != nil {
		return nil, err
	}
	config = prepared
	return open(ctx, config, func(required []teleop.OpenOption) (teleop.GameController, error) {
		return provider.Open(ctx, id, required...)
	})
}

type controllerOpener func([]teleop.OpenOption) (teleop.GameController, error)

func open(
	ctx context.Context,
	config Config,
	opener controllerOpener,
) (*Session, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil open context", ErrInvalidConfig)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	checkpointEvery := config.CheckpointEvery
	if checkpointEvery == 0 {
		checkpointEvery = audit.DefaultCheckpointEvery
	}
	recorder := audit.NewRecorder(
		config.EvidenceStore,
		audit.WithFlushEveryEvent(true),
		audit.WithSigner(config.Signer),
		audit.WithProvenance(config.Provenance),
		audit.WithAnchor(config.Anchor),
		audit.WithRequiredWitness(true),
		audit.WithAnchorTimeout(config.WitnessTimeout),
		audit.WithCheckpoints(config.CheckpointInterval, checkpointEvery),
	)
	bridge := &evidenceBridge{recorder: recorder}
	guard, err := safety.NewStrict(config.Safety)
	if err != nil {
		return nil, errors.Join(err, closeUnopened(config.EvidenceStore, recorder))
	}
	authority, err := safety.NewAuthorityWithGuard(
		config.Authority,
		guard,
		bridge,
		config.Actuator,
	)
	if err != nil {
		return nil, errors.Join(err, closeUnopened(config.EvidenceStore, recorder))
	}

	livenessInterval := assuredLivenessInterval(config.Safety)
	processor := authority.Processor()
	processors := append([]teleop.Processor{processor}, config.Processors...)
	attestation, err := teleop.NewPipelineAttestation(teleop.PipelineRequirements{
		AuditSinks:       []teleop.EventSink{recorder},
		Processors:       processors,
		SynchronousAudit: true,
		LivenessInterval: livenessInterval,
		ShutdownTimeout:  config.ShutdownTimeout,
	})
	if err != nil {
		return nil, errors.Join(err, closeUnopened(config.EvidenceStore, recorder))
	}
	required := []teleop.OpenOption{
		teleop.WithAuditSink(recorder),
		teleop.WithSynchronousAudit(),
		teleop.WithProcessor(processor),
		// Persist periodic independent transport evidence even when controller
		// state is steady. Assured fixes this interval from the validated
		// transport timeout so it cannot be disabled or weakened by callers.
		teleop.WithLiveness(livenessInterval, 0),
		teleop.WithShutdownTimeout(config.ShutdownTimeout),
		// Providers commonly bind their Open context to controller lifetime.
		// Assured owns ordered shutdown itself; explicitly select the lifetime
		// required by the seal instead of relying on provider defaults.
		teleop.WithContext(context.Background()),
	}
	for _, additional := range config.Processors {
		required = append(required, teleop.WithProcessor(additional))
	}
	// The seal must remain last; all configured processors participate.
	required = append(required, attestation.Option())
	opened, openErr := callControllerOpener(opener, required)
	if openErr != nil {
		return nil, errors.Join(openErr, closeUnopened(config.EvidenceStore, recorder))
	}
	if opened == nil || nilInterface(opened) {
		err = fmt.Errorf("%w: provider returned nil controller", ErrControllerContract)
		closeErr := closeOpened(ctx, config, authority, nil, recorder, config.EvidenceStore)
		return nil, errors.Join(err, closeErr)
	}
	controller, ok := opened.(*teleop.Controller)
	if !ok {
		err = ErrControllerContract
		closeErr := closeOpened(ctx, config, authority, opened, recorder, config.EvidenceStore)
		return nil, errors.Join(err, closeErr)
	}
	if attestErr := controller.AttestPipeline(attestation); attestErr != nil {
		err = errors.Join(ErrControllerContract, attestErr)
		closeErr := closeOpened(ctx, config, authority, controller, recorder, config.EvidenceStore)
		return nil, errors.Join(err, closeErr)
	}
	descriptor, descriptorErr := controllerDescriptor(controller)
	if descriptorErr != nil {
		closeErr := closeOpened(ctx, config, authority, controller, recorder, config.EvidenceStore)
		return nil, errors.Join(descriptorErr, closeErr)
	}
	if err := validateDescriptor(descriptor); err != nil {
		closeErr := closeOpened(ctx, config, authority, controller, recorder, config.EvidenceStore)
		return nil, errors.Join(err, closeErr)
	}
	capabilities, capabilityErr := controllerCapabilities(controller)
	if capabilityErr != nil {
		closeErr := closeOpened(ctx, config, authority, controller, recorder, config.EvidenceStore)
		return nil, errors.Join(capabilityErr, closeErr)
	}
	if capabilities.AuditGrade != teleop.AuditExactBackendStream {
		err = fmt.Errorf("%w: controller capability is %q", ErrAuditGrade, capabilities.AuditGrade)
		closeErr := closeOpened(ctx, config, authority, controller, recorder, config.EvidenceStore)
		return nil, errors.Join(err, closeErr)
	}

	bridge.bind(controller, descriptor)
	session := &Session{
		controller:      controller,
		authority:       authority,
		recorder:        recorder,
		store:           config.EvidenceStore,
		bridge:          bridge,
		publicKey:       recorder.PublicKey(),
		witnessTimeout:  config.WitnessTimeout,
		shutdownTimeout: config.ShutdownTimeout,
		closeDone:       make(chan struct{}),
	}
	if err := waitForTransport(ctx, controller, config.Safety.TransportTimeout); err != nil {
		return nil, errors.Join(err, session.closeNow())
	}
	if err := bindAuthority(ctx, authority, controller); err != nil {
		return nil, errors.Join(err, session.closeNow())
	}
	if err := session.checkpointAndWitness(ctx, "assured session ready"); err != nil {
		return nil, errors.Join(err, session.closeNow())
	}

	// The independent check can expire while Bind or the first witness
	// is outstanding. Never hand out a ready session on that stale check.
	if ready, err := transportReady(controller, config.Safety.TransportTimeout); !ready || err != nil {
		return nil, errors.Join(ErrTransportUnverifiable, err, session.closeNow())
	}

	go session.finalizeWhenControllerStops()
	return session, nil
}

// Descriptor returns an isolated device descriptor.
func (session *Session) Descriptor() teleop.Descriptor {
	return session.controller.Descriptor()
}

// Capabilities returns an isolated capability description.
func (session *Session) Capabilities() teleop.Capabilities {
	return session.controller.Capabilities()
}

// Snapshot returns the latest isolated controller state.
func (session *Session) Snapshot() teleop.State { return session.controller.Snapshot() }

// SnapshotWithMeta returns the state and its freshness evidence.
func (session *Session) SnapshotWithMeta() (teleop.State, teleop.StateMeta) {
	return session.controller.SnapshotWithMeta()
}

// Subscribe returns a bounded read-only view of the canonical event stream.
func (session *Session) Subscribe(options teleop.SubscriptionOptions) (teleop.Subscription, error) {
	if err := session.active(context.Background()); err != nil {
		return nil, err
	}
	return session.controller.Subscribe(options)
}

// EvidenceStatus returns an isolated snapshot of local durability and witness
// coverage.
func (session *Session) EvidenceStatus() audit.EvidenceStatus {
	status := session.recorder.EvidenceStatus()
	if err := session.authority.EvidenceError(); err != nil {
		status.Err = errors.Join(status.Err, ErrEvidenceNotDurable, err)
	}
	return status
}

// Done closes after ordered finalization, including EvidenceStore closure.
func (session *Session) Done() <-chan struct{} { return session.closeDone }

// Err returns the joined finalization error after Done closes, or nil while
// the Session is active.
func (session *Session) Err() error {
	select {
	case <-session.closeDone:
		return session.closeErr
	default:
		return nil
	}
}

// Arm delegates the complete evidenced transition to Authority.
func (session *Session) Arm(ctx context.Context, detail string) error {
	if err := session.active(ctx); err != nil {
		return err
	}
	return session.authority.Arm(ctx, detail)
}

// Reset clears a latched stop but leaves output inhibited until Arm.
func (session *Session) Reset(ctx context.Context, detail string) error {
	if err := session.active(ctx); err != nil {
		return err
	}
	return session.authority.Reset(ctx, detail)
}

// Disarm revokes authority and synchronously attempts the engineered safe
// state. Caller cancellation does not suppress revocation or the bounded
// safe-state attempt; use Close for a Session already shutting down.
func (session *Session) Disarm(ctx context.Context, detail string) error {
	if err := session.activeSafety(ctx); err != nil {
		return err
	}
	return session.authority.Disarm(ctx, detail)
}

// EmergencyStop latches an inhibit and synchronously attempts the engineered
// safe state. It does not replace an independent hardware emergency stop.
// Caller cancellation does not suppress revocation or the bounded safe-state
// attempt; use Close for a Session already shutting down.
func (session *Session) EmergencyStop(ctx context.Context, detail string) error {
	if err := session.activeSafety(ctx); err != nil {
		return err
	}
	return session.authority.EmergencyStop(ctx, detail)
}

// Apply is the only exposed command application path.
func (session *Session) Apply(
	ctx context.Context,
	request safety.ApplyRequest,
) (safety.ApplyResult, error) {
	if err := session.active(ctx); err != nil {
		return safety.ApplyResult{}, err
	}
	return session.authority.Apply(ctx, request)
}

// Close is ordered and idempotent: Authority first applies the engineered
// safe state; Controller then drains and closes; Recorder writes its signed,
// required-witness footer; finally the local store is synchronized and closed.
func (session *Session) Close() error {
	session.closeOnce.Do(func() {
		session.closeErr = session.finalize()
		// Publish completion only after closeErr is final. Closing the channel is
		// the happens-before edge used by Done waiters and Err readers.
		close(session.closeDone)
	})
	<-session.closeDone
	return session.closeErr
}

func (session *Session) closeNow() error { return session.Close() }

func (session *Session) finalizeWhenControllerStops() {
	<-session.controller.Done()
	_ = session.Close()
}

func (session *Session) finalize() (result error) {
	session.stateMu.Lock()
	session.closing = true
	cancelRumble := session.cancelRumble
	session.stateMu.Unlock()
	if cancelRumble != nil {
		cancelRumble()
	}

	ctx, cancel := context.WithTimeout(context.Background(), session.shutdownTimeout)
	defer cancel()
	// An unexpected controller termination has already drained and closed its
	// synchronous command path. Switch to the dedicated post-terminal recorder
	// stream only in that proven state so Authority.Close evidence still lands
	// before the signed footer. Explicit Close continues through Controller.
	terminalAtStart := channelClosed(session.controller.Done())
	if terminalAtStart {
		session.bridge.enableTerminalRecording()
	}
	authorityErr := session.authority.Close(ctx)
	// Controller termination can race the first close transaction. If its Done
	// barrier crossed while Authority.Close was using RecordCommandSync, switch to
	// the dedicated terminal stream and retry the documented idempotent fallback.
	// The retry has a distinct lifecycle attempt and a higher actuator sequence.
	if !terminalAtStart && channelClosed(session.controller.Done()) {
		session.bridge.enableTerminalRecording()
		authorityErr = errors.Join(authorityErr, session.authority.Close(ctx))
	}
	// No rumble call that passed its preflight checks may cross controller
	// shutdown: wait for it to finish, then Controller.Close performs the final
	// source-level rumble stop while closing prevents any successor.
	session.outputMu.Lock()
	defer session.outputMu.Unlock()
	controllerErr := closeGameController(session.controller)
	recorderErr := session.recorder.Close()
	storeSyncErr := syncEvidenceStore(session.store)
	storeCloseErr := closeEvidenceStore(session.store)
	return errors.Join(
		authorityErr,
		session.authority.EvidenceError(),
		controllerErr,
		recorderErr,
		storeSyncErr,
		storeCloseErr,
	)
}

func (session *Session) active(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrInvalidConfig)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return session.activeSafety(ctx)
}

// Revoking authority must not inherit caller cancellation. Keep the lifetime
// check shared with ordinary operations so ordered finalization still owns a
// closing Session. Authority supplies its own bounded safety contexts.
func (session *Session) activeSafety(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrInvalidConfig)
	}
	session.stateMu.Lock()
	closing := session.closing
	session.stateMu.Unlock()
	if closing {
		return ErrSessionClosed
	}
	select {
	case <-session.controller.Done():
		return errors.Join(ErrSessionClosed, session.controller.Err())
	default:
		return nil
	}
}

func (session *Session) safetyContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(ctx), session.shutdownTimeout)
}

func (session *Session) checkpointAndWitness(ctx context.Context, reason string) error {
	witnessCtx, cancel := context.WithTimeout(ctx, session.witnessTimeout)
	defer cancel()
	receipt, err := session.recorder.CheckpointAndWait(witnessCtx, reason)
	if err != nil {
		return err
	}
	status := session.recorder.EvidenceStatus()
	if err := validateDurability(status, 1); err != nil {
		return err
	}
	if receipt.Checkpoint.Session != session.controller.Session() {
		return fmt.Errorf("%w: startup witness does not cover the controller session", audit.ErrWitnessRequired)
	}
	if err := audit.VerifyCheckpoint(session.publicKey, receipt.Checkpoint); err != nil {
		return fmt.Errorf("verify startup witness: %w", err)
	}
	return nil
}

func validateDescriptor(descriptor teleop.Descriptor) error {
	if descriptor.Capability.AuditGrade != teleop.AuditExactBackendStream {
		return fmt.Errorf(
			"%w: device %q reports %q",
			ErrAuditGrade,
			descriptor.ID,
			descriptor.Capability.AuditGrade,
		)
	}
	return nil
}

func transportReady(controller *teleop.Controller, timeout time.Duration) (bool, error) {
	_, meta, err := controllerSnapshot(controller)
	if err != nil {
		return false, err
	}
	now, err := controllerMonotonic(controller)
	if err != nil {
		return false, err
	}
	age, ok := meta.IndependentTransportAge(now)
	return meta.Connected && ok && age < timeout, nil
}

func waitForTransport(
	ctx context.Context,
	controller *teleop.Controller,
	timeout time.Duration,
) error {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		ready, err := transportReady(controller, timeout)
		if err != nil {
			return errors.Join(ErrTransportUnverifiable, err)
		}
		if ready {
			return nil
		}
		select {
		case <-waitCtx.Done():
			return errors.Join(ErrTransportUnverifiable, waitCtx.Err())
		case <-controller.Done():
			return errors.Join(ErrTransportUnverifiable, controller.Err())
		case <-ticker.C:
		}
	}
}

func sourceDescriptor(source teleop.InputSource) (descriptor teleop.Descriptor, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: input source descriptor: %v", teleop.ErrCallbackPanic, recovered)
		}
	}()
	return source.Descriptor(), nil
}

func openInputSource(
	source teleop.InputSource,
	options []teleop.OpenOption,
) (controller *teleop.Controller, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: open input source: %v", teleop.ErrCallbackPanic, recovered)
			if closeErr := closeInputSource(source); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}
	}()
	return teleop.NewController(source, options...)
}

func closeInputSource(source teleop.InputSource) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: close input source: %v", teleop.ErrCallbackPanic, recovered)
		}
	}()
	return source.Close()
}

func callControllerOpener(
	opener controllerOpener,
	options []teleop.OpenOption,
) (controller teleop.GameController, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: provider open: %v", teleop.ErrCallbackPanic, recovered)
		}
	}()
	return opener(options)
}

func controllerDescriptor(
	controller *teleop.Controller,
) (descriptor teleop.Descriptor, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: controller descriptor: %v", teleop.ErrCallbackPanic, recovered)
		}
	}()
	return controller.Descriptor(), nil
}

func controllerCapabilities(
	controller *teleop.Controller,
) (capabilities teleop.Capabilities, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: controller capabilities: %v", teleop.ErrCallbackPanic, recovered)
		}
	}()
	return controller.Capabilities(), nil
}

func controllerSnapshot(
	controller *teleop.Controller,
) (state teleop.State, meta teleop.StateMeta, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: controller snapshot: %v", teleop.ErrCallbackPanic, recovered)
		}
	}()
	state, meta = controller.SnapshotWithMeta()
	return state, meta, nil
}

func controllerMonotonic(controller *teleop.Controller) (monotonic time.Duration, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: controller monotonic clock: %v", teleop.ErrCallbackPanic, recovered)
		}
	}()
	return controller.Monotonic(), nil
}

func controllerWallTime(controller *teleop.Controller) (now time.Time, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: controller wall clock: %v", teleop.ErrCallbackPanic, recovered)
		}
	}()
	return controller.Now(), nil
}

func bindAuthority(
	ctx context.Context,
	authority *safety.Authority,
	controller *teleop.Controller,
) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: bind safety authority: %v", teleop.ErrCallbackPanic, recovered)
		}
	}()
	return authority.Bind(ctx, controller)
}

func channelClosed(channel <-chan struct{}) bool {
	select {
	case <-channel:
		return true
	default:
		return false
	}
}

func closeUnopened(store EvidenceStore, recorder *audit.Recorder) error {
	return errors.Join(recorder.Close(), syncEvidenceStore(store), closeEvidenceStore(store))
}

func closeOpened(
	ctx context.Context,
	config Config,
	authority *safety.Authority,
	controller teleop.GameController,
	recorder *audit.Recorder,
	store EvidenceStore,
) error {
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), config.ShutdownTimeout)
	defer cancel()
	var authorityErr, controllerErr error
	if authority != nil {
		authorityErr = authority.Close(shutdownCtx)
	}
	if controller != nil && !nilInterface(controller) {
		controllerErr = closeGameController(controller)
	}
	return errors.Join(
		authorityErr,
		controllerErr,
		recorder.Close(),
		syncEvidenceStore(store),
		closeEvidenceStore(store),
	)
}

func signerPublicKey(signer crypto.Signer) (key ed25519.PublicKey, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			key = nil
			err = fmt.Errorf("%w: signer public key: %v", teleop.ErrCallbackPanic, recovered)
		}
	}()
	if signer == nil || nilInterface(signer) {
		return nil, fmt.Errorf("signer is nil")
	}
	public := signer.Public()
	key, ok := public.(ed25519.PublicKey)
	if !ok {
		return nil, fmt.Errorf("public key is %T, want ed25519.PublicKey", public)
	}
	return append(ed25519.PublicKey(nil), key...), nil
}

func syncEvidenceStore(store EvidenceStore) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: evidence store sync: %v", teleop.ErrCallbackPanic, recovered)
		}
	}()
	if store == nil || nilInterface(store) {
		return fmt.Errorf("%w: evidence store is nil", ErrInvalidConfig)
	}
	return store.Sync()
}

func closeEvidenceStore(store EvidenceStore) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: evidence store close: %v", teleop.ErrCallbackPanic, recovered)
		}
	}()
	if store == nil || nilInterface(store) {
		return fmt.Errorf("%w: evidence store is nil", ErrInvalidConfig)
	}
	return store.Close()
}

func closeGameController(controller teleop.GameController) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: controller close: %v", teleop.ErrCallbackPanic, recovered)
		}
	}()
	return controller.Close()
}

func nilInterface(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

var _ safety.Evidence = (*evidenceBridge)(nil)
