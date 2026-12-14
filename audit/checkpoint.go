package audit

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/open-ships/teleop"
)

// EvidenceStatus reports how far evidence has progressed through the recorder.
// AcceptedEvents have been appended successfully; Recorder.Record can still
// return an error if a following checkpoint fails. A controller may also have
// additional events waiting in its own queue, which the recorder cannot see.
// LocallyDurableEvents counts events followed by a successful Sync on the
// configured writer. WitnessedEvents and WitnessedTreeSize come from the most
// recent successful Anchor acknowledgement. Closed becomes true only after
// footer finalization and required-witness evaluation have completed.
type EvidenceStatus struct {
	AcceptedEvents       uint64
	LocallyDurableEvents uint64
	WitnessedEvents      uint64
	WitnessedTreeSize    uint64
	Durability           string
	WitnessConfigured    bool
	WitnessRequired      bool
	LastWitness          *WitnessReceipt
	Closed               bool
	Err                  error
}

// AnchorStats reports external anchoring health. Non-zero Failed or Dropped
// counts mean recent tree heads were never witnessed outside this process.
func (r *Recorder) AnchorStats() AnchorStats {
	if r.anchors == nil {
		return AnchorStats{}
	}
	return r.anchors.stats()
}

// EvidenceStatus returns a concurrency-safe snapshot of local durability and
// external witness coverage. Returned witness data is isolated from subsequent
// recorder updates.
func (r *Recorder) EvidenceStatus() EvidenceStatus {
	r.mu.Lock()
	completed := false
	select {
	case <-r.closeDone:
		completed = true
	default:
	}
	status := EvidenceStatus{
		AcceptedEvents:       r.count,
		LocallyDurableEvents: r.durableCount,
		Durability:           r.durability(),
		WitnessConfigured:    r.anchors != nil,
		WitnessRequired:      r.options.RequireWitness,
		Closed:               completed,
		Err: errors.Join(
			r.keyErr,
			r.provenanceErr,
			r.failure,
			r.closeErr,
		),
	}
	// Admission holds r.mu while publishing to the anchor runner. Sample
	// that runner in the same lock order so receipts cannot get ahead of
	// the local counters. Anchor callbacks run outside the runner lock.
	stats := r.AnchorStats()
	r.mu.Unlock()
	status.LastWitness = stats.LastReceipt
	if status.LastWitness != nil {
		status.WitnessedEvents = status.LastWitness.Checkpoint.EventCount
		// A tree head describes the records before the head while its signature
		// also commits to the head's own chain hash.
		status.WitnessedTreeSize = status.LastWitness.Checkpoint.Size + 1
	}
	if stats.Failed > 0 || stats.Dropped > 0 {
		status.Err = errors.Join(
			status.Err,
			fmt.Errorf(
				"%w: %d witness publication(s) failed and %d were dropped",
				ErrWitnessRequired,
				stats.Failed,
				stats.Dropped,
			),
			stats.Err,
		)
	}
	return status
}

// WaitForWitness waits until an Anchor acknowledges a tree head covering at
// least eventCount events. A successful Anchor return is an acknowledgement by
// that adapter; callers must still decide whether its custody and persistence
// properties are trustworthy.
func (r *Recorder) WaitForWitness(
	ctx context.Context,
	eventCount uint64,
) (WitnessReceipt, error) {
	if ctx == nil {
		return WitnessReceipt{}, errors.New("teleop/audit: nil witness context")
	}
	if err := ctx.Err(); err != nil {
		return WitnessReceipt{}, err
	}
	// The runner is immutable after construction. A blocked store must
	// never prevent callers from canceling an independent witness wait.
	if r.anchors == nil {
		return WitnessReceipt{}, ErrWitnessRequired
	}
	return r.anchors.wait(ctx, eventCount)
}

func (r *Recorder) startCheckpointTimer() {
	if r.options.CheckpointInterval <= 0 {
		return
	}
	r.checkpointTimerMu.Lock()
	defer r.checkpointTimerMu.Unlock()
	if r.checkpointStarted || r.checkpointStopping {
		return
	}
	r.checkpointStarted = true
	r.checkpointStop = make(chan struct{})
	r.checkpointDone = make(chan struct{})
	go r.runCheckpointTimer(
		r.options.CheckpointInterval,
		r.checkpointStop,
		r.checkpointDone,
	)
}

func (r *Recorder) runCheckpointTimer(
	interval time.Duration,
	stop <-chan struct{},
	done chan<- struct{},
) {
	defer close(done)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			r.mu.Lock()
			if !r.closed && r.failure == nil && r.started {
				reason := ""
				switch {
				case r.sinceCheckpoint > 0:
					reason = "interval"
				case r.shouldRetryWitnessLocked():
					r.witnessRetryCount++
					reason = "witness retry"
				}
				if reason != "" {
					if err := r.checkpointLocked(reason); err != nil {
						// This timer has no caller. Surface the sticky error through
						// EvidenceStatus, the next operation and Close.
						r.rememberFailureLocked(err)
					}
				}
			}
			r.mu.Unlock()
		case <-stop:
			return
		}
	}
}

func (r *Recorder) shouldRetryWitnessLocked() bool {
	if r.anchors == nil || r.lastAnchorAttempt == nil ||
		r.witnessRetryCount >= maxIdleWitnessRetries ||
		r.lastAnchorAttempt.EventCount != r.count {
		return false
	}
	return r.anchors.retryState(*r.lastAnchorAttempt) == anchorRetryEligible
}

func (r *Recorder) stopCheckpointTimer() {
	r.checkpointTimerMu.Lock()
	if r.checkpointStopping {
		done := r.checkpointDone
		r.checkpointTimerMu.Unlock()
		if done != nil {
			<-done
		}
		return
	}
	r.checkpointStopping = true
	if !r.checkpointStarted {
		r.checkpointTimerMu.Unlock()
		return
	}
	close(r.checkpointStop)
	done := r.checkpointDone
	r.checkpointTimerMu.Unlock()
	<-done
}

// Checkpoint forces a tree head immediately; WithSigner makes it signed.
// Callers should invoke it at moments worth being able to prove later, such as
// arming, an emergency stop, or a handover between operators. It returns
// ErrSessionRequired until the first event binds the recorder to a controller
// session.
func (r *Recorder) Checkpoint(reason string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrClosed
	}
	if r.failure != nil {
		return errors.Join(ErrFailed, r.failure)
	}
	if !r.started {
		return ErrSessionRequired
	}
	if err := r.startLocked(); err != nil {
		return r.failLocked(err)
	}
	if err := r.checkpointLocked(reason); err != nil {
		return r.failLocked(err)
	}
	return nil
}

// CheckpointAndWait writes a checkpoint across the recorder's configured local
// flush/Sync barrier and waits until Anchor acknowledges that exact head or a
// later head from this recorder whose Merkle prefix includes it. Unlike
// WaitForWitness, this barrier cannot be satisfied by an older checkpoint that
// happens to carry the same event count.
//
// ctx bounds only the external acknowledgement wait. Once the local checkpoint
// has been written and queued, cancellation cannot retract it.
func (r *Recorder) CheckpointAndWait(
	ctx context.Context,
	reason string,
) (WitnessReceipt, error) {
	if ctx == nil {
		return WitnessReceipt{}, fmt.Errorf("%w: nil checkpoint context", teleop.ErrInvalidState)
	}
	if err := ctx.Err(); err != nil {
		return WitnessReceipt{}, err
	}

	var (
		anchors  *anchorRunner
		baseline AnchorStats
		target   Checkpoint
	)
	err := func() error {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.closed {
			return ErrClosed
		}
		if r.failure != nil {
			return errors.Join(ErrFailed, r.failure)
		}
		if !r.started {
			return ErrSessionRequired
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.startLocked(); err != nil {
			return r.failLocked(err)
		}
		anchors = r.anchors
		if anchors != nil {
			baseline = anchors.stats()
		}
		var checkpointErr error
		target, checkpointErr = r.writeCheckpointLocked(reason)
		if checkpointErr != nil {
			return r.failLocked(checkpointErr)
		}
		return nil
	}()
	if err != nil {
		return WitnessReceipt{}, err
	}
	if anchors == nil {
		return WitnessReceipt{}, ErrWitnessRequired
	}
	return waitForCheckpointWitness(ctx, anchors, target, baseline)
}

func (r *Recorder) checkpointDueLocked(now time.Time) bool {
	if r.options.CheckpointEvery > 0 && r.sinceCheckpoint >= r.options.CheckpointEvery {
		return true
	}
	if r.options.CheckpointInterval > 0 && !r.lastCheckpoint.IsZero() {
		return now.Sub(r.lastCheckpoint) >= r.options.CheckpointInterval
	}
	return false
}

// checkpointLocked writes a tree head covering every record before it.
func (r *Recorder) checkpointLocked(reason string) error {
	_, err := r.writeCheckpointLocked(reason)
	return err
}

func (r *Recorder) writeCheckpointLocked(reason string) (Checkpoint, error) {
	// JSON replaces malformed bytes in strings. Hash only text that can
	// survive the wire encoding unchanged.
	if !utf8.ValidString(reason) {
		return Checkpoint{}, fmt.Errorf("%w: invalid UTF-8 in checkpoint reason", ErrInvalidEvent)
	}
	now, err := r.now()
	if err != nil {
		return Checkpoint{}, err
	}
	checkpoint := diskRecord{
		Version:    FormatVersion,
		RecordType: "checkpoint",
		RecordedAt: now,
		EventCount: r.count,
		Reason:     reason,
	}
	if err := r.writeLocked(&checkpoint); err != nil {
		return Checkpoint{}, err
	}
	r.checkpointsRecorded++
	r.sinceCheckpoint = 0
	r.lastCheckpoint = checkpoint.RecordedAt
	return r.publishAnchorLocked(checkpoint), nil
}

func (r *Recorder) publishAnchorLocked(record diskRecord) Checkpoint {
	checkpoint := Checkpoint{
		Version:    record.Version,
		RecordType: record.RecordType,
		Session:    r.session,
		Size:       record.TreeSize,
		Root:       record.TreeRoot,
		ChainHead:  record.Hash,
		EventCount: record.EventCount,
		RecordedAt: record.RecordedAt,
		Signature:  record.Signature,
	}
	if r.key != nil {
		checkpoint.SignatureAlgorithm = SignatureAlgorithmEd25519
		checkpoint.KeyID = r.key.id
		checkpoint.PublicKey = hex.EncodeToString(r.key.public)
	}
	if r.anchors != nil {
		if checkpoint.RecordType == "checkpoint" {
			if checkpoint.EventCount != r.witnessRetryCoverage {
				r.witnessRetryCoverage = checkpoint.EventCount
				r.witnessRetryCount = 0
			}
			attempt := checkpoint
			r.lastAnchorAttempt = &attempt
		}
		r.anchors.publish(checkpoint)
	}
	return checkpoint
}

func waitForCheckpointWitness(
	ctx context.Context,
	anchors *anchorRunner,
	target Checkpoint,
	baseline AnchorStats,
) (WitnessReceipt, error) {
	for {
		stats, changed, stopped := anchors.observation()
		if stats.Failed > baseline.Failed {
			return WitnessReceipt{}, errors.Join(ErrWitnessRequired, stats.Err)
		}
		if stats.Dropped > baseline.Dropped {
			return WitnessReceipt{}, fmt.Errorf(
				"%w: %d checkpoint publication(s) were dropped while waiting",
				ErrWitnessRequired,
				stats.Dropped-baseline.Dropped,
			)
		}
		if stats.LastReceipt != nil && checkpointWitnessCovers(
			stats.LastReceipt.Checkpoint,
			target,
		) {
			return *cloneWitnessReceipt(stats.LastReceipt), nil
		}
		if stopped {
			return WitnessReceipt{}, fmt.Errorf(
				"%w: recorder closed before checkpoint %s was acknowledged",
				ErrWitnessRequired,
				target.ChainHead,
			)
		}
		select {
		case <-ctx.Done():
			return WitnessReceipt{}, ctx.Err()
		case <-changed:
		case <-anchors.done:
		}
	}
}

func checkpointWitnessCovers(receipt, target Checkpoint) bool {
	if receipt.Session != target.Session || receipt.EventCount < target.EventCount {
		return false
	}
	if target.ChainHead != "" && receipt.ChainHead == target.ChainHead {
		return true
	}
	// target itself becomes leaf target.Size. A later recorder head with a
	// larger preceding-tree size therefore commits to target in its Merkle root.
	return receipt.Size > target.Size
}

// treeHead builds the statement signed for a manifest, checkpoint, or footer.
func (r *Recorder) treeHead(record diskRecord) TreeHead {
	root, _ := hex.DecodeString(record.TreeRoot)
	return TreeHead{
		Version:    record.Version,
		RecordType: record.RecordType,
		Session:    r.session,
		Size:       record.TreeSize,
		Root:       root,
		ChainHead:  record.Hash,
		EventCount: record.EventCount,
		RecordedAt: record.RecordedAt,
	}
}

func (r *Recorder) requiredWitnessErrorLocked(footer *diskRecord) error {
	if r.anchors == nil {
		return fmt.Errorf("%w: no Anchor is configured", ErrWitnessRequired)
	}
	stats := r.anchors.stats()
	if stats.Failed > 0 || stats.Dropped > 0 {
		return errors.Join(
			fmt.Errorf(
				"%w: %d publication(s) failed and %d were dropped",
				ErrWitnessRequired,
				stats.Failed,
				stats.Dropped,
			),
			stats.Err,
		)
	}
	if footer == nil || stats.LastReceipt == nil {
		return fmt.Errorf("%w: completed footer was not acknowledged", ErrWitnessRequired)
	}
	acknowledged := stats.LastReceipt.Checkpoint
	if acknowledged.RecordType != "footer" ||
		acknowledged.Session != r.session ||
		acknowledged.EventCount != r.count ||
		acknowledged.ChainHead != footer.Hash {
		return fmt.Errorf("%w: final acknowledgement does not cover the footer", ErrWitnessRequired)
	}
	return nil
}
