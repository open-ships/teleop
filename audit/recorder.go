package audit

import (
	"bufio"
	"context"
	"crypto"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/internal/eventorder"
)

const (
	// FormatVersion is the current audit wire format.
	FormatVersion = 3
	// ControlSchemaVersion pins persisted ControlID meanings independently of
	// the record container.
	ControlSchemaVersion = "teleop.controls.v1"
	// MaxRecordSize is the largest encoded JSON Lines record accepted or
	// produced by this package.
	MaxRecordSize = 16 * 1024 * 1024

	// DefaultCheckpointInterval bounds how long a log can run without emitting
	// an anchorable tree head. WithSigner makes that head signed.
	DefaultCheckpointInterval = 10 * time.Second
	// DefaultCheckpointEvery bounds the same by record count, so a busy log
	// checkpoints on volume rather than only on elapsed time.
	DefaultCheckpointEvery = 10000
	// DefaultMaxPendingBytes bounds event data withheld from a Verify callback
	// while it waits for the next required signed tree head.
	DefaultMaxPendingBytes = 64 * 1024 * 1024
	// maxIdleWitnessRetries bounds locally appended retry heads for unchanged
	// event coverage. New activity resets the budget for its newer coverage.
	maxIdleWitnessRetries = 1
)

var (
	// ErrClosed reports use of a recorder after Close.
	ErrClosed = errors.New("teleop/audit: recorder closed")
	// ErrFailed reports a recorder whose earlier permanent failure is sticky.
	ErrFailed = errors.New("teleop/audit: recorder failed")
	// ErrUnverified reports a stream without an integrity chain.
	ErrUnverified = errors.New("teleop/audit: stream is not hash chained")
	// ErrUnauthenticated reports a stream without an HMAC chain when one was
	// required.
	ErrUnauthenticated = errors.New("teleop/audit: stream is not HMAC authenticated")
	// ErrAuthenticationRequired reports an HMAC stream read without its key.
	ErrAuthenticationRequired = errors.New("teleop/audit: HMAC key required")
	// ErrIncomplete reports a missing footer or torn final record.
	ErrIncomplete = errors.New("teleop/audit: stream is incomplete")
	// ErrRecordTooLarge reports a JSON Lines record larger than MaxRecordSize.
	ErrRecordTooLarge = errors.New("teleop/audit: record too large")
	// ErrSessionRequired reports an event or checkpoint that cannot be bound to
	// a non-zero controller session.
	ErrSessionRequired = errors.New("teleop/audit: controller session is required")
	// ErrTreeMismatch reports a checkpoint whose Merkle head does not match
	// the records that precede it.
	ErrTreeMismatch = errors.New("teleop/audit: merkle head does not match records")
	// ErrPendingLimit reports that events awaiting a required signed tree head
	// exceed VerifyOptions.MaxPendingBytes.
	ErrPendingLimit = errors.New("teleop/audit: pending signature buffer limit exceeded")
	// ErrInvalidEvent reports an event that cannot be represented faithfully or
	// whose identity, sequence, or causality would make the completed stream
	// unverifiable.
	ErrInvalidEvent = errors.New("teleop/audit: invalid event")
	// ErrWitnessRequired reports that a recorder configured to require external
	// witnessing could not prove that its completed footer was acknowledged.
	ErrWitnessRequired = errors.New("teleop/audit: required external witness unavailable")
	ErrWitnessMismatch = errors.New("teleop/audit: evidence does not match retained witness")
)

const (
	chainNone   = "none"
	chainSHA256 = "sha256"
	chainHMAC   = "hmac-sha256"
)

// Options configures a Recorder. Applications normally use the With functions
// rather than constructing Options directly.
type Options struct {
	// HashChain enables the default SHA-256 integrity chain.
	HashChain bool
	// FlushEveryEvent flushes and, when supported, syncs each record.
	FlushEveryEvent bool
	// HMACKey selects HMAC-SHA-256 instead of an unkeyed chain.
	HMACKey []byte
	// Now supplies record timestamps.
	Now func() time.Time

	// Signer signs tree heads and must expose an Ed25519 public key.
	Signer crypto.Signer
	// Anchor receives tree heads for publication outside the log's custody.
	Anchor Anchor
	// AnchorTimeout bounds each asynchronous publication.
	AnchorTimeout time.Duration
	// AnchorQueue is the number of pending publications retained.
	AnchorQueue int
	// RequireWitness makes Close fail unless every attempted publication
	// succeeded and the final footer was acknowledged by Anchor. It does not make
	// network I/O block controller input while the session is active.
	RequireWitness bool
	// CheckpointInterval and CheckpointEvery bound the gap between tree heads.
	CheckpointInterval time.Duration
	CheckpointEvery    uint64
	// Provenance describes the build and operating context.
	Provenance *Provenance
}

// Option configures a Recorder.
type Option func(*Options)

// WithHashChain disables or enables integrity chaining. ReadAll rejects
// unchained streams; use Read with AllowUnverified for an intentional
// unverified log.
func WithHashChain(enabled bool) Option {
	return func(options *Options) { options.HashChain = enabled }
}

// WithFlushEveryEvent controls flush/fsync after each record. It defaults to
// true so a crash loses at most an in-flight system write.
func WithFlushEveryEvent(enabled bool) Option {
	return func(options *Options) { options.FlushEveryEvent = enabled }
}

// WithHMAC authenticates the chain with HMAC-SHA-256. The key is copied; an
// empty key is rejected on the first Record or Close. Use a high-entropy key
// generated by a cryptographically secure source; 32 random bytes retain the
// full security strength of SHA-256.
func WithHMAC(key []byte) Option {
	return func(options *Options) {
		options.HMACKey = make([]byte, len(key))
		copy(options.HMACKey, key)
		options.HashChain = true
	}
}

// WithClock supplies deterministic record timestamps.
func WithClock(now func() time.Time) Option {
	return func(options *Options) {
		if now != nil {
			options.Now = now
		}
	}
}

// WithSigner signs the manifest, every checkpoint, and the footer with an
// Ed25519 key, allowing verification without sharing signing capability.
// Individual events are not signed: the Merkle tree and hash chain already
// bind them to the nearest signed head, so per-event signing would add cost
// without adding evidence.
//
// Prefer an Ed25519-capable hardware or remote crypto.Signer whose private key
// cannot be exported. A key the operator can read is a key the operator can be
// accused of having used.
func WithSigner(signer crypto.Signer) Option {
	return func(options *Options) {
		if signer != nil {
			options.Signer = signer
			options.HashChain = true
		}
	}
}

// WithAnchor publishes each checkpoint to storage outside this process, so a
// destroyed or truncated log can be detected rather than merely suspected.
// Publication is asynchronous and never blocks the input path; use
// Recorder.AnchorStats to observe its health.
func WithAnchor(anchor Anchor) Option {
	return func(options *Options) {
		if anchor != nil {
			options.Anchor = anchor
			options.HashChain = true
		}
	}
}

// WithRequiredWitness controls whether Close requires successful external
// acknowledgement of the final footer. This is a completion policy, not a
// trusted-time claim: the Anchor adapter still determines what acknowledgement
// means and must live in a separate custody domain to provide useful evidence.
func WithRequiredWitness(required bool) Option {
	return func(options *Options) { options.RequireWitness = required }
}

// WithAnchorTimeout bounds a single anchor publication.
func WithAnchorTimeout(timeout time.Duration) Option {
	return func(options *Options) {
		if timeout > 0 {
			options.AnchorTimeout = timeout
		}
	}
}

// WithCheckpoints sets how often a tree head is emitted, by elapsed time and
// by record count. WithSigner makes each head signed. Either bound may be zero
// to disable it. Frequent checkpoints narrow nominal witness lag while the
// adapter is healthy; they cannot impose a bound during a witness outage. When
// interval is positive, its timer also appends at most one retry head for the
// same event coverage after an exact recoverable Anchor failure or queue drop.
// Historical failure and drop accounting remains sticky after recovery.
func WithCheckpoints(interval time.Duration, every uint64) Option {
	return func(options *Options) {
		options.CheckpointInterval = interval
		options.CheckpointEvery = every
	}
}

// WithProvenance records the build, host, configuration, and operator behind
// the session in the manifest.
func WithProvenance(provenance Provenance) Option {
	return func(options *Options) {
		cloned := provenance.Clone()
		options.Provenance = &cloned
	}
}

// Recorder is a concurrency-safe, sticky-failure audit sink.
type Recorder struct {
	mu       sync.Mutex
	writer   *bufio.Writer
	raw      io.Writer
	options  Options
	previous string
	count    uint64
	started  bool
	closed   bool
	failure  error
	closeErr error

	closeOnce sync.Once
	closeDone chan struct{}

	key           *signingKey
	keyErr        error
	provenanceErr error
	tree          Tree
	anchors       *anchorRunner
	session       teleop.SessionID

	lastCheckpoint      time.Time
	sinceCheckpoint     uint64
	checkpointsRecorded uint64
	published           eventorder.HighWater
	durableCount        uint64

	lastAnchorAttempt    *Checkpoint
	witnessRetryCount    uint8
	witnessRetryCoverage uint64

	checkpointTimerMu  sync.Mutex
	checkpointStop     chan struct{}
	checkpointDone     chan struct{}
	checkpointStarted  bool
	checkpointStopping bool
}

var _ teleop.CanonicalEventSink = (*Recorder)(nil)

// NewRecorder returns an audit recorder that writes to writer. The default
// SHA-256 chain detects accidental corruption but is not authentic; use
// WithHMAC or WithSigner for an adversarial setting.
func NewRecorder(writer io.Writer, options ...Option) *Recorder {
	configured := Options{
		HashChain:          true,
		FlushEveryEvent:    true,
		Now:                time.Now,
		CheckpointInterval: DefaultCheckpointInterval,
		CheckpointEvery:    DefaultCheckpointEvery,
	}
	for _, option := range options {
		if option != nil {
			option(&configured)
		}
	}
	if configured.HMACKey != nil {
		key := make([]byte, len(configured.HMACKey))
		copy(key, configured.HMACKey)
		configured.HMACKey = key
	}
	var provenanceErr error
	if configured.Provenance != nil {
		provenance, err := freezeProvenance(*configured.Provenance)
		if err != nil {
			provenanceErr = err
			configured.Provenance = nil
		} else {
			configured.Provenance = &provenance
		}
	}
	if configured.Signer != nil || configured.Anchor != nil {
		// A signature or external anchor over an empty chain/tree cannot commit
		// to events. Preserve this invariant regardless of option order or
		// custom Options.
		configured.HashChain = true
	}
	if configured.Now == nil {
		configured.Now = time.Now
	}
	recorder := &Recorder{
		writer:        bufio.NewWriter(writer),
		raw:           writer,
		options:       configured,
		closeDone:     make(chan struct{}),
		published:     eventorder.New(teleop.MaxEventStreamsPerSession),
		provenanceErr: provenanceErr,
	}
	if configured.Signer != nil {
		key, err := newSigningKey(configured.Signer)
		if err != nil {
			recorder.keyErr = err
		} else {
			recorder.key = key
		}
	}
	if configured.Anchor != nil {
		recorder.anchors = newAnchorRunner(
			configured.Anchor,
			configured.AnchorQueue,
			configured.AnchorTimeout,
		)
	}
	return recorder
}

// PublicKey returns the signing key this recorder declares, or nil when the
// log is unsigned.
func (r *Recorder) PublicKey() ed25519.PublicKey {
	if r.key == nil {
		return nil
	}
	return append(ed25519.PublicKey(nil), r.key.public...)
}

// Record implements teleop.EventSink. It freezes event before admission and
// permanently fails the recorder if the event cannot be represented faithfully
// or would make the stream unverifiable.
func (r *Recorder) Record(ctx context.Context, event teleop.Event) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil record context", teleop.ErrInvalidState)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	canonical, err := teleop.FreezeEvent(event)
	if err != nil {
		return r.rejectEvent(errors.Join(ErrInvalidEvent, err))
	}
	return r.RecordCanonical(ctx, canonical)
}

// RecordCanonical implements teleop.CanonicalEventSink. The controller can
// freeze an event before its asynchronous sink queue, ensuring the bytes signed
// here are exactly the bytes admitted there. Direct Record callers receive the
// same validation through teleop.FreezeEvent.
func (r *Recorder) RecordCanonical(
	ctx context.Context,
	event teleop.CanonicalEvent,
) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil record context", teleop.ErrInvalidState)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	snapshot := eventSnapshot{
		header:  event.Header(),
		kind:    event.Kind(),
		payload: event.JSON(),
	}
	if err := validateEventSnapshot(snapshot); err != nil {
		return r.rejectEvent(err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrClosed
	}
	if r.failure != nil {
		return errors.Join(ErrFailed, r.failure)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.validateEventOrderLocked(snapshot.header); err != nil {
		return r.failLocked(err)
	}
	if snapshot.header.ID.Session == (teleop.SessionID{}) {
		return r.failLocked(ErrSessionRequired)
	}
	// Bind the session before the manifest is written so a signed manifest
	// cannot be transplanted onto a different session's records.
	if !r.started {
		r.session = snapshot.header.ID.Session
	} else if snapshot.header.ID.Session != r.session {
		return r.failLocked(errors.New("teleop/audit: event session changed"))
	}
	if err := r.startLocked(); err != nil {
		return r.failLocked(err)
	}
	now, err := r.now()
	if err != nil {
		return r.failLocked(err)
	}
	record := diskRecord{
		Version:    FormatVersion,
		RecordType: "event",
		RecordedAt: now,
		Kind:       snapshot.kind,
		Payload:    snapshot.payload,
	}
	if err := r.writeLocked(&record); err != nil {
		return r.failLocked(err)
	}
	if !r.published.Advance(
		snapshot.header.ID.Stream,
		snapshot.header.ID.Sequence,
	) {
		return r.failLocked(fmt.Errorf(
			"%w: event order changed during admission",
			ErrInvalidEvent,
		))
	}
	r.count++
	if r.options.FlushEveryEvent && r.syncCapable() {
		r.durableCount = r.count
	}
	r.sinceCheckpoint++
	if r.checkpointDueLocked(now) {
		if err := r.checkpointLocked("interval"); err != nil {
			return r.failLocked(err)
		}
	}
	r.startCheckpointTimer()
	return nil
}

type eventSnapshot struct {
	header  teleop.Header
	kind    teleop.EventKind
	payload json.RawMessage
}

// CanonicalEvent has private fields. FreezeEvent is its only constructor and
// already checked UTF-8, JSON and the entire header, including wall offsets.
// The recorder additionally rejects ambiguous payloads on the evidence path.
func validateEventSnapshot(snapshot eventSnapshot) error {
	if snapshot.kind == "" || len(snapshot.payload) == 0 {
		return fmt.Errorf("%w: empty canonical event", ErrInvalidEvent)
	}
	if len(snapshot.payload) >= MaxRecordSize {
		return ErrRecordTooLarge
	}
	if err := rejectDuplicateJSONFields(snapshot.payload); err != nil {
		return fmt.Errorf("%w: event payload: %v", ErrInvalidEvent, err)
	}
	return nil
}

func (r *Recorder) validateEventOrderLocked(header teleop.Header) error {
	if header.ID.Session == (teleop.SessionID{}) {
		return ErrSessionRequired
	}
	if header.ID.Stream == "" || header.ID.Sequence == 0 {
		return fmt.Errorf("%w: invalid event ID", ErrInvalidEvent)
	}
	want := r.published.Expected(header.ID.Stream)
	if want == 0 {
		return fmt.Errorf(
			"%w: event stream limit %d reached or stream %q exhausted",
			ErrInvalidEvent,
			teleop.MaxEventStreamsPerSession,
			header.ID.Stream,
		)
	}
	if header.ID.Sequence != want {
		return fmt.Errorf(
			"%w: stream %q sequence %d follows %d",
			ErrInvalidEvent,
			header.ID.Stream,
			header.ID.Sequence,
			r.published.Through(header.ID.Stream),
		)
	}
	for _, cause := range header.Causes {
		if cause.Session != header.ID.Session ||
			!r.published.Contains(cause.Stream, cause.Sequence) {
			return fmt.Errorf("%w: cause %v does not precede event", ErrInvalidEvent, cause)
		}
	}
	return nil
}

func (r *Recorder) rejectEvent(err error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrClosed
	}
	if r.failure != nil {
		return errors.Join(ErrFailed, r.failure)
	}
	return r.failLocked(err)
}

// Close writes a footer and makes any failure sticky. A failed Close is safe to
// retry: it returns the same error without appending a duplicate footer.
func (r *Recorder) Close() error {
	r.closeOnce.Do(r.closeInternal)
	<-r.closeDone
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closeErr
}

func (r *Recorder) closeInternal() {
	defer close(r.closeDone)
	r.stopCheckpointTimer()

	r.mu.Lock()
	r.closed = true
	var footer *diskRecord
	if r.failure == nil {
		var err error
		footer, err = r.writeFooterLocked()
		if err != nil {
			r.rememberFailureLocked(err)
		}
	}
	anchors := r.anchors
	r.mu.Unlock()

	// Drain acknowledgements without holding the recorder mutex. Anchor adapters
	// may inspect recorder status as part of their own observability.
	if anchors != nil {
		anchors.stop()
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	var result error
	if r.failure != nil {
		result = errors.Join(ErrFailed, r.failure)
	}
	if r.options.RequireWitness {
		result = errors.Join(result, r.requiredWitnessErrorLocked(footer))
	}
	r.clearKeyMaterialLocked()
	r.closeErr = result
}

// writeFooterLocked returns a written footer even if the final Sync fails.
// Close must still compare the last witness receipt with the published head.
func (r *Recorder) writeFooterLocked() (*diskRecord, error) {
	if err := r.startLocked(); err != nil {
		return nil, err
	}
	now, err := r.now()
	if err != nil {
		return nil, err
	}
	footer := diskRecord{Version: FormatVersion, RecordType: "footer", RecordedAt: now, EventCount: r.count}
	if err := r.writeLocked(&footer); err != nil {
		return nil, err
	}
	r.publishAnchorLocked(footer)
	if err := r.flushAndSync(); err != nil {
		return &footer, err
	}
	if r.syncCapable() {
		r.durableCount = r.count
	}
	return &footer, nil
}

func (r *Recorder) startLocked() error {
	if r.started {
		return nil
	}
	if r.keyErr != nil {
		return r.keyErr
	}
	if r.provenanceErr != nil {
		return r.provenanceErr
	}
	now, err := r.now()
	if err != nil {
		return err
	}
	r.started = true
	manifest := diskRecord{
		Version:       FormatVersion,
		RecordType:    "manifest",
		RecordedAt:    now,
		Chain:         r.chain(),
		ControlSchema: ControlSchemaVersion,
		Durability:    r.durability(),
		Provenance:    r.options.Provenance,
	}
	if r.session != (teleop.SessionID{}) {
		session := r.session
		manifest.Session = &session
	}
	if r.key != nil {
		manifest.KeyID = r.key.id
		manifest.PublicKey = hex.EncodeToString(r.key.public)
	}
	r.lastCheckpoint = manifest.RecordedAt
	if err := r.writeLocked(&manifest); err != nil {
		return err
	}
	r.publishAnchorLocked(manifest)
	return nil
}

func (r *Recorder) chain() string {
	switch {
	case r.options.HMACKey != nil:
		return chainHMAC
	case r.options.HashChain:
		return chainSHA256
	default:
		return chainNone
	}
}

func (r *Recorder) durability() string {
	if !r.options.FlushEveryEvent {
		return "buffered"
	}
	if r.syncCapable() {
		return "fsync-every-record"
	}
	return "flush-every-record"
}

func (r *Recorder) syncCapable() bool {
	_, ok := r.raw.(interface{ Sync() error })
	return ok
}

func (r *Recorder) now() (now time.Time, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			now = time.Time{}
			err = fmt.Errorf("%w: audit clock: %v", teleop.ErrCallbackPanic, recovered)
		}
	}()
	return r.options.Now().UTC(), nil
}

func (r *Recorder) writeLocked(record *diskRecord) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: audit writer or signer: %v", teleop.ErrCallbackPanic, recovered)
		}
	}()
	record.PreviousHash = ""
	record.Hash = ""
	record.Signature = ""

	// Manifests, checkpoints, and footers carry the Merkle head over every
	// record already written. Set it before hashing so the hash covers it, and
	// sign after hashing so the signature commits to the record's own hash.
	head := record.RecordType != "event"
	if head {
		record.TreeSize = r.tree.Size()
		record.TreeRoot = hex.EncodeToString(r.tree.Root())
	}

	chain := r.chain()
	if chain != chainNone {
		record.PreviousHash = r.previous
		value, err := recordHashV3(*record, chain, r.options.HMACKey)
		if err != nil {
			return err
		}
		record.Hash = value
	}
	if head && r.key != nil {
		signature, err := r.key.sign(r.treeHead(*record).signingBytes())
		if err != nil {
			return err
		}
		record.Signature = signature
	}

	encoded, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("marshal audit record: %w", err)
	}
	if len(encoded)+1 > MaxRecordSize {
		return fmt.Errorf("%w: %d bytes", ErrRecordTooLarge, len(encoded)+1)
	}
	// RawMessage is valid in isolation, but a payload at the decoder's
	// nesting limit can exceed it inside the record envelope.
	if !json.Valid(encoded) {
		return fmt.Errorf("%w: encoded record exceeds JSON nesting limit", ErrInvalidEvent)
	}
	if _, err := r.writer.Write(encoded); err != nil {
		return fmt.Errorf("write audit record: %w", err)
	}
	if err := r.writer.WriteByte('\n'); err != nil {
		return fmt.Errorf("write audit record delimiter: %w", err)
	}
	if r.options.FlushEveryEvent {
		if err := r.flushAndSync(); err != nil {
			return err
		}
	}
	if chain != chainNone {
		r.previous = record.Hash
		raw, decodeErr := hex.DecodeString(record.Hash)
		if decodeErr != nil {
			return fmt.Errorf("decode audit record hash: %w", decodeErr)
		}
		// Every record becomes a leaf, so the tree covers the whole log and a
		// later head commits to all earlier heads.
		r.tree.Append(HashLeaf(raw))
	}
	return nil
}

func (r *Recorder) rememberFailureLocked(err error) {
	if r.failure == nil {
		r.failure = err
	}
	r.clearKeyMaterialLocked()
}

func (r *Recorder) failLocked(err error) error {
	r.rememberFailureLocked(err)
	return errors.Join(ErrFailed, r.failure)
}

func (r *Recorder) clearKeyMaterialLocked() {
	clear(r.options.HMACKey)
	r.options.HMACKey = nil
	r.options.Signer = nil
	if r.key != nil {
		// Retain the public identity for PublicKey while releasing the private
		// signer reference.
		r.key.signer = nil
	}
}

func (r *Recorder) flushAndSync() (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: audit writer: %v", teleop.ErrCallbackPanic, recovered)
		}
	}()
	if err := r.writer.Flush(); err != nil {
		return fmt.Errorf("flush audit log: %w", err)
	}
	if syncer, ok := r.raw.(interface{ Sync() error }); ok {
		if err := syncer.Sync(); err != nil {
			return fmt.Errorf("sync audit log: %w", err)
		}
	}
	return nil
}
