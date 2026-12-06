package workflows

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
)

// DispatchWorkflowReadExpected contains comparisons, not a verified snapshot or
// admission authority. Each method independently verifies the actual retained
// family and original capture before consuming these expected values.
type DispatchWorkflowReadExpected struct {
	PlanIdentity    string
	Provenance      DispatchProvenance
	PackageDigest   string
	Inputs          map[string]any
	SecretRefs      map[string]string
	Entry           string
	SourceIdentity  string
	EngineSHA256    string
	CaptureIdentity string
}

func (e *Executor) readDispatcherWorkflow(ctx context.Context, id string, expected DispatchWorkflowReadExpected) (*Run, Snapshot, *DispatchProjection, error) {
	// Freeze comparison data for the whole caller-owned observation. No retry
	// may reread maps which an arbitrary verifier callback could have changed.
	raw, err := json.Marshal(expected)
	if err != nil || len(raw) > 1<<20 {
		return nil, Snapshot{}, nil, fmt.Errorf("original workflow read binding differs")
	}
	var frozen DispatchWorkflowReadExpected
	if decodeJSONWithNumbers(raw, &frozen) != nil {
		return nil, Snapshot{}, nil, fmt.Errorf("original workflow read binding differs")
	}
	_, bounded := ctx.Deadline()
	for {
		if err := ctx.Err(); err != nil {
			return nil, Snapshot{}, nil, err
		}
		run, snap, projection, err := e.readDispatcherWorkflowOnce(ctx, id, frozen)
		if !bounded || (!errors.Is(err, errDispatcherWorkflowLifecycleAdvanced) && !errors.Is(err, errHelperObservationAdvanced)) {
			return run, snap, projection, err
		}
		// Discard every old value and redo ALL installed/current/source/admission
		// verification under this SAME deadline. No partial projection is returned.
	}
}

func (e *Executor) readDispatcherWorkflowOnce(ctx context.Context, id string, expected DispatchWorkflowReadExpected) (*Run, Snapshot, *DispatchProjection, error) {
	if err := ctx.Err(); err != nil {
		return nil, Snapshot{}, nil, err
	}
	fail := func() (*Run, Snapshot, *DispatchProjection, error) {
		return nil, Snapshot{}, nil, fmt.Errorf("original workflow read binding differs")
	}
	if expected.Provenance.Purpose != "workflow" || expected.Provenance.CorrelationKey != "" || expected.Provenance.Validate(expected.Provenance.Skill) != nil || len(expected.PlanIdentity) != 64 || !hexID(expected.PlanIdentity) || len(expected.SourceIdentity) != 64 || !hexID(expected.SourceIdentity) || len(expected.EngineSHA256) != 64 || !hexID(expected.EngineSHA256) {
		return fail()
	}
	// Detach caller-owned comparison maps before any verifier can reenter.
	raw, err := json.Marshal(expected)
	if err != nil || len(raw) > 1<<20 {
		return fail()
	}
	var detached DispatchWorkflowReadExpected
	if decodeJSONWithNumbers(raw, &detached) != nil {
		return fail()
	}
	expected = detached
	store := invocationStore(e.Store)
	if store == nil {
		return fail()
	}
	var admitted string
	if err = store.db.QueryRowContext(ctx, "SELECT run_id FROM admission_requests WHERE request_id=?", expected.Provenance.AdmissionRequestID()).Scan(&admitted); err != nil {
		return nil, Snapshot{}, nil, err
	}
	if id == "" {
		id = admitted
	}
	if id != admitted {
		return fail()
	}
	var budget *CallerDeadline
	var captureRun string
	var captureFence identityCaptureFence
	if expected.CaptureIdentity != "" {
		if err = store.db.QueryRowContext(ctx, "SELECT run_id FROM admission_requests WHERE request_id=?", IdentityCaptureProvenance(expected.Provenance).AdmissionRequestID()).Scan(&captureRun); err != nil {
			return nil, Snapshot{}, nil, err
		}
		captureFence, err = store.identityCaptureReadFence(ctx, captureRun)
		if err != nil {
			return nil, Snapshot{}, nil, err
		}
		budget, err = store.DispatcherIdentityCaptureDeadline(ctx, expected.Provenance, expected.CaptureIdentity)
		if err != nil {
			return nil, Snapshot{}, nil, err
		}
	}
	family, err := store.newHelperIdentityFamily(ctx, id, id)
	if err != nil {
		return nil, Snapshot{}, nil, err
	}
	view := &verifiedNativePlanRead{id: id, identity: family}
	_, _, bound, err := e.loadVerifiedNativePlanRead(ctx, id, view)
	if err != nil {
		return nil, Snapshot{}, nil, err
	}
	// Arbitrary verifier callbacks may retain the graph they saw. Decode only
	// the private original SQL bytes consumed by the full family proof. A new
	// SELECT could contain unverified intermediate data restored before the
	// final fence (ABA), so it cannot supply any output or definition here.
	run, snap, origin, err := decodeDispatcherWorkflowRoot(family, id)
	if err != nil {
		return nil, Snapshot{}, nil, err
	}
	if origin != id {
		return fail()
	}
	if run == nil || bound == nil || run.ID != id || run.OriginID != id || run.NativePlanSHA != expected.PlanIdentity || snap.NativePlan == nil || snap.NativePlan.SHA256 != expected.PlanIdentity || snap.RequestID != expected.Provenance.AdmissionRequestID() || bound.ExpectedIdentity != expected.PlanIdentity || bound.Entry != expected.Entry || bound.Capture == nil || bound.Capture.Identity() != expected.SourceIdentity || digestBytes(bound.Engine) != expected.EngineSHA256 || !JSONValuesEqual(snap.Inputs, expected.Inputs) || !JSONValuesEqual(snap.SecretRefs, expected.SecretRefs) {
		return fail()
	}
	if expected.CaptureIdentity != "" && !JSONValuesEqual(snap.CallerDeadline, budget) {
		return fail()
	}
	projection, err := store.dispatchProjection(ctx, run, snap)
	if err != nil {
		return nil, Snapshot{}, nil, err
	}
	if projection.Provenance != expected.Provenance || projection.Package.Digest != expected.PackageDigest {
		return fail()
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, Snapshot{}, nil, err
	}
	defer tx.Rollback()
	var finalAdmission string
	if err = tx.QueryRowContext(ctx, "SELECT run_id FROM admission_requests WHERE request_id=?", expected.Provenance.AdmissionRequestID()).Scan(&finalAdmission); err != nil {
		return nil, Snapshot{}, nil, err
	}
	if finalAdmission != id {
		return fail()
	}
	if captureRun != "" {
		var admittedCapture string
		if err = tx.QueryRowContext(ctx, "SELECT run_id FROM admission_requests WHERE request_id=?", IdentityCaptureProvenance(expected.Provenance).AdmissionRequestID()).Scan(&admittedCapture); err != nil {
			return nil, Snapshot{}, nil, err
		}
		var rawRecord, rawSnapshot []byte
		var after identityCaptureFence
		if err = tx.QueryRowContext(ctx, "SELECT record,snapshot,generation,owner FROM runs WHERE id=?", captureRun).Scan(&rawRecord, &rawSnapshot, &after.generation, &after.owner); err != nil {
			return nil, Snapshot{}, nil, err
		}
		after.record, after.snapshot = sha256.Sum256(rawRecord), sha256.Sum256(rawSnapshot)
		if admittedCapture != captureRun || after != captureFence {
			return fail()
		}
	}
	if err = family.checkPublicWorkflowRows(ctx, tx); err != nil {
		return nil, Snapshot{}, nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, Snapshot{}, nil, err
	}
	return run, snap, projection, nil
}

func decodeDispatcherWorkflowRoot(family *helperIdentityFamilyRead, id string) (*Run, Snapshot, string, error) {
	if family == nil || family.origin != id {
		return nil, Snapshot{}, "", nativePlanInvalid()
	}
	row, ok := family.rows[id]
	if !ok || row.origin != id {
		return nil, Snapshot{}, "", nativePlanInvalid()
	}
	run, snap, err := decodeNativePlanCheckpoint(row.record, row.snapshot, row.generation, row.owner, true)
	if err != nil || run.ID != id {
		return nil, Snapshot{}, "", nativePlanInvalid()
	}
	return run, snap, row.origin, nil
}

func (e *Executor) LookupDispatcherWorkflow(ctx context.Context, expected DispatchWorkflowReadExpected) (*DispatchProjection, error) {
	_, _, projection, err := e.readDispatcherWorkflow(ctx, "", expected)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	return projection, err
}

func (e *Executor) ReadDispatcherWorkflowStatus(ctx context.Context, id string, expected DispatchWorkflowReadExpected) (*DispatchWorkflowStatus, error) {
	run, _, projection, err := e.readDispatcherWorkflow(ctx, id, expected)
	if err != nil {
		return nil, err
	}
	result := &DispatchWorkflowStatus{Version: 1, Workflow: projection, PlanIdentity: expected.PlanIdentity, Terminal: dispatchWorkflowTerminal(run.Status), Succeeded: run.Status == RunStatusSucceeded}
	if err = result.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func (e *Executor) ReadDispatcherWorkflowResult(ctx context.Context, id string, expected DispatchWorkflowReadExpected) (*DispatchWorkflowResult, error) {
	run, snap, projection, err := e.readDispatcherWorkflow(ctx, id, expected)
	if err != nil {
		return nil, err
	}
	result := &DispatchWorkflowResult{Version: 1, Workflow: projection, PlanIdentity: expected.PlanIdentity, Terminal: dispatchWorkflowTerminal(run.Status), Succeeded: run.Status == RunStatusSucceeded}
	if result.Succeeded && !run.FinishedAt.IsZero() {
		root := snap.Definitions[run.WorkflowRef]
		if root == nil {
			return nil, fmt.Errorf("captured root workflow missing")
		}
		if root.On.WorkflowCall != nil && len(root.On.WorkflowCall.Outputs) > 0 {
			result.Outputs = make(map[string]any, len(root.On.WorkflowCall.Outputs))
			for key := range root.On.WorkflowCall.Outputs {
				value, present := run.Outputs[key]
				if !present {
					return nil, fmt.Errorf("declared enclosing workflow result missing")
				}
				result.Outputs[key] = value
			}
			result.Ready = true
		}
	}
	if err = result.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}
