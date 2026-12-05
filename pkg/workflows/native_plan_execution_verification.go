package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
)

// An execution read checks the complete owned family under the installed strict
// CURRENT policy and this executor's current engine before restoring any role.
// Historical READ success is deliberately not consulted or deduplicated here.
// Resume may use this freshly restored immutable input, but later effects still
// require fresh family verification.
func (e *Executor) loadVerifiedNativePlan(ctx context.Context, id string) (*Run, Snapshot, *NativePlanExecution, error) {
	if err := e.ConfigureNativePlanVerification(); err != nil {
		return nil, Snapshot{}, nil, err
	}
	journal, ok := e.Store.(Journal)
	if !ok {
		return nil, Snapshot{}, nil, nil
	}
	store := invocationStore(e.Store)
	if store == nil {
		run, snap, err := journal.Load(ctx, id)
		if err == nil && snap.NativePlan != nil {
			err = nativePlanInvalid()
		}
		return run, snap, nil, err
	}
	run, snap, _, err := store.loadNativePlanCheckpoint(ctx, id)
	if err != nil {
		return nil, snap, nil, err
	}
	engine, _ := e.Agents.(NativePlanEngine)
	verifier := &executionFamilyVerifier{installed: store.currentNativePlanVerifier(), current: executorPlanVerifier{executor: e, engine: engine}}
	if err := store.verifyNativePlan(ctx, id, verifier); err != nil {
		return nil, snap, nil, err
	}
	if snap.NativePlan != nil && verifier.execution == nil {
		return nil, snap, nil, nativePlanInvalid()
	}
	return run, snap, verifier.execution, nil
}

type executionFamilyVerifier struct {
	installed NativePlanVerifier
	current   executorPlanVerifier
	execution *NativePlanExecution
}

func (v *executionFamilyVerifier) VerifyNativePlan(context.Context, *NativePlanCapture, json.RawMessage, Run, Snapshot) error {
	// The family reader always prepares this verifier with its freshly restored
	// capture before any member can be accepted.
	return nativePlanInvalid()
}

func (v *executionFamilyVerifier) PrepareNativePlanVerification(ctx context.Context, capture *NativePlanCapture, raw json.RawMessage, origin string) (NativePlanVerifier, error) {
	if v.installed == nil || v.current.engine == nil || v.current.executor.checkCapturedNativePlanEnvelope(capture) != nil {
		return nil, nativePlanInvalid()
	}
	prepare := func(verifier NativePlanVerifier) (NativePlanVerifier, error) {
		if factory, ok := verifier.(NativePlanVerifierFactory); ok {
			return factory.PrepareNativePlanVerification(ctx, capture, bytes.Clone(raw), origin)
		}
		return verifier, nil
	}
	installed, err := prepare(v.installed)
	if err != nil {
		return nil, nativePlanVerificationError(err)
	}
	if installed == nil {
		return nil, nativePlanInvalid()
	}
	var current NativePlanVerifier
	// An identical process-owned engine needs one source projection. Both
	// executor boundary/workspace checks still run independently for every member.
	if old, ok := v.installed.(executorPlanVerifier); !ok || !sameNativePlanEngine(old.engine, v.current.engine) {
		current, err = prepare(v.current)
		if err != nil {
			return nil, nativePlanVerificationError(err)
		}
		if current == nil {
			return nil, nativePlanInvalid()
		}
	}
	execution := &NativePlanExecution{Capture: capture, Engine: bytes.Clone(raw)}
	legacy := NativePlanVerifierFunc(func(ctx context.Context, actual *NativePlanCapture, engine json.RawMessage, run Run, snap Snapshot) error {
		if actual != capture || v.current.executor.checkCapturedNativePlanEnvelope(capture) != nil {
			return nativePlanInvalid()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := installed.VerifyNativePlan(ctx, actual, bytes.Clone(engine), run, snap); err != nil {
			return nativePlanVerificationError(err)
		}
		if current != nil {
			if err := current.VerifyNativePlan(ctx, actual, bytes.Clone(engine), run, snap); err != nil {
				return nativePlanVerificationError(err)
			}
		}
		if run.ID == origin {
			execution.Entry, execution.ExpectedIdentity = run.WorkflowRef, run.NativePlanSHA
			v.execution = execution
		}
		return nil
	})
	return &preparedRetainedNativePlanVerifier{NativePlanVerifier: legacy, verify: func(ctx context.Context, actual *NativePlanCapture, engine json.RawMessage, member *nativePlanRetainedCheckpoint) error {
		if actual != capture || v.current.executor.checkCapturedNativePlanEnvelope(capture) != nil {
			return nativePlanInvalid()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := verifyNativePlanRetained(ctx, installed, actual, bytes.Clone(engine), member.run, member.snapshot, member); err != nil {
			return nativePlanVerificationError(err)
		}
		if current != nil {
			if err := verifyNativePlanRetained(ctx, current, actual, bytes.Clone(engine), member.run, member.snapshot, member); err != nil {
				return nativePlanVerificationError(err)
			}
		}
		if member.run.ID == origin {
			execution.Entry, execution.ExpectedIdentity = member.run.WorkflowRef, member.run.NativePlanSHA
			v.execution = execution
		}
		return nil
	}}, nil
}

func sameNativePlanEngine(a, b NativePlanEngine) bool {
	return a != nil && b != nil && reflect.TypeOf(a).Comparable() && a == b
}
