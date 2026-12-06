package workflows

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
)

// Only the two positive recovery fixtures opt into the existing per-family
// comparison interface. The base fixture and its mutation callbacks deliberately
// keep their factoryless path. No successful observation survives a family read.
type positiveContinuationPreparedEngine struct {
	*nativeDependencyOccurrenceEngine
	prepared atomic.Int64
	members  atomic.Int64
}

func preparePositiveContinuationFixture(t *testing.T, e *Executor) *positiveContinuationPreparedEngine {
	t.Helper()
	original, ok := e.Agents.(*nativeDependencyOccurrenceEngine)
	if !ok {
		t.Fatal("positive continuation requires its original fixture engine")
	}
	prepared := &positiveContinuationPreparedEngine{nativeDependencyOccurrenceEngine: original}
	e.Agents = prepared
	return prepared
}

func (e *positiveContinuationPreparedEngine) PrepareNativePlanVerification(ctx context.Context, capture *NativePlanCapture, raw json.RawMessage, origin string) (NativePlanVerifier, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	controls, roles, policy, err := e.NativePlanControls(ctx, capture, raw)
	if err != nil {
		return nil, err
	}
	projection, err := capture.PrepareEnvelopeSnapshotVerification(ctx, "workflows/main.yml", origin, controls)
	if err != nil {
		return nil, err
	}
	e.prepared.Add(1)
	return &positiveContinuationPreparedVerifier{engine: e, original: projection.BindEngineVerification(e.source, raw, roles, policy)}, nil
}

type positiveContinuationPreparedVerifier struct {
	engine   *positiveContinuationPreparedEngine
	original NativePlanVerifier
}

func (v *positiveContinuationPreparedVerifier) current(ctx context.Context, capture *NativePlanCapture, raw json.RawMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// The original fixture's current policy/identity guard still runs for EVERY
	// member, independently of the immutable source projection prepared above.
	if _, _, _, err := v.engine.NativePlanControls(ctx, capture, raw); err != nil {
		return err
	}
	v.engine.members.Add(1)
	return nil
}

func (v *positiveContinuationPreparedVerifier) VerifyNativePlan(ctx context.Context, capture *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	if err := v.current(ctx, capture, raw); err != nil {
		return err
	}
	return v.original.VerifyNativePlan(ctx, capture, raw, run, snap)
}

func (v *positiveContinuationPreparedVerifier) verifyNativePlanRetained(ctx context.Context, capture *NativePlanCapture, raw json.RawMessage, member *nativePlanRetainedCheckpoint) error {
	if err := v.current(ctx, capture, raw); err != nil {
		return err
	}
	// Keep the existing private retained-member/witness comparisons and final
	// store fences; this wrapper never exposes or manufactures a checkpoint.
	return verifyNativePlanRetained(ctx, v.original, capture, raw, member.run, member.snapshot, member)
}

func TestPositiveContinuationPreparedFixtureKeepsIndependentReadsAndGuards(t *testing.T) {
	e, store, _, req := nativeContinuationFixture(t, func(context.Context, *taskStateService, ActionContext) error { return nil })
	if _, ok := e.Agents.(NativePlanVerifierFactory); ok {
		t.Fatal("base fixture unexpectedly lost its factoryless coverage")
	}
	engine := preparePositiveContinuationFixture(t, e)
	ctx, cancel, end := continuationOriginalEnd(t, t.Context())
	defer cancel()
	req.callerDeadline = end
	run, err := e.Run(ctx, req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded {
		t.Fatal("actual original fixture", run, err)
	}
	if engine.prepared.Load() == 0 || engine.members.Load() <= engine.prepared.Load() {
		t.Fatal("family did not retain its original member comparisons", engine.prepared.Load(), engine.members.Load())
	}
	// Each ordinary store read must prepare anew, not reuse a prior success.
	for i := 0; i < 2; i++ {
		before := engine.prepared.Load()
		if _, _, err = store.Load(ctx, run.ID); err != nil || engine.prepared.Load() <= before {
			t.Fatal("independent read reused preparation", i, err)
		}
	}
	_, snap, err := store.Load(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	capture, raw := req.NativePlan.Capture, req.NativePlan.Engine
	prepared, err := engine.PrepareNativePlanVerification(ctx, capture, raw, run.OriginID)
	if err != nil || prepared.VerifyNativePlan(ctx, capture, raw, *run, snap) != nil {
		t.Fatal("actual retained member", err)
	}
	for _, injury := range []string{"current-policy", "engine", "capture", "roles", "definition", "occurrence", "canceled"} {
		t.Run(injury, func(t *testing.T) {
			current, supplied, engineRaw := ctx, capture, raw
			changed := snap
			switch injury {
			case "current-policy":
				engine.denied = true
				defer func() { engine.denied = false }()
			case "engine":
				engineRaw = json.RawMessage(`{"fixture":"foreign"}`)
			case "capture":
				copy := *capture
				supplied = &copy
			case "roles":
				changed.Roles = json.RawMessage(`{"foreign":true}`)
			case "definition":
				changed.Definitions = map[string]*Workflow{}
			case "occurrence":
				copy := *changed.NativePlan
				copy.Occurrence = nil
				changed.NativePlan = &copy
			case "canceled":
				var stop context.CancelFunc
				current, stop = context.WithCancel(ctx)
				stop()
			}
			if err := prepared.VerifyNativePlan(current, supplied, engineRaw, *run, changed); err == nil {
				t.Fatal("prepared comparison accepted drift", injury)
			}
		})
	}
	if _, err := engine.PrepareNativePlanVerification(ctx, capture, json.RawMessage(`{"fixture":"foreign"}`), run.OriginID); err == nil {
		t.Fatal("foreign engine acquired preparation")
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	if _, err := engine.PrepareNativePlanVerification(canceled, capture, raw, run.OriginID); err == nil {
		t.Fatal("canceled caller acquired preparation")
	}
	if err := prepared.VerifyNativePlan(ctx, capture, raw, *run, snap); err != nil {
		t.Fatal("injuries changed the original member", err)
	}
}
