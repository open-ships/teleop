package safety_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/safety"
)

func permitThrough(expiry time.Time) safety.PolicyDecision {
	return safety.PolicyDecision{Permit: true, PolicyID: "test", Subject: "test", Authorization: "test", ExpiresAt: expiry}
}

func TestPreviousLeaseMustSurvivePreflight(t *testing.T) {
	for _, delay := range []time.Duration{49 * time.Millisecond, 50 * time.Millisecond, 75 * time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var firstExpiry time.Time
				var recordingSecond atomic.Bool
				policy := safety.CommandPolicyFunc(func(ctx context.Context, r safety.PolicyRequest) (safety.PolicyDecision, error) {
					switch r.Command.Name {
					case "one":
						firstExpiry = r.EvaluatedAt.Add(time.Millisecond * 50)
						return permitThrough(firstExpiry), nil
					case "two":
						if r.PreviousApplied == nil || r.PreviousApplied.Name != "one" || !r.EvaluatedAt.Before(firstExpiry) {
							return safety.PolicyDecision{}, errors.New("wrong baseline")
						}
						recordingSecond.Store(true)
					}
					return permitThrough(r.EvaluatedAt.Add(time.Minute)), nil
				})
				base := &memoryEvidence{}
				a := newFakeActuator()
				evidence := safety.EvidenceFunc(func(ctx context.Context, r safety.EvidenceRecord) (safety.EvidenceID, error) {
					if r.Kind == safety.EvidenceIntent && recordingSecond.CompareAndSwap(true, false) {
						time.Sleep(delay)
					}
					return base.Commit(ctx, r)
				})
				auth := policyAuthority(t, policy, evidence, a)
				if out, err := auth.Apply(t.Context(), safety.ApplyRequest{Intent: safety.Command{Name: "one"}}); err != nil || out.Fallback {
					t.Fatalf("first request: %+v %v", out, err)
				}
				out, err := auth.Apply(t.Context(), safety.ApplyRequest{Intent: safety.Command{Name: "two"}})
				commands := a.snapshot()
				last := commands[len(commands)-1]
				if delay < 50*time.Millisecond {
					if err != nil || last.Fallback || last.Command.Name != "two" {
						t.Fatalf("valid predecessor: %+v %v", out, err)
					}
				} else if !errors.Is(err, safety.ErrCommandPolicy) || !out.FallbackAcknowledged || !last.Fallback {
					t.Fatalf("expired predecessor: %+v %v", out, err)
				}
			})
		})
	}
}

func TestAuthorityUsesConfiguredClockForLeases(t *testing.T) {
	for _, length := range []time.Duration{time.Hour * 24, -time.Hour * 24} {
		t.Run(length.String(), func(t *testing.T) {
			now := time.Now().Add(length)
			a := newFakeActuator()
			policy := safety.CommandPolicyFunc(func(ctx context.Context, r safety.PolicyRequest) (safety.PolicyDecision, error) {
				return permitThrough(r.EvaluatedAt.Add(time.Minute)), nil
			})
			auth, err := safety.NewAuthority(safety.AuthorityConfig{Now: func() time.Time { return now }, EngineeredSafeState: safety.Command{Name: "safe"}, Policy: policy, CommandTTL: time.Second}, &memoryEvidence{}, a, safety.WithCommandTimeout(time.Second))
			if err != nil {
				t.Fatal(err)
			}
			if err = auth.Bind(t.Context(), newAuthorityTestSource()); err != nil {
				t.Fatalf("bind failed: %v", err)
			}
			if err = auth.Arm(t.Context(), "test"); err != nil {
				t.Fatal(err)
			}
			out, err := auth.Apply(t.Context(), safety.ApplyRequest{Intent: safety.Command{Name: "test"}})
			if err != nil || out.Fallback {
				t.Fatalf("live command failed: %v", err)
			}
		})
	}
}

type panicPolicyError struct{}

func (panicPolicyError) Error() string { panic("bad formatter") }

func TestPolicyFailureCannotInvokeAdapterFormatterBeforeFallback(t *testing.T) {
	a := newFakeActuator()
	p := safety.CommandPolicyFunc(func(context.Context, safety.PolicyRequest) (safety.PolicyDecision, error) {
		return safety.PolicyDecision{}, panicPolicyError{}
	})
	auth := policyAuthority(t, p, &memoryEvidence{}, a)
	out, err := auth.Apply(t.Context(), safety.ApplyRequest{Intent: safety.Command{Name: "test"}})
	if !errors.Is(err, safety.ErrCommandPolicy) || !out.Fallback || out.Acknowledgment == nil || !out.Acknowledgment.Accepted {
		t.Fatal("policy refusal must acknowledge fallback even for a broken error formatter")
	}
}

func TestChangedInputAfterLiveAcknowledgmentRequiresRearm(t *testing.T) {
	for _, fault := range []string{"accepted", "failed"} {
		t.Run(fault, func(t *testing.T) {
			a := newFakeActuator()
			src := newAuthorityTestSource()
			src.caps = teleop.Capabilities{AuditGrade: teleop.AuditExactBackendStream, Controls: []teleop.ControlDescriptor{{ID: teleop.ButtonBumperLeft, Kind: teleop.ControlButton}}}
			profile := safety.DefaultStrictConfig(teleop.ButtonBumperLeft)
			profile.CommandTimeout, profile.TransportTimeout, profile.LoopWatchdog = time.Second, time.Second, time.Second
			guard, err := safety.NewStrict(profile)
			if err != nil {
				t.Fatal(err)
			}
			b := &memoryEvidence{}
			var once atomic.Bool
			state := teleop.State{}
			state.SetButton(teleop.ButtonBumperLeft, true)
			evidence := safety.EvidenceFunc(func(ctx context.Context, r safety.EvidenceRecord) (safety.EvidenceID, error) {
				if r.Kind == safety.EvidenceAcknowledged && r.Actuator != nil && !r.Actuator.Fallback && once.CompareAndSwap(false, true) {
					// Model a new committed input before the final post-ack check.
					s := state.Clone()
					s.LeftStick.X = 0.25
					src.setState(s)
					if fault == "failed" {
						a.enqueue(actuatorSendFailure)
					}
				}
				return b.Commit(ctx, r)
			})
			policy := safety.CommandPolicyFunc(func(ctx context.Context, r safety.PolicyRequest) (safety.PolicyDecision, error) {
				// Use a permissive policy to test the Guard independently of baseline checks.
				return permitThrough(r.EvaluatedAt.Add(time.Minute)), nil
			})
			auth, err := safety.NewAuthorityWithGuard(safety.AuthorityConfig{EngineeredSafeState: safety.Command{Name: "safe"}, CommandTTL: time.Second, Policy: policy, RequireAppliedAcknowledgment: true}, guard, evidence, a)
			if err != nil {
				t.Fatal(err)
			}
			if err := auth.Bind(t.Context(), src); err != nil {
				t.Fatal(err)
			}
			if err := auth.Arm(t.Context(), "test"); err != nil {
				t.Fatal(err)
			}
			src.mu.Lock()
			src.now += time.Millisecond
			src.mu.Unlock()
			src.setState(state)
			_, meta := src.SnapshotWithMeta()
			h := teleop.Header{ID: teleop.EventID{Session: src.Session(), Stream: "input", Sequence: meta.Sequence}, ReceivedMonotonic: meta.ReceivedMonotonic}
			auth.Processor().Process(teleop.ObservationEvent{Meta: h, Current: state})
			auth.Processor().Process(teleop.ButtonEvent{Meta: h, Button: teleop.ButtonBumperLeft, Pressed: true})
			req := safety.ApplyRequest{Intent: safety.Command{Name: "test"}}
			first, err := auth.Apply(t.Context(), req)
			if !errors.Is(err, safety.ErrAuthorityRevoked) || errors.Is(err, safety.ErrActuatorUncertain) != (fault == "failed") || first.FallbackAcknowledged != (fault == "accepted") {
				t.Fatalf("bad setup: %v %+v", err, first)
			}
			second, err := auth.Apply(t.Context(), req)
			if err != nil || !second.Fallback || !second.Decision.Has(safety.ReasonNotArmed) {
				t.Errorf("strict Guard failed to inhibit after post-ack fallback, sends %d", len(a.snapshot()))
			}
		})
	}
}

func TestAdapterSupersededSentinelCannotPreserveArm(t *testing.T) {
	a := newFakeActuator()
	var once atomic.Bool
	adapter := safety.ActuatorFunc(func(ctx context.Context, c safety.ActuatorCommand) (safety.ActuatorReceipt, error) {
		if !c.Fallback && once.CompareAndSwap(false, true) {
			return nil, errors.Join(errors.New("test-send-failed"), safety.ErrIntentSuperseded)
		}
		return a.Send(ctx, c)
	})
	auth, _ := newTestAuthority(t, &memoryEvidence{}, adapter)
	if err := auth.Arm(t.Context(), "test"); err != nil {
		t.Fatal(err)
	}
	req := safety.ApplyRequest{Intent: safety.Command{Name: "test"}}
	first, err := auth.Apply(t.Context(), req)
	if !errors.Is(err, safety.ErrActuatorUncertain) || !first.FallbackAcknowledged {
		t.Fatalf("bad setup %v %+v", err, first)
	}
	second, err := auth.Apply(t.Context(), req)
	if err != nil || !second.Fallback || !second.Decision.Has(safety.ReasonNotArmed) {
		t.Error("next live command accepted despite failure after send")
	}
}

func TestMissingActuatorTransitionIsSticky(t *testing.T) {
	base := &memoryEvidence{}
	storeErr := errors.New("missing live acknowledgment")
	e := safety.EvidenceFunc(func(ctx context.Context, r safety.EvidenceRecord) (safety.EvidenceID, error) {
		if r.Kind == safety.EvidenceAcknowledged && !r.Actuator.Fallback {
			return "", storeErr
		}
		return base.Commit(ctx, r)
	})
	a := policyAuthority(t, safety.CommandPolicyFunc(func(_ context.Context, r safety.PolicyRequest) (safety.PolicyDecision, error) {
		return permitThrough(r.EvaluatedAt.Add(time.Minute)), nil
	}), e, newFakeActuator())
	out, err := a.Apply(t.Context(), safety.ApplyRequest{Intent: safety.Command{Name: "test"}})
	if !errors.Is(err, storeErr) || !out.FallbackAcknowledged {
		t.Fatalf("recovery: %+v %v", out, err)
	}
	if err := a.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(a.EvidenceError(), storeErr) {
		t.Fatalf("evidence error cleared: %v", a.EvidenceError())
	}
}

type blockedError struct {
	release chan struct{}
	called  atomic.Bool
}

func (e *blockedError) Error() string {
	e.called.Store(true)
	<-e.release
	return "formatter blocked"
}

type failedMarshaler struct{ err error }

func (p failedMarshaler) MarshalJSON() ([]byte, error) { return nil, p.err }

func TestFallbackDoesNotFormatExternalFailures(t *testing.T) {
	for _, stage := range []string{"payload", "policy", "intent", "send", "sent", "await"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cause := &blockedError{release: make(chan struct{})}
				defer close(cause.release)
				req := safety.ApplyRequest{Intent: safety.Command{Name: "test"}}
				if stage == "payload" {
					req.Intent.Payload = failedMarshaler{cause}
				}
				policy := safety.CommandPolicyFunc(func(ctx context.Context, r safety.PolicyRequest) (safety.PolicyDecision, error) {
					if stage == "policy" {
						return safety.PolicyDecision{}, cause
					}
					return permitThrough(r.EvaluatedAt.Add(time.Minute)), nil
				})
				base := &memoryEvidence{}
				evidence := safety.EvidenceFunc(func(ctx context.Context, r safety.EvidenceRecord) (safety.EvidenceID, error) {
					if r.Applied != nil && r.Applied.Name == "test" &&
						((stage == "intent" && r.Kind == safety.EvidenceIntent) || (stage == "sent" && r.Kind == safety.EvidenceSent)) {
						return "", cause
					}
					return base.Commit(ctx, r)
				})
				a := newFakeActuator()
				actuator := safety.ActuatorFunc(func(ctx context.Context, c safety.ActuatorCommand) (safety.ActuatorReceipt, error) {
					if !c.Fallback {
						switch stage {
						case "send":
							return nil, cause
						case "await":
							return safety.ReceiptFunc(func(context.Context) (safety.ActuatorAcknowledgment, error) {
								return safety.ActuatorAcknowledgment{}, cause
							}), nil
						}
					}
					return a.Send(ctx, c)
				})
				auth := policyAuthority(t, policy, evidence, actuator)
				before := len(a.snapshot())
				done := make(chan struct{})
				go func() {
					defer close(done)
					res, err := auth.Apply(t.Context(), req)
					if !errors.Is(err, cause) || err.Error() == "" {
						t.Error("Apply must retain the cause and provide stable diagnostics")
					}
					acknowledged := res.Fallback && res.Acknowledgment != nil && res.Acknowledgment.Accepted
					if !res.FallbackAcknowledged && !acknowledged {
						t.Error("fallback was not acknowledged")
					}
				}()
				synctest.Wait()
				select {
				case <-done:
				default:
					t.Fatal("blocked waiting for a diagnostic")
				}
				commands := a.snapshot()[before:]
				if cause.called.Load() || len(commands) == 0 || !commands[len(commands)-1].Fallback {
					t.Fatal("expected fallback without calling Error")
				}
			})
		})
	}
}

func TestLastIssuanceCallbackCannotExtendPredecessor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stall atomic.Bool
		config := safety.AuthorityConfig{
			CommandTTL: time.Second, EngineeredSafeState: safety.Command{Name: "safe"},
			Now: func() time.Time {
				now := time.Now().Add(24 * time.Hour)
				if stall.Swap(false) {
					// Return the correct sample, but only after its baseline expired.
					time.Sleep(50 * time.Millisecond)
				}
				return now
			},
			Policy: safety.CommandPolicyFunc(func(ctx context.Context, r safety.PolicyRequest) (safety.PolicyDecision, error) {
				if r.Command.Name == "one" {
					return permitThrough(r.EvaluatedAt.Add(50 * time.Millisecond)), nil
				}
				return permitThrough(r.EvaluatedAt.Add(time.Minute)), nil
			}),
		}
		base := &memoryEvidence{}
		evidence := safety.EvidenceFunc(func(ctx context.Context, r safety.EvidenceRecord) (safety.EvidenceID, error) {
			if r.Kind == safety.EvidenceIntent && r.Applied.Name == "two" {
				stall.Store(true)
			}
			return base.Commit(ctx, r)
		})
		a := newFakeActuator()
		auth, err := safety.NewAuthority(config, evidence, a, safety.WithCommandTimeout(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if err := auth.Bind(t.Context(), newAuthorityTestSource()); err != nil {
			t.Fatal(err)
		}
		if err := auth.Arm(t.Context(), "test"); err != nil {
			t.Fatal(err)
		}
		if res, err := auth.Apply(t.Context(), safety.ApplyRequest{Intent: safety.Command{Name: "one"}}); err != nil || res.Fallback {
			t.Fatalf("first apply: %+v %v", res, err)
		}
		n := len(a.snapshot())
		res, err := auth.Apply(t.Context(), safety.ApplyRequest{Intent: safety.Command{Name: "two"}})
		sent := a.snapshot()[n:]
		if !errors.Is(err, safety.ErrCommandPolicy) || len(sent) != 1 || !sent[0].Fallback || !res.FallbackAcknowledged {
			t.Fatalf("apply: %+v %v, sends=%+v", res, err, sent)
		}
	})
}
