package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"unicode/utf8"
)

// DispatchWorkflowStatus reports only the original root's engine lifecycle.
// Succeeded is not application completion, review readiness or publication
// authority. Helpers and application state retain those independent predicates.
type DispatchWorkflowStatus struct {
	Version      int                 `json:"version"`
	Workflow     *DispatchProjection `json:"workflow"`
	PlanIdentity string              `json:"plan_identity"`
	Terminal     bool                `json:"terminal"`
	Succeeded    bool                `json:"succeeded"`
}

func (r *DispatchWorkflowStatus) Validate() error {
	if r == nil || r.Version != 1 || r.Workflow == nil || r.Workflow.Validate() != nil || r.Workflow.Provenance.Purpose != "workflow" || r.Workflow.Provenance.CorrelationKey != "" || len(r.PlanIdentity) != 64 || !hexID(r.PlanIdentity) {
		return fmt.Errorf("invalid enclosing workflow status")
	}
	terminal := dispatchWorkflowTerminal(r.Workflow.Status)
	if r.Terminal != terminal || r.Succeeded != (r.Workflow.Status == RunStatusSucceeded) {
		return fmt.Errorf("enclosing workflow lifecycle differs")
	}
	return nil
}

func dispatchWorkflowTerminal(status string) bool {
	switch status {
	case RunStatusSucceeded, RunStatusFailed, RunStatusCanceled, RunStatusSkipped:
		return true
	default:
		return false
	}
}

func (s *SQLiteStore) DispatchWorkflowStatus(ctx context.Context, runID, expected string, provenance DispatchProvenance) (*DispatchWorkflowStatus, error) {
	if provenance.Purpose != "workflow" || provenance.CorrelationKey != "" {
		return nil, fmt.Errorf("enclosing workflow binding required")
	}
	run, p, err := s.checkedDispatchSession(ctx, runID, expected, provenance)
	if err != nil {
		return nil, err
	}
	result := &DispatchWorkflowStatus{Version: 1, Workflow: p, PlanIdentity: expected, Terminal: dispatchWorkflowTerminal(run.Status), Succeeded: run.Status == RunStatusSucceeded}
	return result, result.Validate()
}

// DispatchWorkflowResult exposes only persisted declared outputs of the original
// finalized root. Ready means readable output, never application completion or
// execution, publication, gate or reuse authority.
type DispatchWorkflowResult struct {
	Version      int                 `json:"version"`
	Workflow     *DispatchProjection `json:"workflow"`
	PlanIdentity string              `json:"plan_identity"`
	Terminal     bool                `json:"terminal"`
	Succeeded    bool                `json:"succeeded"`
	Ready        bool                `json:"ready"`
	Outputs      map[string]any      `json:"outputs,omitempty"`
}

func (r *DispatchWorkflowResult) Validate() error {
	if r == nil {
		return fmt.Errorf("invalid enclosing workflow result")
	}
	status := DispatchWorkflowStatus{Version: r.Version, Workflow: r.Workflow, PlanIdentity: r.PlanIdentity, Terminal: r.Terminal, Succeeded: r.Succeeded}
	if err := status.Validate(); err != nil {
		return err
	}
	if r.Ready && (!r.Succeeded || len(r.Outputs) == 0) || !r.Ready && r.Outputs != nil {
		return fmt.Errorf("enclosing workflow result readiness differs")
	}
	// Bound the Go-encoded result frame at the storage and HTTP boundaries.
	// Unicode escaping is accounted for here; the Python read method checks its
	// actual reserialized frame too, since number spellings can expand there.
	frame := struct {
		Kind   string                  `json:"kind"`
		Result *DispatchWorkflowResult `json:"result"`
	}{"result", r}
	raw, err := json.Marshal(frame)
	wireSize := len(raw)
	// Conservatively account for the Python host's ASCII Unicode escapes.
	for _, runeValue := range string(raw) {
		if runeValue >= 0x7f {
			escaped := 6
			if runeValue > 0xffff {
				escaped = 12
			}
			wireSize += escaped - utf8.RuneLen(runeValue)
		}
	}
	if err != nil || wireSize > 1<<20 {
		return fmt.Errorf("invalid or oversized enclosing workflow result")
	}
	return nil
}

func (s *SQLiteStore) DispatchWorkflowResult(ctx context.Context, runID, expected string, provenance DispatchProvenance) (*DispatchWorkflowResult, error) {
	if provenance.Purpose != "workflow" || provenance.CorrelationKey != "" {
		return nil, fmt.Errorf("enclosing workflow binding required")
	}
	run, p, err := s.checkedDispatchSession(ctx, runID, expected, provenance)
	if err != nil {
		return nil, err
	}
	result := &DispatchWorkflowResult{Version: 1, Workflow: p, PlanIdentity: expected, Terminal: dispatchWorkflowTerminal(run.Status), Succeeded: run.Status == RunStatusSucceeded}
	if result.Succeeded && !run.FinishedAt.IsZero() {
		// Load verifies the retained snapshot/capture; never recapture an installation
		// or reevaluate output expressions (which may refer to credentials).
		_, snap, err := s.Load(ctx, runID)
		if err != nil {
			return nil, err
		}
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
	if err := result.Validate(); err != nil {
		return nil, err
	}
	return result, nil
}
