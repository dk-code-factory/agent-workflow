package workflows

import (
	"context"
	"fmt"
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
