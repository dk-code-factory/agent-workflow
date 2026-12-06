package workflows

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// DispatchSessionResult contains one bound native task's structured value and
// controller-owned evidence. It excludes text, prompts, snapshots and arbitrary
// workflow outputs. Model output cannot supply Policy or the chosen model.
type DispatchSessionResult struct {
	SelectedRole     string                    `json:"selected_role,omitempty"`
	DefinitionName   string                    `json:"definition_name,omitempty"`
	DefinitionSHA256 string                    `json:"definition_sha256,omitempty"`
	TaskAttemptID    string                    `json:"task_attempt_id,omitempty"`
	InvocationID     string                    `json:"invocation_id,omitempty"`
	Version          int                       `json:"version"`
	Session          *DispatchProjection       `json:"session"`
	PlanIdentity     string                    `json:"plan_identity"`
	Ready            bool                      `json:"ready"`
	PhysicalRunID    string                    `json:"physical_run_id,omitempty"`
	Agent            string                    `json:"agent,omitempty"`
	Model            string                    `json:"model,omitempty"`
	Structured       json.RawMessage           `json:"structured,omitempty"`
	Effort           *NativeTaskEffortEvidence `json:"effort,omitempty"`
	Policy           *NativeTaskPolicyEvidence `json:"policy,omitempty"`
}

// DispatchSessionExecution reads bootstrap inputs by an exact admission key.
// It grants no access until the restored engine verifies the retained family.
func (s *SQLiteStore) DispatchSessionExecution(ctx context.Context, request, expected string) (*NativePlanExecution, error) {
	var id string
	if err := s.db.QueryRowContext(ctx, "SELECT run_id FROM admission_requests WHERE request_id=?", request).Scan(&id); err != nil {
		return nil, err
	}
	return s.ReadNativePlanExecution(ctx, id, expected)
}

func (s *SQLiteStore) checkedDispatchSession(ctx context.Context, runID, expected string, provenance DispatchProvenance) (*Run, *DispatchProjection, error) {
	if provenance.CorrelationKey == "" && provenance.Purpose != "workflow" {
		return nil, nil, fmt.Errorf("bound dispatcher session required")
	}
	if err := provenance.Validate(provenance.Skill); err != nil {
		return nil, nil, err
	}
	run, snap, err := s.Load(ctx, runID)
	if err != nil {
		return nil, nil, err
	}
	p, err := s.dispatchProjection(ctx, run, snap)
	if err != nil {
		return nil, nil, err
	}
	if run.OriginID != run.ID || p.Provenance != provenance || run.NativePlanSHA != expected || snap.NativePlan == nil || snap.NativePlan.SHA256 != expected || snap.RequestID != provenance.AdmissionRequestID() {
		return nil, nil, fmt.Errorf("dispatcher session binding differs")
	}
	return run, p, nil
}

// DispatchSessionResult reads a single explicitly bound workflow/job/step. The
// durable native dispatch and original message provide result and policy, even
// if a workflow output contains a forged tool_policy value. Ambiguous physical
// occurrences fail closed instead of choosing an unrelated iteration.
func (s *SQLiteStore) DispatchSessionResult(ctx context.Context, runID, expected string, provenance DispatchProvenance) (*DispatchSessionResult, error) {
	if provenance.Purpose == "workflow" || provenance.Purpose == IterIdentityCapturePurpose {
		return nil, fmt.Errorf("enclosing workflow results require root status")
	}
	run, p, err := s.checkedDispatchSession(ctx, runID, expected, provenance)
	if err != nil {
		return nil, err
	}
	out := &DispatchSessionResult{Version: 1, Session: p, PlanIdentity: expected}
	if provenance.Purpose == "clarification" {
		return nil, fmt.Errorf("clarification results require durable gate reads")
	}
	attempts, err := s.Attempts(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	var selected *Attempt
	for _, a := range attempts {
		if a.JobID != provenance.ResultJob || a.StepID != provenance.ResultStep || a.AgentTask == nil || a.Status != RunStatusSucceeded {
			continue
		}
		physical, _, err := s.Load(ctx, a.RunID)
		if err != nil {
			return nil, err
		}
		if physical.OriginID != run.ID || physical.WorkflowRef != provenance.ResultWorkflow {
			continue
		}
		if selected != nil && (selected.RunID != a.RunID || selected.Iteration != a.Iteration || selected.AgentTask.Operation != a.AgentTask.Operation) {
			return nil, fmt.Errorf("ambiguous dispatcher result occurrence")
		}
		copy := a
		selected = &copy
	}
	if selected == nil {
		if run.Status == RunStatusSucceeded {
			return nil, fmt.Errorf("bound result selection has no completed native occurrence")
		}
		return out, nil
	}
	manager := &WorkerManager{Store: s}
	worker, err := manager.Get(ctx, run.ID, selected.AgentTask.Reference)
	if err != nil {
		return nil, err
	}
	messages, err := manager.Messages(ctx, run.ID, worker.ID)
	if err != nil {
		return nil, err
	}
	message, err := completedDispatchMessage(selected.AgentTask.Operation, messages)
	if err != nil {
		return nil, err
	}
	if message.TaskAttemptID != selected.ID && message.TaskAttemptID != selected.TaskAttemptID {
		return nil, fmt.Errorf("dispatcher native attempt differs")
	}
	if d := selected.AgentTask.Input.Definition; (d != nil && d.NativeEffortProfile != "" || worker.Definition != nil && worker.Definition.NativeEffortProfile != "") && (d == nil || NativeTaskDefinitionIdentity(d) != NativeTaskDefinitionIdentity(worker.Definition)) {
		return nil, fmt.Errorf("%w: dispatcher native effort definition differs", ErrActionIntegrity)
	}
	if err = validateRetainedNativeTaskEffort(worker, message); err != nil {
		return nil, err
	}
	if err = validateRetainedNativeTaskPolicy(worker, message); err != nil {
		return nil, err
	}
	if provenance.Purpose == "validation" && message.Result.TaskPolicy == nil {
		return nil, fmt.Errorf("validation result requires independent native policy receipt")
	}
	value, err := dispatchStructuredOutput(message, selected.AgentTask)
	if err != nil {
		return nil, err
	}
	out.Structured, err = json.Marshal(value)
	if err != nil {
		return nil, err
	}
	// Native output validation stores structured objects; null is not a typed result.
	if string(out.Structured) == "null" {
		return nil, fmt.Errorf("dispatcher native structured result is null")
	}
	if worker.Definition == nil || worker.Definition.Bytes == "" {
		return nil, fmt.Errorf("dispatcher result lacks admitted definition identity")
	}
	sum := sha256.Sum256([]byte(worker.Definition.Bytes))
	out.DefinitionName = worker.Definition.Name
	out.DefinitionSHA256 = hex.EncodeToString(sum[:])
	out.TaskAttemptID = message.TaskAttemptID
	out.InvocationID = message.ID
	out.Ready = true
	out.PhysicalRunID = selected.RunID
	out.Agent = worker.ID
	out.SelectedRole = worker.Role
	if provenance.NativeRole != "" && worker.Role != provenance.NativeRole {
		return nil, fmt.Errorf("dispatcher native result role differs")
	}
	out.Effort = message.Result.TaskEffort
	out.Policy = message.Result.TaskPolicy
	if provenance.NativeRole != "" && out.Policy != nil && out.Policy.NativeRole != provenance.NativeRole {
		return nil, fmt.Errorf("dispatcher native policy role differs")
	}
	// The admitted dispatch records the effective chosen model before provider
	// effects. Provider/model outputs and usage observations cannot replace it.
	out.Model = selected.AgentTask.Input.Model
	if out.Model == "" && selected.AgentTask.Input.Definition != nil {
		out.Model = selected.AgentTask.Input.Definition.Model
	}
	if out.Effort != nil && out.Effort.Model != out.Model {
		return nil, fmt.Errorf("dispatcher effort model differs")
	}
	if out.Model == "" {
		return nil, fmt.Errorf("dispatcher result lacks admitted model identity")
	}

	return out, nil
}

// DispatchSessionGates grants only the verified session's original family. The
// existing durable gate records retain physical identity, immutable question,
// lifecycle history and accepted/consumed answers; no answer operation is added.
func (s *SQLiteStore) DispatchSessionGates(ctx context.Context, runID, expected string, provenance DispatchProvenance) ([]ExternalInputGate, error) {
	run, _, err := s.checkedDispatchSession(ctx, runID, expected, provenance)
	if err != nil {
		return nil, err
	}
	gates, err := s.Inputs(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	for _, g := range gates {
		switch g.State {
		case "pending", "accepted", "consumed", "canceled", "replaced":
		default:
			return nil, fmt.Errorf("unsupported retained dispatcher gate state")
		}
		if (g.State == "accepted" || g.State == "consumed") && g.Answer == nil {
			return nil, fmt.Errorf("dispatcher gate lacks its retained answer")
		}
		physical, _, err := s.Load(ctx, g.RunID)
		if err != nil {
			return nil, err
		}
		if g.OriginID != run.ID || physical.OriginID != run.ID {
			return nil, fmt.Errorf("dispatcher gate family differs")
		}
	}
	return gates, nil
}

// DispatchGateProjection retains only authorized input records alongside their
// immutable session identity. It adds no gate-answer authority.
type DispatchGateProjection struct {
	Version      int                 `json:"version"`
	Session      *DispatchProjection `json:"session"`
	PlanIdentity string              `json:"plan_identity"`
	Gates        []ExternalInputGate `json:"gates"`
}

// Follow only the deterministic continuation chain rooted in the admitted
// operation. Unrelated later successes cannot supply a dispatcher result.
func completedDispatchMessage(operation string, messages []WorkerMessage) (WorkerMessage, error) {
	byOperation := make(map[string]WorkerMessage, len(messages))
	for _, message := range messages {
		if _, exists := byOperation[message.RequestID]; exists {
			return WorkerMessage{}, fmt.Errorf("ambiguous dispatcher native message")
		}
		byOperation[message.RequestID] = message
	}
	for remaining := len(messages); remaining > 0; remaining-- {
		message, ok := byOperation[operation]
		if !ok {
			break
		}
		if message.Status == RunStatusSucceeded {
			// An admitted repair operation is just as authoritative as an
			// original turn; read-only validation still requires its receipt.
			return message, nil
		}
		if message.ID == "" || message.Status != RunStatusFailed || message.UnsafeFailureClass != "" && message.UnsafeFailureClass != "canceled" {
			break
		}
		operation = actionHash([]any{message.ID, "explicit-session-continuation"})
	}
	return WorkerMessage{}, fmt.Errorf("dispatcher result lacks completed native message")
}

func dispatchStructuredOutput(message WorkerMessage, dispatch *AgentTaskDispatch) (any, error) {
	value, ok := message.Result.Outputs["structured"]
	if !ok {
		// Repairs can return raw text: the step validates it after the worker
		// commits its message. Recheck that original value with the admitted
		// contract instead of trusting a workflow output or another message.
		if dispatch.Input.Output == nil {
			return nil, fmt.Errorf("dispatcher native result lacks structured output")
		}
		validated := ValidateAgentStructuredOutput(nativeString(message.Result.Outputs, "text"), dispatch.Input.Output)
		if !validated.Valid {
			return nil, fmt.Errorf("dispatcher native result lacks valid structured output")
		}
		value = validated.Structured
	}
	return value, nil
}
