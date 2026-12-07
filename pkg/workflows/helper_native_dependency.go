package workflows

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// HelperNativeDependencyEvidence is an authenticated read, not admission or a
// lease. Delivery is configuration; optional observations retain their original
// provider scope and do not attest token-serving or whole-session adherence.
type HelperNativeDependencyEvidence struct {
	Version                  int                           `json:"version"`
	Kind                     string                        `json:"kind"`
	ExecutionAuthority       string                        `json:"execution_authority"`
	CurrentRun               *HelperCurrentRun             `json:"current_run"`
	Coordinate               string                        `json:"coordinate"`
	AttemptID                string                        `json:"attempt_id"`
	TaskAttemptID            string                        `json:"task_attempt_id"`
	Agent                    string                        `json:"agent"`
	InvocationID             string                        `json:"invocation_id"`
	OperationDigest          string                        `json:"operation_digest"`
	DispatchInputDigest      string                        `json:"dispatch_input_digest"`
	DefinitionSHA256         string                        `json:"definition_sha256"`
	DefinitionIdentity       string                        `json:"definition_identity"`
	SkillIdentity            string                        `json:"skill_identity"`
	SessionFingerprint       string                        `json:"session_fingerprint"`
	Delivery                 HelperNativeDelivery          `json:"delivery"`
	StructuredSHA256         string                        `json:"structured_sha256"`
	ProviderModelObservation *helperNativeModelObservation `json:"provider_model_observation,omitempty"`
	Effort                   *NativeTaskEffortEvidence     `json:"effort,omitempty"`
}
type HelperNativeDelivery struct {
	Model  string `json:"model"`
	Effort string `json:"effort"`
	Turns  int    `json:"turns"`
}
type helperNativeModelObservation struct {
	Version            int    `json:"version"`
	Provider           string `json:"provider"`
	Scope              string `json:"scope"`
	Source             string `json:"source"`
	Model              string `json:"model"`
	ProviderVersion    string `json:"provider_version"`
	SessionFingerprint string `json:"session_fingerprint"`
	TurnID             string `json:"turn_id,omitempty"`
	ResponseID         string `json:"response_id,omitempty"`
}

func decodeHelperNativeDependency(raw []byte) error {
	var request struct {
		Operation string `json:"operation"`
	}
	var fields map[string]json.RawMessage
	if nativePlanStrictJSON(raw, &request) != nil || json.Unmarshal(raw, &fields) != nil || len(fields) != 1 || fields["operation"] == nil || request.Operation != "get_current_native_dependency_v1" {
		return fmt.Errorf("native dependency accepts only operation")
	}
	return nil
}

// The capability supplies the original physical helper coordinate. Only its
// captured direct Needs can select a result; neither a caller selector nor a
// workflow output participates. Nested/foreach boundaries remain unsupported.
func (s *taskStateService) readHelperNativeDependency(ctx context.Context, invocation *helperInvocation) (*HelperNativeDependencyEvidence, error) {
	return s.readHelperNativeDependencyBound(ctx, invocation, nil)
}

// v1 supplies no extra projection and retains its original wire and checks.
// v2 receives only fields built inside this same fully fenced observation.
func (s *taskStateService) readHelperNativeDependencyBound(ctx context.Context, invocation *helperInvocation, extra *helperNativeDependencyV2Fields) (*HelperNativeDependencyEvidence, error) {
	current, err := s.store.currentHelperRun(ctx, invocation)
	if err != nil {
		return nil, err
	}
	if s.executor == nil {
		return nil, fmt.Errorf("actual native dependency executor unavailable")
	}
	if err = s.executor.VerifyNativePlan(ctx, current.RuntimeOwner.RunID); err != nil {
		return nil, err
	}
	bound, err := s.store.ReadNativePlanExecution(ctx, current.RootRunID, current.NativePlanIdentity)
	if err != nil {
		return nil, err
	}
	if err = s.executor.checkCapturedNativePlanEnvelope(bound.Capture); err != nil {
		return nil, err
	}
	selected, coordinate, err := s.helperNativeAttempt(ctx, current, bound.Capture)
	if err != nil {
		return nil, err
	}
	manager := &WorkerManager{Store: s.store}
	worker, err := manager.Get(ctx, current.RootRunID, selected.AgentTask.Reference)
	if err != nil {
		return nil, err
	}
	messages, err := manager.Messages(ctx, current.RootRunID, worker.ID)
	if err != nil {
		return nil, err
	}
	message, err := completedDispatchMessage(selected.AgentTask.Operation, messages)
	if err != nil {
		return nil, err
	}
	dispatch := selected.AgentTask
	if worker.ID != dispatch.Reference || worker.RunID != current.RootRunID || worker.Definition == nil || worker.Definition.Bytes == "" || dispatch.Input.Definition == nil || NativeTaskDefinitionIdentity(worker.Definition) != NativeTaskDefinitionIdentity(dispatch.Input.Definition) || actionHash(worker.Skill) != actionHash(dispatch.Input.Skill) || worker.TaskWorkspace != dispatch.Input.Workspace || worker.Role != s.executor.nativeRole() || worker.SessionID == "" || worker.SessionID != message.Result.SessionID || message.WorkerID != worker.ID || (message.TaskAttemptID != selected.ID && (selected.TaskAttemptID == "" || message.TaskAttemptID != selected.TaskAttemptID)) || message.RepairOnly || message.UnsafeFailureClass != "" || message.Result.Status != RunStatusSucceeded || message.Error != "" {
		return nil, fmt.Errorf("native dependency worker/message binding differs")
	}
	if err = validateRetainedNativeTaskEffort(worker, message); err != nil {
		return nil, err
	}
	if err = validateRetainedNativeTaskPolicy(worker, message); err != nil {
		return nil, err
	}
	model := dispatch.Input.Model
	if model == "" {
		model = worker.Definition.Model
	}
	if !helperNativeLiteral(model, 512, false) || message.Model != model || worker.TaskTurns < 1 || dispatch.Input.Turns != 0 && dispatch.Input.Turns != worker.TaskTurns {
		return nil, fmt.Errorf("native dependency delivery binding differs")
	}
	for _, id := range []string{selected.ID, message.TaskAttemptID, worker.ID, message.ID, dispatch.Operation, message.Result.SessionID} {
		if !helperNativeLiteral(id, 256, false) {
			return nil, fmt.Errorf("native dependency identity exceeds bounds")
		}
	}
	if len(dispatch.Operation) != 64 || !hexID(dispatch.Operation) || selected.RepairCount != 0 || len(selected.RepairOutputs) != 0 {
		return nil, fmt.Errorf("native dependency repair is unsupported")
	}
	value, err := dispatchStructuredOutput(message, dispatch)
	if err != nil {
		return nil, err
	}
	if value == nil {
		return nil, fmt.Errorf("native dependency structured result is null")
	}
	structured, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	if _, ok := value.(map[string]any); !ok {
		return nil, fmt.Errorf("native dependency structured result is not an object")
	}
	if admitted, ok := selected.Result.Outputs["structured"]; !ok || !JSONValuesEqual(admitted, value) {
		return nil, fmt.Errorf("native dependency admitted structured result differs")
	}
	observation, err := helperNativeObservation(message.Result)
	if err != nil {
		return nil, err
	}
	if observation != nil && (worker.Role == "codex" && observation.Provider != "codex-app-server" || worker.Role == "claude" && observation.Provider != "claude-sdk") {
		return nil, fmt.Errorf("native dependency observation provider differs from original worker")
	}
	input, err := json.Marshal(dispatch.Input)
	if err != nil {
		return nil, err
	}
	out := &HelperNativeDependencyEvidence{Version: 1, Kind: "helper-native-dependency-v1", ExecutionAuthority: "none", CurrentRun: current, Coordinate: coordinate, AttemptID: selected.ID, TaskAttemptID: message.TaskAttemptID, Agent: worker.ID, InvocationID: message.ID, OperationDigest: dispatch.Operation, DispatchInputDigest: helperNativeSHA(append([]byte("helper-native-dependency-input-v1\x00"), input...)), DefinitionSHA256: helperNativeSHA([]byte(worker.Definition.Bytes)), DefinitionIdentity: NativeTaskDefinitionIdentity(worker.Definition), SessionFingerprint: NativeTaskSessionFingerprint(message.Result.SessionID), Delivery: HelperNativeDelivery{Model: model, Effort: worker.Definition.ReasoningEffort, Turns: worker.TaskTurns}, StructuredSHA256: helperNativeSHA(structured), ProviderModelObservation: observation, Effort: message.Result.TaskEffort}
	if worker.Skill != nil {
		out.SkillIdentity = actionHash(worker.Skill)
	}
	if extra != nil {
		if err = s.projectHelperNativeDependencyV2(ctx, extra, selected, worker, message); err != nil {
			return nil, err
		}
	}
	// Re-read exact original sources after projection; a result is not a lease.
	again, againCoordinate, err := s.helperNativeAttempt(ctx, current, bound.Capture)
	if err != nil {
		return nil, err
	}
	workerAfter, err := manager.Get(ctx, current.RootRunID, worker.ID)
	if err != nil {
		return nil, err
	}
	messagesAfter, err := manager.Messages(ctx, current.RootRunID, worker.ID)
	if err != nil {
		return nil, err
	}
	if againCoordinate != coordinate || actionHash(again) != actionHash(selected) || actionHash(workerAfter) != actionHash(worker) || actionHash(messagesAfter) != actionHash(messages) {
		return nil, fmt.Errorf("native dependency changed during read")
	}
	if extra != nil && extra.ownerAttempt != nil {
		ownerAfter, err := s.helperNativeOriginalAttempt(ctx, selected.RunID, extra.ownerAttempt.ID)
		if err != nil || actionHash(ownerAfter) != actionHash(extra.ownerAttempt) {
			return nil, fmt.Errorf("native dependency v2 message owner changed during read")
		}
	}
	after, err := s.store.currentHelperRun(ctx, invocation)
	if err != nil {
		return nil, err
	}
	if *after != *current {
		return nil, fmt.Errorf("native dependency ownership changed")
	}
	return out, nil
}

func (s *taskStateService) helperNativeAttempt(ctx context.Context, current *HelperCurrentRun, capture *NativePlanCapture) (*Attempt, string, error) {
	fail := func() (*Attempt, string, error) {
		return nil, "", fmt.Errorf("native dependency has no unique committed direct occurrence")
	}
	run, _, err := s.store.Load(ctx, current.OriginalAction.RunID)
	if err != nil {
		return nil, "", err
	}
	raw, ok := capture.ReadFile(run.WorkflowRef)
	if !ok {
		return fail()
	}
	workflow, err := Parse(raw)
	if err != nil {
		return nil, "", err
	}
	job, ok := workflow.Jobs[current.OriginalAction.JobID]
	if !ok || job.Uses != "" || job.ForEach != nil {
		return fail()
	}
	helper := false
	for _, step := range job.Steps {
		if step.ID == current.OriginalAction.StepID && step.Protocol == ContainerActionV1 {
			helper = true
		}
	}
	if !helper {
		return fail()
	}
	actualHelper, err := s.helperNativeOriginalAttempt(ctx, run.ID, current.OriginalAction.AttemptID)
	if err != nil {
		return nil, "", err
	}
	if actualHelper.ID != current.OriginalAction.AttemptID || actualHelper.RunID != run.ID || actualHelper.JobID != current.OriginalAction.JobID || actualHelper.StepID != current.OriginalAction.StepID || actualHelper.Iteration != current.OriginalAction.Iteration || actualHelper.Number != current.OriginalAction.Attempt {
		return fail()
	}
	var selected *Attempt
	coordinate := ""
	for _, name := range job.Needs {
		declared, ok := workflow.Jobs[name]
		if !ok || declared.Uses != "" || declared.ForEach != nil {
			return fail()
		}
		result, ok := run.Jobs[name]
		if !ok {
			return fail()
		}
		if result.Status == RunStatusSkipped {
			continue
		}
		if result.ID != name || result.Status != RunStatusSucceeded || result.Error != "" || result.ChildRunID != "" || result.UnsafeFailureClass != "" || result.WorkerUnsafeFailureClass != "" || len(result.Items) != 0 || len(result.Iterations) == 0 {
			return fail()
		}
		last := result.Iterations[len(result.Iterations)-1]
		if last.Number < 1 || last.Status != result.Status || actionHash(last.Steps) != actionHash(result.Steps) {
			return fail()
		}
		for i, iteration := range result.Iterations {
			if iteration.Number != i+1 {
				return fail()
			}
		}
		for _, step := range declared.Steps {
			if step.Uses != "agent/run" {
				continue
			}
			execution, ok := result.Steps[step.ID]
			if !ok {
				return fail()
			}
			if execution.Status == RunStatusSkipped {
				continue
			}
			if execution.ID != step.ID || execution.Status != RunStatusSucceeded || execution.AttemptID == "" || execution.Error != "" || execution.UnsafeFailureClass != "" || execution.WorkerUnsafeFailureClass != "" || execution.Lifecycle != nil {
				return fail()
			}
			original, err := s.helperNativeOriginalAttempt(ctx, run.ID, execution.AttemptID)
			if err != nil {
				return nil, "", err
			}
			if original == nil || original.RunID != run.ID || original.JobID != name || original.StepID != step.ID || original.Iteration != last.Number || original.Status != RunStatusSucceeded || original.AgentTask == nil || original.Result.AttemptID != execution.AttemptID || actionHash(original.Result) != actionHash(execution) || selected != nil {
				return fail()
			}
			selected = original
			coordinate = fmt.Sprintf("%s/jobs/%s/steps/%s", run.WorkflowRef, name, step.ID)
		}
	}
	if selected == nil {
		return fail()
	}
	return selected, coordinate, nil
}

// Exact committed IDs select rows within this physical run. Do not enumerate
// unrelated root, sibling or child attempts, or choose a latest timestamp.
func (s *taskStateService) helperNativeOriginalAttempt(ctx context.Context, run, id string) (*Attempt, error) {
	var raw []byte
	if err := s.store.db.QueryRowContext(ctx, "SELECT record FROM attempts WHERE id=? AND run_id=?", id, run).Scan(&raw); err != nil {
		return nil, err
	}
	var attempt Attempt
	if err := decodeJSONWithNumbers(raw, &attempt); err != nil {
		return nil, err
	}
	if attempt.ID != id || attempt.RunID != run {
		return nil, fmt.Errorf("native dependency original attempt differs")
	}
	return &attempt, nil
}

func helperNativeSHA(raw []byte) string { sum := sha256.Sum256(raw); return hex.EncodeToString(sum[:]) }
func helperNativeLiteral(value string, limit int, space bool) bool {
	if value == "" || len(value) > limit || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) || !space && unicode.IsSpace(r) {
			return false
		}
	}
	return true
}
func helperNativeObservation(result SessionResult) (*helperNativeModelObservation, error) {
	value, exists := result.Outputs["provider_model_observation"]
	if !exists {
		return nil, nil
	}
	fail := func() (*helperNativeModelObservation, error) {
		return nil, fmt.Errorf("native dependency provider observation differs")
	}
	raw, err := json.Marshal(value)
	if err != nil || len(raw) > 2048 {
		return fail()
	}
	var observation struct {
		Version         int    `json:"version"`
		Provider        string `json:"provider"`
		Scope           string `json:"scope"`
		Source          string `json:"source"`
		Model           string `json:"model"`
		ProviderVersion string `json:"provider_version"`
		SessionID       string `json:"session_id"`
		TurnID          string `json:"turn_id,omitempty"`
		ResponseID      string `json:"response_id,omitempty"`
	}
	var fields map[string]json.RawMessage
	if nativePlanStrictJSON(raw, &observation) != nil || json.Unmarshal(raw, &fields) != nil || len(fields) != 8 || observation.Version != 1 || observation.SessionID != result.SessionID || !helperNativeLiteral(result.SessionID, 256, false) || observation.ProviderVersion != result.ProviderVersion || !helperNativeLiteral(observation.ProviderVersion, 256, true) || !helperNativeLiteral(observation.Model, 512, false) {
		return fail()
	}
	switch observation.Provider {
	case "codex-app-server":
		if observation.Scope != "thread_configuration" || (observation.Source != "thread/start.model" && observation.Source != "thread/resume.model") || !strings.HasPrefix(observation.ProviderVersion, "codex_cli_rs/") || !helperNativeLiteral(observation.TurnID, 256, false) || fields["turn_id"] == nil || fields["response_id"] != nil {
			return fail()
		}
	case "claude-sdk":
		if observation.Scope != "last_parent_response" || observation.Source != "sdk.assistant.message.model" || (observation.ProviderVersion != "claude-agent-sdk@0.3.332" && observation.ProviderVersion != "claude-agent-sdk@0.3.334") || !helperNativeLiteral(observation.ResponseID, 256, false) || fields["response_id"] == nil || fields["turn_id"] != nil {
			return fail()
		}
	default:
		return fail()
	}
	return &helperNativeModelObservation{Version: 1, Provider: observation.Provider, Scope: observation.Scope, Source: observation.Source, Model: observation.Model, ProviderVersion: observation.ProviderVersion, SessionFingerprint: NativeTaskSessionFingerprint(result.SessionID), TurnID: observation.TurnID, ResponseID: observation.ResponseID}, nil
}
