package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
)

const inspectPriorFinalizerV1 = "inspect-prior-finalizer-v1"

// Select the latest physical attempt before applying the transfer bound. An
// oversized successor must refuse observation, never expose an older success.
const priorFinalizerJournalSQL = `SELECT a.id,a.status,
 CASE WHEN length(a.record)+length(j.record)<=? THEN a.record END,
 CASE WHEN length(a.record)+length(j.record)<=? THEN j.record END,j.revision
 FROM attempts a JOIN action_attempts j ON j.attempt_id=a.id
 WHERE a.id=(SELECT id FROM attempts WHERE run_id=? AND job_id=? AND step_id=? AND iteration=? ORDER BY number DESC LIMIT 1)`

func validateNativeHandleStep(w *Workflow, job string, s Step) error {
	j := w.Jobs[job]
	if s.Effect != ActionExternalMutation || s.CallerDeadline != OriginalContextDeadlineV1 || len(j.Needs) == 0 || j.Uses != "" || j.ForEach != nil || j.Repeat != nil {
		return fmt.Errorf("native handles require a fixed external-mutation helper with original deadline and direct needs")
	}
	switch s.NativeHandles {
	case closeDirectNativeHandlesV1:
		if s.FinalizerStep != "" {
			return fmt.Errorf("native finalizer cannot select another finalizer")
		}
		return nil
	case inspectPriorFinalizerV1:
		if !helperNativeLiteral(s.FinalizerStep, 128, false) || s.ID == "" || s.ID == s.FinalizerStep {
			return fmt.Errorf("prior finalizer requires a fixed earlier step")
		}
		prior, current := -1, -1
		for i, step := range j.Steps {
			if stepID(step, i) == s.ID {
				current = i
			}
			if stepID(step, i) == s.FinalizerStep {
				if prior != -1 || step.NativeHandles != closeDirectNativeHandlesV1 || step.FinalizerStep != "" || step.Protocol != ContainerActionV1 || step.CallerDeadline != OriginalContextDeadlineV1 || step.Effect != ActionExternalMutation || isStepBlock(step) || hasLifecycle(step) {
					return fmt.Errorf("prior finalizer source declaration differs")
				}
				prior = i
			}
		}
		if prior < 0 || current <= prior {
			return fmt.Errorf("prior finalizer must precede the current physical step")
		}
		return nil
	}
	return fmt.Errorf("unsupported native handle declaration")
}

type HelperPriorFinalizerEvidence struct {
	Version            int                          `json:"version"`
	Kind               string                       `json:"kind"`
	ExecutionAuthority string                       `json:"execution_authority"`
	CurrentRun         *HelperCurrentRun            `json:"current_run"`
	FinalizerAction    HelperActionCoordinate       `json:"finalizer_action"`
	NativeHandles      *HelperNativeHandlesEvidence `json:"native_handles"`
}

func decodeHelperPriorFinalizer(raw []byte) error {
	var request struct {
		Operation string `json:"operation"`
	}
	var fields map[string]json.RawMessage
	if nativePlanStrictJSON(raw, &request) != nil || json.Unmarshal(raw, &fields) != nil || len(fields) != 1 || fields["operation"] == nil || request.Operation != "get_current_prior_finalizer_v1" {
		return fmt.Errorf("prior finalizer accepts only operation")
	}
	return nil
}

// This reader derives a historical association from the original source. It
// never issues an original helper capability or calls the close operation.
func (s *taskStateService) readHelperPriorFinalizer(ctx context.Context, invocation *helperInvocation) (*HelperPriorFinalizerEvidence, error) {
	current, err := s.store.currentHelperRun(ctx, invocation)
	if err != nil {
		return nil, err
	}
	if s.executor == nil || s.executor.Workers == nil || current.OriginalAction.RunID != current.RootRunID {
		return nil, fmt.Errorf("prior finalizer requires original root helper")
	}
	view := &verifiedNativePlanRead{id: current.RootRunID}
	_, _, bound, err := s.executor.loadVerifiedNativePlanRead(ctx, view.id, view)
	if err != nil {
		return nil, err
	}
	if bound == nil || bound.ExpectedIdentity != current.NativePlanIdentity || view.run == nil || view.run.ID != current.RootRunID || view.run.OriginID != view.run.ID || view.run.WorkflowRef != current.OriginalAction.Workflow {
		return nil, fmt.Errorf("prior finalizer original root differs")
	}
	raw, ok := bound.Capture.ReadFile(bound.Entry)
	if !ok || bound.Entry != view.run.WorkflowRef {
		return nil, fmt.Errorf("prior finalizer root source unavailable")
	}
	w, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	job, ok := w.Jobs[current.OriginalAction.JobID]
	if !ok {
		return nil, fmt.Errorf("prior finalizer job missing")
	}
	var declaration *Step
	for i := range job.Steps {
		step := &job.Steps[i]
		if stepID(*step, i) == current.OriginalAction.StepID {
			if declaration != nil {
				return nil, fmt.Errorf("ambiguous prior reader")
			}
			declaration = step
		}
	}
	if declaration == nil || declaration.NativeHandles != inspectPriorFinalizerV1 || declaration.Protocol != ContainerActionV1 || validateNativeHandleStep(w, current.OriginalAction.JobID, *declaration) != nil {
		return nil, fmt.Errorf("prior finalizer reader is not source-declared")
	}
	// Running jobs publish their aggregate Steps only after the whole job
	// finishes. The physical journal is authoritative between its two steps.
	var attemptID, attemptStatus string
	var attemptRaw, actionRaw []byte
	var revision int
	if err = s.store.db.QueryRowContext(ctx, priorFinalizerJournalSQL, maxNativeHandleReadBytes, maxNativeHandleReadBytes, current.RootRunID, current.OriginalAction.JobID, declaration.FinalizerStep, current.OriginalAction.Iteration).Scan(&attemptID, &attemptStatus, &attemptRaw, &actionRaw, &revision); err != nil {
		return nil, err
	}
	if len(attemptRaw) == 0 || len(actionRaw) == 0 || len(attemptRaw)+len(actionRaw) > maxNativeHandleReadBytes || attemptStatus != RunStatusSucceeded {
		return nil, fmt.Errorf("prior finalizer journal exceeds bound")
	}
	var attempt Attempt
	var original ActionAttempt
	if decodeJSONWithNumbers(attemptRaw, &attempt) != nil || decodeJSONWithNumbers(actionRaw, &original) != nil || !JSONValuesEqual(attempt, original.Attempt) || original.Revision != revision || original.State != "completed" || attempt.ID != attemptID || attempt.RunID != current.RootRunID || attempt.JobID != current.OriginalAction.JobID || attempt.StepID != declaration.FinalizerStep || attempt.Iteration != current.OriginalAction.Iteration || attempt.Status != RunStatusSucceeded || original.Context.RunID != attempt.RunID || original.Context.JobID != attempt.JobID || original.Context.StepID != attempt.StepID || original.Context.Iteration != attempt.Iteration || original.Context.AttemptID != attempt.ID || original.Context.Attempt != attempt.Number || original.Context.Generation < 1 || original.Context.Generation > current.RuntimeOwner.Generation || original.Contract.Name != containerActionName(bound.Entry, attempt.JobID, attempt.StepID) || !JSONValuesEqual(original.Contract, view.snapshot.ActionContracts[containerActionName(bound.Entry, attempt.JobID, attempt.StepID)]) || original.InputFingerprint != actionHash(original.Input) || original.BindingsFingerprint != actionHash(original.Bindings) {
		return nil, fmt.Errorf("prior finalizer completed action journal differs")
	}
	coordinate := helperCoordinate(original.Context)
	coordinate.Workflow = bound.Entry
	// nativeHandles(false) independently restores the historical source scope,
	// checks all actual messages/workers and durable fences, and joins no runtime.
	historical := &helperInvocation{action: helperCoordinate(original.Context), phase: invocation.phase}
	handles, err := s.nativeHandles(ctx, historical, false)
	if err != nil {
		return nil, err
	}
	if handles == nil || !handles.Finalized || handles.CurrentRun.OriginalAction != coordinate || handles.CurrentRun.RuntimeOwner != current.RuntimeOwner || handles.CaptureIdentity != bound.Capture.Identity() {
		return nil, fmt.Errorf("prior finalizer is not freshly closed and joined")
	}
	after, err := s.store.currentHelperRun(ctx, invocation)
	if err != nil {
		return nil, err
	}
	if *after != *current {
		return nil, fmt.Errorf("prior finalizer reader owner changed")
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = checkFence(ctx, tx); err != nil {
		return nil, err
	}
	var finalAttempt, finalAction []byte
	var finalRevision int
	var finalID, finalStatus string
	if err = tx.QueryRowContext(ctx, priorFinalizerJournalSQL, maxNativeHandleReadBytes, maxNativeHandleReadBytes, current.RootRunID, current.OriginalAction.JobID, declaration.FinalizerStep, current.OriginalAction.Iteration).Scan(&finalID, &finalStatus, &finalAttempt, &finalAction, &finalRevision); err != nil {
		return nil, err
	}
	if finalID != attemptID || finalStatus != attemptStatus || !bytes.Equal(attemptRaw, finalAttempt) || !bytes.Equal(actionRaw, finalAction) || revision != finalRevision {
		return nil, fmt.Errorf("prior finalizer journal changed during observation")
	}
	return &HelperPriorFinalizerEvidence{Version: 1, Kind: "helper-prior-finalizer-v1", ExecutionAuthority: "none", CurrentRun: current, FinalizerAction: coordinate, NativeHandles: handles}, ctx.Err()
}
