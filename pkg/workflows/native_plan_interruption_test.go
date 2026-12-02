package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/contextfailure"
)

// Only the pure verifier callback is interrupted. The fixture's real captured
// projection, owned family reader, action journal and recovery wrapper still run.
type interruptingPlanEngine struct {
	NativePlanEngine
	AgentRunner
	before func(context.Context) error
	checks int
}

func (p *interruptingPlanEngine) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, r Run, s Snapshot) error {
	p.checks++
	if p.before != nil {
		if err := p.before(ctx); err != nil {
			return err
		}
	}
	return p.NativePlanEngine.VerifyNativePlan(ctx, c, raw, r, s)
}

func TestRetainedFamilyInterruptionThroughActionRecovery(t *testing.T) {
	for _, envelope := range []bool{false, true} {
		for _, kind := range []string{"cancel", "deadline", "mixed"} {
			for _, boundary := range []string{"context check", "returned interruption", "independent drift"} {
				t.Run(fmt.Sprintf("envelope=%v/%s/%s", envelope, kind, boundary), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						var e *Executor
						var store *SQLiteStore
						var engine *boundExecutionEngine
						var effects *boundCommandBoundary
						var req RunRequest
						if envelope {
							var env *envelopeExecutionEngine
							e, store, env, effects, req = envelopeBoundFixture(t, "jobs: {call: {uses: workflows/child.yml}}\n", "on: {workflow_call: {}}\njobs: {work: {steps: [{run: forbidden-live-command, shell: sh}]}}\n")
							engine = &env.boundExecutionEngine
						} else {
							e, store, engine, effects, req = boundExecutionFixture(t)
						}
						original, err := e.Prepare(t.Context(), req)
						if err != nil {
							t.Fatal(err)
						}
						// Link a physical retained child without running any graph step.
						_, childSnap, err := store.Load(t.Context(), original.ID)
						if err != nil {
							t.Fatal(err)
						}
						child := &Run{ID: reusableChildID(original.ID, "call", 1), OriginID: original.ID, Version: 1,
							WorkflowRef: "workflows/child.yml", Status: RunStatusSucceeded, NativePlanSHA: original.NativePlanSHA}
						childSnap.ReusableInvocation = &reusableInvocation{ParentRunID: original.ID, JobID: "call", Iteration: 1}
						childSnap.NativePlan = nativePlanChildBinding(childSnap.NativePlan)
						e.nativePlan = req.NativePlan
						if err := e.stageNativePlanOccurrence(t.Context(), *child, &childSnap); err != nil {
							t.Fatal(err)
						}
						if err := store.Admit(t.Context(), child, childSnap); err != nil {
							t.Fatal(err)
						}
						if err := e.Agents.(NativePlanEngine).VerifyNativePlan(t.Context(), req.NativePlan.Capture, req.NativePlan.Engine, *child, childSnap); err != nil {
							t.Fatalf("fixture child direct verification: %v; metadata=%v inputs=%v", err, childSnap.Metadata, childSnap.Inputs)
						}
						// Install a different process-owned verifier so the complete installed
						// comparison succeeds before the current-engine callback is reached.
						probe := &interruptingPlanEngine{NativePlanEngine: e.Agents.(NativePlanEngine), AgentRunner: e.Agents}
						e.Agents = probe
						recovery, actionStore := durableExecutor(t, actionSource, nil)
						var calls atomic.Int32
						spec := readSpec(&calls)
						validate := spec.ValidateCheckpoint
						spec.ValidateCheckpoint = func(ctx context.Context, ac ActionContext, cp ActionCheckpoint[actionInput, actionOutput]) error {
							if err := validate(ctx, ac, cp); err != nil {
								return err
							}
							return e.VerifyNativePlan(ctx, original.ID)
						}
						registerTestAction(t, recovery, spec)
						actionRun, err := recovery.Run(t.Context(), RunRequest{Ref: "workflows/main.yml"})
						if err != nil {
							t.Fatal(err)
						}
						_, snap, err := actionStore.Load(t.Context(), actionRun.ID)
						if err != nil {
							t.Fatal(err)
						}
						if err := recovery.configureActions(snap.Definitions); err != nil {
							t.Fatal(err)
						}
						before, err := actionStore.ActionAttempts(t.Context(), actionRun.ID)
						if err != nil || len(before) != 1 || before[0].State != "completed" {
							t.Fatal(before, err)
						}
						retained := actionHash(before)
						preflights := engine.preflights.Load()
						if err := nativePlanReadOnly(t, store, func() error { return recovery.validateActionRecovery(t.Context(), actionRun.ID, snap) }); err != nil {
							t.Fatal("fresh control", err)
						}
						if probe.checks < 2 {
							t.Fatal("fresh control did not verify entire root/child family", probe.checks)
						}
						probe.checks = 0
						var ctx context.Context
						var interrupt context.CancelFunc
						if kind == "deadline" {
							ctx, interrupt = context.WithTimeout(t.Context(), time.Second)
						} else {
							ctx, interrupt = context.WithCancel(t.Context())
						}
						defer interrupt()
						entered := false
						probe.before = func(ctx context.Context) error {
							entered = true
							if kind == "deadline" {
								<-ctx.Done()
							} else {
								interrupt()
							}
							if boundary == "context check" {
								return nil
							}
							cause := ctx.Err()
							if kind == "mixed" {
								cause = errors.Join(cause, context.DeadlineExceeded)
							}
							if boundary == "independent drift" {
								cause = errors.Join(cause, errors.New("PRIVATE_DRIFT_CANARY"))
							}
							return fmt.Errorf("pure current-engine comparison: %w", cause)
						}
						err = nativePlanReadOnly(t, store, func() error { return recovery.validateActionRecovery(ctx, actionRun.ID, snap) })
						if !entered || probe.checks != 1 {
							t.Fatal("interruption did not enter retained comparison", entered, probe.checks, err)
						}
						if boundary == "independent drift" {
							if !errors.Is(err, ErrActionIntegrity) || FailureClass(err) != "action_integrity" || contextfailure.InterruptionOnly(err) {
								t.Fatal("independent drift lost integrity", err)
							}
							if strings.Contains(err.Error(), "PRIVATE_DRIFT_CANARY") {
								t.Fatal("verifier diagnostic leaked", err)
							}
						} else {
							want := context.Canceled
							class := "canceled"
							if kind == "deadline" {
								want = context.DeadlineExceeded
								class = "timeout"
							}
							if kind == "mixed" && boundary == "returned interruption" {
								class = "timeout"
							}
							if !errors.Is(err, want) || !contextfailure.InterruptionOnly(err) || errors.Is(err, ErrActionIntegrity) || FailureClass(err) != class {
								t.Fatal("pure interruption became evidence drift", err, FailureClass(err))
							}
						}
						after, err := actionStore.ActionAttempts(t.Context(), actionRun.ID)
						if err != nil || actionHash(after) != retained || calls.Load() != 1 {
							t.Fatal("recovery mutated or resent original action", after, calls.Load(), err)
						}
						if engine.preflights.Load() != preflights || engine.nativeCalls.Load() != 0 || effects.calls != 0 {
							t.Fatal("verification dispatched engine/effects", engine.preflights.Load(), engine.nativeCalls.Load(), effects.calls)
						}
						probe.before = nil
						if err := nativePlanReadOnly(t, store, func() error { return recovery.validateActionRecovery(t.Context(), actionRun.ID, snap) }); err != nil {
							t.Fatal("fresh retry changed retained evidence", err)
						}
					})
				})
			}
		}
	}
}

func TestMutationHandlerDeadlineRemainsUncertainWithoutResend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, store := durableExecutor(t, actionSource, nil)
		var calls atomic.Int32
		spec := readSpec(&calls)
		spec.Effect = ActionExternalMutation
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		spec.Handler = func(context.Context, ActionContext, actionInput) (ActionResult[actionOutput], error) {
			calls.Add(1)
			<-ctx.Done()
			return ActionResult[actionOutput]{}, ctx.Err()
		}
		registerTestAction(t, e, spec)
		run, err := e.Run(ctx, RunRequest{Ref: "workflows/main.yml"})
		if !errors.Is(err, ErrActionIntegrity) || contextfailure.InterruptionOnly(err) || run.Status != RunStatusNeedsAttention || calls.Load() != 1 {
			t.Fatal("mutation deadline lost uncertainty", run, err, calls.Load())
		}
		records, err := store.ActionAttempts(t.Context(), run.ID)
		if err != nil || len(records) != 1 || records[0].State != "admitted" || records[0].Error == "" {
			t.Fatal("mutation deadline lost original barrier", records, err)
		}
		_, err = e.Resume(t.Context(), run.ID, nil, true)
		if err == nil || !errors.Is(err, ErrActionIntegrity) || calls.Load() != 1 {
			t.Fatal("uncertain mutation resent", err, calls.Load())
		}
	})
}

func TestApplicationActionAdmissionPreservesDeadlineAndMixedInterruption(t *testing.T) {
	for _, phase := range []string{"ready", "bindings"} {
		for _, cause := range []error{context.DeadlineExceeded, errors.Join(context.Canceled, context.DeadlineExceeded)} {
			for _, independent := range []error{nil, ErrActionIntegrity, errors.New("storage failure")} {
				t.Run(fmt.Sprintf("%s/%v/%v", phase, cause, independent), func(t *testing.T) {
					e, store := durableExecutor(t, actionSource, nil)
					var calls atomic.Int32
					spec := readSpec(&calls)
					failure := errors.Join(cause, independent)
					if phase == "ready" {
						e.Ready = func(context.Context) error { return failure }
					} else {
						spec.Bindings = func(context.Context, ActionContext, actionInput) (json.RawMessage, error) { return nil, failure }
					}
					registerTestAction(t, e, spec)
					all, err := e.Load("workflows/main.yml")
					if err != nil {
						t.Fatal(err)
					}
					if err := e.configureActions(all); err != nil {
						t.Fatal(err)
					}
					_, err = e.executeApplicationAction(t.Context(), all["workflows/main.yml"].Jobs["capture"].Steps[0], expressionContext{RunID: "unadmitted", JobID: "capture"})
					if independent == nil {
						if !errors.Is(err, context.DeadlineExceeded) || !contextfailure.InterruptionOnly(err) || errors.Is(err, ErrActionIntegrity) {
							t.Fatal("interruption became integrity before handler", err)
						}
					} else if !errors.Is(err, ErrActionIntegrity) || contextfailure.InterruptionOnly(err) {
						t.Fatal("independent failure cleared", err)
					}
					records, err := store.ActionAttempts(t.Context(), "unadmitted")
					if err != nil || len(records) != 0 || calls.Load() != 0 {
						t.Fatal("interrupted admission dispatched or journaled", records, calls.Load(), err)
					}
				})
			}
		}
	}
}
