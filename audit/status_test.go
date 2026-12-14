package audit

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/open-ships/teleop/internal/testutil"
)

// The sync method succeeds immediately to isolate the counters in this test.
type snapshotSyncWriter struct{}

func (snapshotSyncWriter) Write(p []byte) (int, error) { return len(p), nil }
func (snapshotSyncWriter) Sync() error                 { return nil }

// Stress the snapshot interface. A receipt may only describe admitted events.
// Repetition increases coverage of the interval between the two locks.
func TestConcurrentWitnessNeverExceedsAdmissionOrSync(t *testing.T) {
	done := make(chan struct{})
	bad := make(chan EvidenceStatus, 1)
	r := NewRecorder(snapshotSyncWriter{}, WithAnchor(AnchorFunc(func(context.Context, Checkpoint) error { return nil })), WithCheckpoints(0, 1), func(o *Options) { o.AnchorQueue = 512 })
	defer testutil.Close(t, r)
	var readers sync.WaitGroup
	for range 6 {
		readers.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				s := r.EvidenceStatus()
				if s.AcceptedEvents < s.WitnessedEvents || s.LocallyDurableEvents < s.WitnessedEvents {
					select {
					case bad <- s:
					default:
					}
					return
				}
				runtime.Gosched()
			}
		})
	}
	defer func() { close(done); readers.Wait() }()
	for i := 1; i <= 384; i++ {
		if err := r.Record(t.Context(), testButtonEvent(uint64(i))); err != nil {
			t.Fatal(err)
		}
		select {
		case st := <-bad:
			t.Fatalf("witnessed %d, accepted %d, durable %d, status error %v", st.WitnessedEvents, st.AcceptedEvents, st.LocallyDurableEvents, st.Err)
		default:
		}
	}
}

// An external acknowledgement wait should not require an unrelated local write.
type blockedEvidenceWriter struct {
	start   chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *blockedEvidenceWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.start); <-w.release })
	return len(p), nil
}

func TestWitnessWaitCancellationDuringLocalWrite(t *testing.T) {
	w := &blockedEvidenceWriter{start: make(chan struct{}), release: make(chan struct{})}
	r := NewRecorder(w, WithAnchor(AnchorFunc(func(context.Context, Checkpoint) error { return nil })))
	recordDone := make(chan error, 1)
	go func() { recordDone <- r.Record(t.Context(), testButtonEvent(1)) }()
	<-w.start
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	waitDone := make(chan error, 1)
	go func() { _, err := r.WaitForWitness(ctx, 1); waitDone <- err }()
	select {
	case err := <-waitDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("witness wait failed unexpectedly: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Error("witness wait still blocked on a local write 500 ms after starting with a 10 ms timeout")
	}
	close(w.release)
	if err := <-recordDone; err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
}

type failingFinalSync struct {
	snapshotSyncWriter
	err error
}

func (w failingFinalSync) Sync() error { return w.err }

func TestWitnessedFooterCannotMaskFinalSyncFailure(t *testing.T) {
	_, key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	fault := errors.New("failed final sync")
	r := NewRecorder(failingFinalSync{err: fault}, WithSigner(key), WithFlushEveryEvent(false),
		WithRequiredWitness(true), WithCheckpoints(0, 0),
		WithAnchor(AnchorFunc(func(context.Context, Checkpoint) error { return nil })))
	if err := r.Record(t.Context(), testButtonEvent(1)); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); !errors.Is(err, fault) || !errors.Is(err, ErrFailed) || errors.Is(err, ErrWitnessRequired) {
		t.Fatalf("Close should report only local durability failure, got %v", err)
	}
	status := r.EvidenceStatus()
	if !status.Closed || !errors.Is(status.Err, fault) || status.LocallyDurableEvents != 0 || status.WitnessedEvents != 1 || status.LastWitness == nil || status.LastWitness.Checkpoint.RecordType != "footer" {
		t.Fatalf("inconsistent final status: %+v", status)
	}
}
