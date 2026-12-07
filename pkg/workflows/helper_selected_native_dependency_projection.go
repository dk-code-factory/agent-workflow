package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

func selectedNativeDigest(field string, value any) string {
	var raw []byte
	switch value := value.(type) {
	case string:
		raw = []byte(value)
	case json.RawMessage:
		raw = value
	case []byte:
		raw = value
	default:
		raw, _ = json.Marshal(value)
	}
	return helperNativeSHA(append([]byte("helper-selected-native-dependency-"+field+"-v1\x00"), raw...))
}

func (s *taskStateService) projectSelectedNativeDependency(ctx context.Context, view *helperNativeContinuationView, frame *selectedNativeFrame, engineRaw json.RawMessage) (*HelperSelectedNativeDependencyEvidence, error) {
	fail := func() (*HelperSelectedNativeDependencyEvidence, error) {
		return nil, fmt.Errorf("selected dependency retained initial binding differs")
	}
	attempts, err := continuationAttempts(frame.rows)
	if err != nil {
		return nil, err
	}
	selected := frame.selected
	if len(frame.rows["helper"]) != 1 || len(frame.rows["worker"]) != 1 || len(frame.rows["messages"]) != 1 {
		return fail()
	}
	hrow := frame.rows["helper"][0]
	var helper ActionAttempt
	err = decodeJSONWithNumbers(hrow.Raw, &helper)
	if err != nil || helper.Attempt.ID != hrow.Key || hrow.Meta != continuationMeta(helper.Revision) || helper.Attempt.ID != view.current.OriginalAction.AttemptID || selectedNativeHelperCoordinate(helper.Context, view.current.OriginalAction.Workflow) != view.current.OriginalAction || actionHash(helper.Input) != helper.InputFingerprint || helper.State != "admitted" && helper.State != "completed" || attempts[helper.Attempt.ID] == nil || actionHash(helper.Attempt) != actionHash(attempts[helper.Attempt.ID]) {
		return fail()
	}
	var worker Worker
	wr := frame.rows["worker"][0]
	if decodeJSONWithNumbers(wr.Raw, &worker) != nil || wr.Key != worker.ID || wr.Meta != continuationMeta(worker.RunID, worker.ParentID, worker.Role, worker.Status) {
		return fail()
	}
	var message WorkerMessage
	mr := frame.rows["messages"][0]
	if decodeJSONWithNumbers(mr.Raw, &message) != nil || mr.Key != message.ID || mr.Meta != continuationMeta(message.WorkerID, message.RequestID, message.Sequence, message.Status) || message.RequestID != selected.AgentTask.Operation || message.Sequence != 1 || message.Generation < 1 || message.Status != RunStatusSucceeded {
		return fail()
	}
	if worker.Status != "idle" && worker.Status != "closed" || worker.Remaining < 0 || worker.Remaining > worker.TaskTurns || worker.Error != "" || worker.Skill == nil || worker.SkillEvidence == nil || worker.SkillTurnUncertain || worker.SkillActiveMessageID != "" || worker.FailureAcknowledgement != nil || worker.FailureClass != "" || message.FailureAcknowledgement != nil || message.FailureClass != "" {
		return fail()
	}
	if err = s.selectedNativeSource(ctx, view, frame, worker, engineRaw); err != nil {
		return nil, err
	}
	dispatch := selected.AgentTask
	if worker.ID != dispatch.Reference || worker.RunID != view.current.RootRunID || worker.Definition == nil || worker.Definition.Bytes == "" || dispatch.Input.Definition == nil || NativeTaskDefinitionIdentity(worker.Definition) != NativeTaskDefinitionIdentity(dispatch.Input.Definition) || actionHash(worker.Skill) != actionHash(dispatch.Input.Skill) || worker.TaskWorkspace != dispatch.Input.Workspace || worker.Role != s.executor.nativeRole() || worker.SessionID == "" || worker.SessionID != message.Result.SessionID || message.WorkerID != worker.ID || (message.TaskAttemptID != selected.ID && (selected.TaskAttemptID == "" || message.TaskAttemptID != selected.TaskAttemptID)) || message.RepairOnly || message.UnsafeFailureClass != "" || message.Result.Status != RunStatusSucceeded || message.Error != "" {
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
	if observation != nil && (strings.HasPrefix(worker.Skill.Profile, "codex-app-server@") && observation.Provider != "codex-app-server" || strings.HasPrefix(worker.Skill.Profile, "claude-sdk@") && observation.Provider != "claude-sdk") {
		return nil, fmt.Errorf("native dependency observation provider differs from original worker")
	}
	input, err := json.Marshal(dispatch.Input)
	if err != nil {
		return nil, err
	}
	base := &HelperNativeDependencyEvidence{Version: 2, Kind: "helper-native-dependency-v2", ExecutionAuthority: "none", CurrentRun: view.current, Coordinate: frame.coordinate, AttemptID: selected.ID, TaskAttemptID: message.TaskAttemptID, Agent: worker.ID, InvocationID: message.ID, OperationDigest: dispatch.Operation, DispatchInputDigest: helperNativeSHA(append([]byte("helper-native-dependency-input-v1\x00"), input...)), DefinitionSHA256: helperNativeSHA([]byte(worker.Definition.Bytes)), DefinitionIdentity: NativeTaskDefinitionIdentity(worker.Definition), SessionFingerprint: NativeTaskSessionFingerprint(message.Result.SessionID), Delivery: HelperNativeDelivery{Model: model, Effort: worker.Definition.ReasoningEffort, Turns: worker.TaskTurns}, StructuredSHA256: helperNativeSHA(structured), ProviderModelObservation: observation, Effort: message.Result.TaskEffort}
	if worker.Skill != nil {
		base.SkillIdentity = actionHash(worker.Skill)
	}

	// The complete old v2 projection is built from these same owned records.
	if message.Prompt != dispatch.Input.Prompt {
		return fail()
	}
	owner := attempts[message.TaskAttemptID]
	if owner == nil || owner.RunID != selected.RunID || message.TaskAttemptID != selected.ID && (selected.TaskAttemptID != owner.ID || owner.JobID != selected.JobID || owner.StepID != selected.StepID || owner.Iteration != selected.Iteration || owner.Number >= selected.Number || owner.AgentTask == nil || actionHash(owner.AgentTask) != actionHash(dispatch)) {
		return fail()
	}
	inputValue, _ := json.Marshal(dispatch.Input.Input)
	messageInput, _ := json.Marshal(message.Input)
	outputValue, _ := json.Marshal(dispatch.Input.Output)
	messageOutput, _ := json.Marshal(message.Output)
	if !bytes.Equal(inputValue, messageInput) || !bytes.Equal(outputValue, messageOutput) {
		return fail()
	}
	dependency := &HelperNativeDependencyEvidenceV2{HelperNativeDependencyEvidence: base, SelectedAttemptID: selected.ID, MessageOwnerAttemptID: message.TaskAttemptID,
		PromptSHA256: helperNativeSHA(append([]byte("helper-native-dependency-prompt-v2\x00"), []byte(dispatch.Input.Prompt)...)),
		InputSHA256:  helperNativeSHA(append([]byte("helper-native-dependency-task-input-v2\x00"), inputValue...)), OutputSHA256: helperNativeSHA(append([]byte("helper-native-dependency-output-contract-v2\x00"), outputValue...)),
		Message: HelperNativeDependencyMessage{Sequence: message.Sequence, Generation: message.Generation, Status: message.Status}, Worker: HelperNativeDependencyWorker{TaskTurns: worker.TaskTurns, RemainingTurns: worker.Remaining, Status: worker.Status}}
	skill, evidence, children, err := selectedNativeLedger(worker, message, frame.rows)
	if err != nil {
		return nil, err
	}
	usage, err := continuationUsage(frame.rows, view.current.RootRunID, worker, map[string]WorkerMessage{message.ID: message})
	if err != nil {
		return nil, err
	}
	out := &HelperSelectedNativeDependencyEvidence{Version: 1, Kind: "helper-selected-native-dependency-v1", ExecutionAuthority: "none", CaptureIdentity: view.capture.Identity(), Dependency: dependency, Skill: skill, Evidence: evidence, Children: children, Usage: usage, NativePolicy: selectedNativePolicy{NativeEffortProfile: worker.Definition.NativeEffortProfile, TaskPolicy: message.Result.TaskPolicy}, Uncertainty: selectedNativeUncertainty{FailureClass: worker.FailureClass}}
	if worker.Definition.NativePolicy != nil {
		out.NativePolicy.NativePolicyIdentity = actionHash(worker.Definition.NativePolicy)
	}
	raw, err := json.Marshal(out)
	if err != nil || len(raw) > 1<<20 {
		return nil, fmt.Errorf("selected dependency evidence exceeds protocol bound")
	}
	return out, ctx.Err()
}

func selectedNativeHelperCoordinate(context ActionContext, workflow string) HelperActionCoordinate {
	out := helperCoordinate(context)
	out.Workflow = workflow
	return out
}
