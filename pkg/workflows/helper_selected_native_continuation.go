package workflows

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

// This observes the original selected session and its complete committed turn
// history. It grants no new selection, reservation, turn or child allowance.
type HelperSelectedNativeContinuationEvidence struct {
	Version            int                               `json:"version"`
	Kind               string                            `json:"kind"`
	ExecutionAuthority string                            `json:"execution_authority"`
	CaptureIdentity    string                            `json:"capture_identity"`
	Continuation       *HelperNativeContinuationEvidence `json:"continuation"`
	Skill              selectedNativeSkill               `json:"skill"`
	Evidence           selectedNativeEvidence            `json:"evidence"`
	Children           []selectedNativeChild             `json:"children"`
	NativePolicy       selectedNativePolicy              `json:"native_policy"`
	Uncertainty        selectedNativeUncertainty         `json:"uncertainty"`
}

func decodeHelperSelectedNativeContinuation(raw []byte) error {
	var request struct {
		Operation string `json:"operation"`
	}
	var fields map[string]json.RawMessage
	if nativePlanStrictJSON(raw, &request) != nil || json.Unmarshal(raw, &fields) != nil || len(fields) != 1 || fields["operation"] == nil || request.Operation != "get_current_selected_native_continuation_v1" {
		return fmt.Errorf("selected native continuation accepts only operation")
	}
	return nil
}

// Extend the same bounded, fresh journal frame with original selected occurrence
// and child rows. The initial attempt is source-derived, never a caller selector.
func readSelectedNativeContinuationFrame(ctx context.Context, tx *sql.Tx, view *helperNativeContinuationView, selection *nativeContinuationSelection) (nativeContinuationFrame, error) {
	frame, err := readNativeContinuationFrame(ctx, tx, view.current.RootRunID, selection)
	if err != nil {
		return nil, err
	}
	attempts, err := continuationAttempts(frame)
	if err != nil {
		return nil, err
	}
	initial, err := continuationCommitted(view, selection.producer, attempts)
	if err != nil {
		return nil, err
	}
	if initial.AgentTask.Input.Skill == nil {
		return nil, fmt.Errorf("selected continuation original skill is missing")
	}
	_, snap, err := view.checkpoint(initial.RunID)
	if err != nil {
		return nil, err
	}
	agent := initial.AgentTask.Reference
	if agent != selection.inputs["agent"] {
		return nil, fmt.Errorf("selected continuation original worker differs")
	}
	queries := []selectedNativeQuery{{"tools", `SELECT invocation_id||char(0)||call_id,json_array(run_id,generation,invocation_id,call_id,server,tool,fingerprint,status),record FROM tool_calls WHERE invocation_id IN(SELECT id FROM messages WHERE worker_id=?) ORDER BY invocation_id,call_id`, []any{agent}}}
	key := skillOccurrencePrefix + actionHash([]any{initial.JobID, initial.StepID, initial.Iteration})
	logical := nativeString(snap.Metadata, "iteration_logical_run_id")
	if logical == "" {
		queries = append(queries, selectedNativeQuery{"skill_occurrence", `SELECT CAST(rowid AS TEXT),json_array(run_id,job_id),record FROM iteration_plans WHERE run_id=? AND job_id=? ORDER BY rowid`, []any{initial.RunID, key}})
	} else {
		queries = append(queries, selectedNativeQuery{"skill_occurrence", `SELECT CAST(p.rowid AS TEXT),json_array(p.run_id,p.job_id),p.record FROM iteration_plans p JOIN runs r ON r.id=p.run_id WHERE p.job_id=? AND (r.id=? OR r.origin_id=?) AND json_extract(CAST(r.snapshot AS TEXT),'$.metadata.iteration_logical_run_id')=? ORDER BY p.rowid`, []any{key, view.current.RootRunID, view.current.RootRunID, logical}})
	}
	count, size := 0, 0
	for _, rows := range frame {
		for _, row := range rows {
			count++
			size += len(row.Key) + len(row.Meta) + len(row.Raw)
		}
	}
	for _, query := range queries {
		if err = readSelectedNativeRows(ctx, tx, frame, query, &count, &size); err != nil {
			return nil, err
		}
	}
	return frame, nil
}

func (s *taskStateService) selectedNativeContinuationFrame(ctx context.Context, view *helperNativeContinuationView, selection *nativeContinuationSelection) (nativeContinuationFrame, error) {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = view.family.checkRows(ctx, tx); err != nil {
		return nil, err
	}
	if err = checkFence(ctx, tx); err != nil {
		return nil, err
	}
	return readSelectedNativeContinuationFrame(ctx, tx, view, selection)
}

func (s *taskStateService) projectSelectedNativeContinuation(ctx context.Context, view *helperNativeContinuationView, selection *nativeContinuationSelection, frame nativeContinuationFrame, engineRaw json.RawMessage, status string) (*HelperSelectedNativeContinuationEvidence, error) {
	if !selection.selected {
		return nil, nativePlanInvalid()
	}
	continuation, err := s.projectNativeContinuationStatus(ctx, view, selection, frame, status)
	if err != nil {
		return nil, err
	}
	attempts, err := continuationAttempts(frame)
	if err != nil {
		return nil, err
	}
	initial, err := continuationCommitted(view, selection.producer, attempts)
	if err != nil {
		return nil, err
	}
	var worker Worker
	if len(frame["worker"]) != 1 || decodeJSONWithNumbers(frame["worker"][0].Raw, &worker) != nil {
		return nil, nativePlanInvalid()
	}
	selected := &selectedNativeFrame{rows: frame, selected: initial, coordinate: fmt.Sprintf("%s/jobs/%s/steps/%s", selection.producer.Workflow, selection.producer.JobID, selection.producer.StepID)}
	if err = s.selectedNativeSource(ctx, view, selected, worker, engineRaw); err != nil {
		return nil, err
	}
	var original WorkerMessage
	if len(frame["messages"]) == 0 || decodeJSONWithNumbers(frame["messages"][0].Raw, &original) != nil {
		return nil, nativePlanInvalid()
	}
	skill, evidence, children, err := selectedNativeLedger(worker, original, frame)
	if err != nil {
		return nil, err
	}
	if len(worker.Skill.Children) != 0 {
		// The original permit and child terminal proof remain original. Each
		// committed parent turn must nevertheless retain its own final accounting,
		// just as completeSkillChildTx requires when that turn completes.
		observations := make(map[string]json.RawMessage, len(frame["observations"]))
		for _, row := range frame["observations"] {
			observations[row.Key] = row.Raw
		}
		for _, message := range continuation.Messages {
			var usage UsageObservation
			if decodeJSONWithNumbers(observations[message.InvocationID+"\x00final"], &usage) != nil || !validContinuationUsage(usage) || usage.CounterBasis != worker.Skill.Profile+"/modelUsage" || !usage.Final || !usage.Complete || usage.CostIncomplete || usage.CounterReset {
				return nil, fmt.Errorf("selected continuation turn accounting remains incomplete")
			}
		}
	}
	evidence.Basis = "original-selected-session"
	out := &HelperSelectedNativeContinuationEvidence{Version: 1, Kind: "helper-selected-native-continuation-v1", ExecutionAuthority: "none", CaptureIdentity: view.capture.Identity(), Continuation: continuation, Skill: skill, Evidence: evidence, Children: children, NativePolicy: selectedNativePolicy{NativeEffortProfile: worker.Definition.NativeEffortProfile, TaskPolicy: continuation.AppliedPolicy}, Uncertainty: selectedNativeUncertainty{FailureClass: worker.FailureClass}}
	if worker.Definition.NativePolicy != nil {
		out.NativePolicy.NativePolicyIdentity = actionHash(worker.Definition.NativePolicy)
	}
	raw, err := json.Marshal(out)
	if err != nil || len(raw) > 1<<20 {
		return nil, fmt.Errorf("selected continuation evidence exceeds protocol bound")
	}
	return out, ctx.Err()
}

func (s *taskStateService) readHelperSelectedNativeContinuation(ctx context.Context, invocation *helperInvocation) (*HelperSelectedNativeContinuationEvidence, error) {
	entry, engineRaw, err := s.selectedNativeDependencyView(ctx, invocation)
	if err != nil {
		return nil, err
	}
	selection, err := selectNativeContinuationKind(ctx, entry, true)
	if err != nil {
		return nil, err
	}
	frame, err := s.selectedNativeContinuationFrame(ctx, entry, selection)
	if err != nil {
		return nil, err
	}
	out, err := s.projectSelectedNativeContinuation(ctx, entry, selection, frame, engineRaw, "idle")
	if err != nil {
		return nil, err
	}
	final, _, err := s.selectedNativeDependencyView(ctx, invocation)
	if err != nil {
		return nil, err
	}
	if *entry.current != *final.current || entry.capture.Identity() != final.capture.Identity() {
		return nil, fmt.Errorf("selected continuation ownership or source changed")
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = s.checkSelectedNativeContinuation(ctx, tx, entry, final, selection, frame); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *taskStateService) checkSelectedNativeContinuation(ctx context.Context, tx *sql.Tx, entry, final *helperNativeContinuationView, selection *nativeContinuationSelection, frame nativeContinuationFrame) error {
	if err := entry.family.checkRows(ctx, tx); err != nil {
		return err
	}
	if err := final.family.checkRows(ctx, tx); err != nil {
		return err
	}
	if err := checkFence(ctx, tx); err != nil {
		return err
	}
	if err := checkEffectAdmission(ctx, tx, entry.current.RuntimeOwner.RunID); err != nil {
		return err
	}
	var admitted string
	if err := tx.QueryRowContext(ctx, "SELECT run_id FROM admission_requests WHERE request_id=?", entry.current.Provenance.AdmissionRequestID()).Scan(&admitted); err != nil || admitted != entry.current.RootRunID {
		return fmt.Errorf("selected continuation admission changed: %v", err)
	}
	var finalizing bool
	if err := tx.QueryRowContext(ctx, "SELECT finalizing FROM executions WHERE run_id=? AND generation=?", entry.current.RuntimeOwner.RunID, entry.current.RuntimeOwner.Generation).Scan(&finalizing); err != nil || finalizing {
		return fmt.Errorf("selected continuation owner is finalizing: %v", err)
	}
	again, err := readSelectedNativeContinuationFrame(ctx, tx, entry, selection)
	if err != nil {
		return err
	}
	if actionHash(frame) != actionHash(again) {
		return fmt.Errorf("selected continuation journal, worker, message, child or usage changed")
	}
	return ctx.Err()
}
