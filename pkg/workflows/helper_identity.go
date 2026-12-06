package workflows

import (
	"context"
	"fmt"
)

// HelperActionCoordinate describes the original action, including on recovery.
// It deliberately excludes credential references and other fingerprint domains.
type HelperActionCoordinate struct {
	Workflow   string `json:"workflow"`
	RunID      string `json:"run_id"`
	JobID      string `json:"job_id"`
	StepID     string `json:"step_id"`
	Iteration  int    `json:"iteration"`
	AttemptID  string `json:"attempt_id"`
	Attempt    int    `json:"attempt"`
	Generation int64  `json:"generation"`
}
type HelperRuntimeOwner struct {
	RunID      string `json:"run_id"`
	Generation int64  `json:"generation"`
}

// HelperCurrentRun binds only this authenticated hook to its retained admission.
// It grants no permission to reuse a task, and attests no execution or result.
type HelperCurrentRun struct {
	Version            int                     `json:"version"`
	Phase              string                  `json:"phase"`
	OriginalAction     HelperActionCoordinate  `json:"original_action"`
	RuntimeOwner       HelperRuntimeOwner      `json:"runtime_owner"`
	RootRunID          string                  `json:"root_run_id"`
	NativePlanIdentity string                  `json:"native_plan_identity"`
	Package            DispatchPackageIdentity `json:"package"`
	Provenance         DispatchProvenance      `json:"provenance"`
}

type helperInvocation struct {
	action HelperActionCoordinate
	phase  string
}

func helperCoordinate(ac ActionContext) HelperActionCoordinate {
	return HelperActionCoordinate{RunID: ac.RunID, JobID: ac.JobID, StepID: ac.StepID, Iteration: ac.Iteration, AttemptID: ac.AttemptID, Attempt: ac.Attempt, Generation: ac.Generation}
}

func (s *SQLiteStore) currentHelperRun(ctx context.Context, invocation *helperInvocation) (*HelperCurrentRun, error) {
	if invocation == nil {
		return nil, fmt.Errorf("current-run identity requires an actual helper invocation")
	}
	f, ok := ctx.Value(fenceKey{}).(executionFence)
	if !ok || f.owner == "" {
		return nil, fmt.Errorf("current-run identity requires execution ownership")
	}
	// Read the actual physical action and current recovery owner independently.
	original, originalSnap, err := s.Load(ctx, invocation.action.RunID)
	if err != nil {
		return nil, err
	}
	active, activeSnap := original, originalSnap
	if f.id != original.ID {
		active, activeSnap, err = s.Load(ctx, f.id)
		if err != nil {
			return nil, err
		}
	}
	// Reuse only an identical physical row freshly loaded within this read.
	// Every distinct original/active/root row still crosses ordinary Load's
	// complete family verification, followed by the same final admission/fence.
	root, snap := original, originalSnap
	if original.OriginID == active.ID {
		root, snap = active, activeSnap
	} else if original.OriginID != original.ID {
		root, snap, err = s.Load(ctx, original.OriginID)
		if err != nil {
			return nil, err
		}
	}
	if original.ID != invocation.action.RunID || active.ID != f.id || root.ID != original.OriginID || root.OriginID != root.ID || active.OriginID != root.ID || snap.NativePlan == nil || root.NativePlanSHA == "" || root.NativePlanSHA != snap.NativePlan.SHA256 {
		return nil, fmt.Errorf("current helper has no verified original native root")
	}
	projection, err := s.dispatchProjection(ctx, root, snap)
	if err != nil {
		return nil, err
	}
	// Independently recover the original admission, including before its start
	// acknowledgement. Never accept the first arriving caller's root label.
	admitted, err := s.DispatchRequest(ctx, projection.Provenance.AdmissionRequestID())
	if err != nil {
		return nil, err
	}
	if admitted.RunID != root.ID || admitted.Package != projection.Package || admitted.Provenance != projection.Provenance {
		return nil, fmt.Errorf("current helper admission binding differs")
	}
	// Verify current ownership after retained-content verification. This is a
	// read boundary, not a lease permitting a later consumer effect.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = checkFence(ctx, tx); err != nil {
		return nil, err
	}
	var finalizing bool
	if err = tx.QueryRowContext(ctx, "SELECT finalizing FROM executions WHERE run_id=? AND generation=?", f.id, f.generation).Scan(&finalizing); err != nil {
		return nil, err
	}
	if finalizing {
		return nil, fmt.Errorf("current-run identity owner is finalizing")
	}
	if err = checkEffectAdmission(ctx, tx, f.id); err != nil {
		return nil, err
	}
	action := invocation.action
	action.Workflow = original.WorkflowRef
	return &HelperCurrentRun{Version: 1, Phase: invocation.phase, OriginalAction: action, RuntimeOwner: HelperRuntimeOwner{f.id, f.generation}, RootRunID: root.ID, NativePlanIdentity: root.NativePlanSHA, Package: projection.Package, Provenance: projection.Provenance}, nil
}
