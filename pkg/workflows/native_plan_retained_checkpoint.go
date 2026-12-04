package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

// nativePlanRetainedCheckpoint is one freshly decoded, unexposed physical
// checkpoint. Its graph cannot be obtained through this interface. It is never
// stored on a public Snapshot or reused by a later store observation.
type nativePlanRetainedCheckpoint struct {
	run       Run
	snapshot  Snapshot
	canonical *nativeSnapshotDefinitions
	weight    nativeSnapshotWeightDebit
	encoding  nativeSnapshotEncoding
	family    *nativePlanFamilyComparison
}

// nativePlanRetainedVerifier optionally keeps an already configured verifier's
// comparison closed over an unexposed checkpoint. Existing verifiers continue
// through VerifyNativePlan, which permanently ends canonical reuse first.
type nativePlanRetainedVerifier interface {
	verifyNativePlanRetained(context.Context, *NativePlanCapture, json.RawMessage, *nativePlanRetainedCheckpoint) error
}

// matchesEngine compares controls without handing mutable retained data to the
// engine. This comparison itself grants no admission or execution authority.
func (m *nativePlanRetainedCheckpoint) matchesEngine(identity, origin string, roles json.RawMessage, execution runtimeexec.Policy) bool {
	return m != nil && identity == m.run.NativePlanSHA && m.snapshot.NativePlan != nil && m.snapshot.NativePlan.SHA256 == identity && m.run.OriginID == origin && bytes.Equal(roles, m.snapshot.Roles) && reflect.DeepEqual(execution, m.snapshot.Execution)
}

// verifyEnvelopeSnapshot performs the same witness/source comparisons using
// this observation's private graph. Arbitrary caller-created snapshots retain
// the existing public verification path.
func (m *nativePlanRetainedCheckpoint) verifyEnvelopeSnapshot(ctx context.Context, verifier *NativePlanEnvelopeSnapshotVerifier) error {
	if m == nil || verifier == nil {
		return nativePlanInvalid()
	}
	if m.canonical == nil {
		return verifier.Verify(ctx, m.run, m.snapshot)
	}
	if err := verifyNativePlanOccurrenceWitnessRetained(m.run, m.snapshot, m.canonical, &m.weight, &m.encoding); err != nil {
		return err
	}
	return verifier.verifySourcesRetained(ctx, m.run, m.snapshot, m.canonical, m.family)
}

func verifyNativePlanRetained(ctx context.Context, verifier NativePlanVerifier, capture *NativePlanCapture, engine json.RawMessage, run Run, snap Snapshot, member *nativePlanRetainedCheckpoint) error {
	if member != nil {
		if retained, ok := verifier.(nativePlanRetainedVerifier); ok {
			return retained.verifyNativePlanRetained(ctx, capture, engine, member)
		}
		// The callback can mutate or retain any of the graph's references. Its
		// later comparisons must never use a table from before that exposure.
		member.canonical = nil
		member.weight = nativeSnapshotWeightDebit{}
		member.encoding = nativeSnapshotEncoding{}
		if member.family != nil {
			member.family.clear()
		}
		member.family = nil
	}
	return verifier.VerifyNativePlan(ctx, capture, engine, run, snap)
}

type preparedRetainedNativePlanVerifier struct {
	NativePlanVerifier
	verify func(context.Context, *NativePlanCapture, json.RawMessage, *nativePlanRetainedCheckpoint) error
}

func (v *preparedRetainedNativePlanVerifier) verifyNativePlanRetained(ctx context.Context, capture *NativePlanCapture, engine json.RawMessage, member *nativePlanRetainedCheckpoint) error {
	return v.verify(ctx, capture, engine, member)
}

// The fresh checkpoint has already proved the first compact table's full
// hydration and canonical round-trip while its graph remained private. Repeat
// the original first allowance/refusal pass, then perform the final compaction
// on copied normalized fields at its original budget/cancellation point.
func normalizeRetainedEnvelopeDefinitions(ctx context.Context, all map[string]*Workflow) (any, error) {
	if _, err := compactNativeDefinitions(ctx, all); err != nil {
		return nil, err
	}
	return compactNativeDefinitionsMode(ctx, all, true)
}

// BindEngineVerification constructs a comparison over already-derived engine
// controls. It is not a successful report or execution admission. Public
// verification keeps the complete caller-supplied Snapshot path; only the
// workflows-owned family reader can provide an unexposed retained checkpoint.
func (v *NativePlanEnvelopeSnapshotVerifier) BindEngineVerification(identity string, engine, roles json.RawMessage, execution runtimeexec.Policy) NativePlanVerifier {
	return &nativePlanEnvelopeEngineVerifier{projection: v, identity: identity, engine: bytes.Clone(engine), roles: bytes.Clone(roles), execution: execution}
}

type nativePlanEnvelopeEngineVerifier struct {
	projection    *NativePlanEnvelopeSnapshotVerifier
	identity      string
	engine, roles json.RawMessage
	execution     runtimeexec.Policy
}

func (v *nativePlanEnvelopeEngineVerifier) VerifyNativePlan(ctx context.Context, actual *NativePlanCapture, record json.RawMessage, run Run, snap Snapshot) error {
	if v.projection == nil || actual != v.projection.capture || !bytes.Equal(record, v.engine) || v.identity != run.NativePlanSHA || snap.NativePlan == nil || snap.NativePlan.SHA256 != v.identity || run.OriginID != v.projection.origin || !bytes.Equal(v.roles, snap.Roles) || !reflect.DeepEqual(v.execution, snap.Execution) {
		return fmt.Errorf("invalid_native_plan_verification")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return v.projection.Verify(ctx, run, snap)
}

func (v *nativePlanEnvelopeEngineVerifier) verifyNativePlanRetained(ctx context.Context, actual *NativePlanCapture, record json.RawMessage, member *nativePlanRetainedCheckpoint) error {
	if v.projection == nil || actual != v.projection.capture || !bytes.Equal(record, v.engine) || !member.matchesEngine(v.identity, v.projection.origin, v.roles, v.execution) {
		return fmt.Errorf("invalid_native_plan_verification")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return member.verifyEnvelopeSnapshot(ctx, v.projection)
}
