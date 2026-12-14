package assured_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/action"
	"github.com/open-ships/teleop/assured"
	"github.com/open-ships/teleop/audit"
	"github.com/open-ships/teleop/internal/testutil"
	"github.com/open-ships/teleop/safety"
)

type benchmarkStore struct {
	assured.EvidenceStore
	syncs   atomic.Int64
	elapsed atomic.Int64
}

func (m *benchmarkStore) Sync() error {
	start := time.Now()
	err := m.EvidenceStore.Sync()
	m.elapsed.Add(int64(time.Since(start)))
	m.syncs.Add(1)
	return err
}

// The fake input, permissive policy, witness and output use no external I/O.
// Both stores go through the complete signing and local publication path.
// Use -benchtime=120x for comparable percentiles and bounded fixture size.
func BenchmarkAssuredApply(b *testing.B) {
	for _, name := range []string{"memory", "file"} {
		b.Run(name, func(b *testing.B) {
			mem := &syncStore{}
			path := filepath.Join(b.TempDir(), "evidence.jsonl")
			store := &benchmarkStore{EvidenceStore: mem}
			if name == "file" {
				f, err := assured.CreateFileStore(path)
				if err != nil {
					b.Fatal(err)
				}
				store.EvidenceStore = f
			}
			sink := &acceptingActuator{}
			witness := &witnessAnchor{}
			cfg, public := validConfig(b, store, witness, sink)
			// Fixture-only windows keep the fixed sample valid for the full test.
			cfg.Safety, cfg.Maritime = cfg.Maritime, safety.StrictConfig{}
			cfg.Safety.TransportTimeout = 30 * time.Second
			cfg.Safety.LoopWatchdog = 2 * time.Second
			cfg.Safety.DeadManReactuation = 30 * time.Second
			cfg.Authority.CommandTTL = 500 * time.Millisecond
			cfg.CheckpointInterval = 30 * time.Second
			cfg.CheckpointEvery = 128
			cfg.Processors = []teleop.Processor{action.New(action.OnButton("ready", teleop.ButtonBumperRight, teleop.PhasePressed))}
			src := exactSource(false)
			ctx, cancel := context.WithTimeout(b.Context(), 26*time.Second)
			defer cancel()
			if err := src.Push(ctx, teleop.State{}); err != nil {
				b.Fatal(err)
			}
			s, err := assured.OpenSource(ctx, src, cfg)
			if err != nil {
				b.Fatal(err)
			}
			defer testutil.Close(b, s)
			if err := s.Arm(ctx, "test"); err != nil {
				b.Fatal(err)
			}
			sub, err := s.Subscribe(teleop.SubscriptionOptions{Delivery: teleop.DeliveryLossless})
			if err != nil {
				b.Fatal(err)
			}
			state := teleop.State{}
			state.SetButton(teleop.ButtonBumperRight, true)
			if err := src.Push(ctx, state); err != nil {
				b.Fatal(err)
			}
			for {
				event, err := sub.Next(ctx)
				if err != nil {
					b.Fatal(err)
				}
				if a, ok := event.(action.Event); ok && a.Action == "ready" {
					break
				}
			}
			if err := sub.Close(); err != nil {
				b.Fatal(err)
			}
			req := safety.ApplyRequest{Intent: safety.Command{Name: "fixture"}}
			apply := func() time.Duration {
				start := time.Now()
				result, err := s.Apply(ctx, req)
				elapsed := time.Since(start)
				if err != nil || result.Fallback || result.Acknowledgment == nil || !result.Acknowledgment.Accepted {
					b.Fatalf("invalid sample: %v", err)
				}
				return elapsed
			}
			for range 5 {
				apply()
			}
			startCount, startSyncTime := store.syncs.Load(), store.elapsed.Load()
			b.ReportAllocs()
			var total time.Duration
			samples := make([]time.Duration, 0, 128)
			for b.Loop() {
				elapsed := apply()
				total += elapsed
				samples = append(samples, elapsed)
			}
			calls := len(samples)
			syncs := store.syncs.Load() - startCount
			syncTime := time.Duration(store.elapsed.Load() - startSyncTime)
			slices.Sort(samples)
			quantile := func(percent int) time.Duration { return samples[(calls*percent+99)/100-1] }
			if err := s.Close(); err != nil {
				b.Fatal(err)
			}
			evidence := mem.bytes()
			if name == "file" {
				evidence, err = os.ReadFile(path)
				if err != nil {
					b.Fatal(err)
				}
			}
			_, v, err := audit.Read(bytes.NewReader(evidence), audit.VerifyOptions{PublicKey: public, RequireFooter: true, RequireWitness: true, Witnesses: witness.snapshot()})
			if err != nil || !v.Complete || !v.Trusted {
				b.Fatalf("verification: %v", err)
			}
			b.ReportMetric(float64(quantile(50)), "p50-ns")
			b.ReportMetric(float64(quantile(95)), "p95-ns")
			b.ReportMetric(float64(quantile(99)), "p99-ns")
			b.ReportMetric(float64(syncs)/float64(calls), "syncs/op")
			b.ReportMetric(100*float64(syncTime)/float64(total), "sync-%")
		})
	}
}
