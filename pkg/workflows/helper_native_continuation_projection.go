package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

func (s *taskStateService) projectNativeContinuation(ctx context.Context, view *helperNativeContinuationView, selection *nativeContinuationSelection, frame nativeContinuationFrame) (*HelperNativeContinuationEvidence, error) {
	return s.projectNativeContinuationStatus(ctx, view, selection, frame, "idle")
}

// Lifecycle preparation may validate a closed original session. Ordinary public
// reads use projectNativeContinuation and require idle; the fixed selected
// accepted observation may also describe a safely closed original worker.
func (s *taskStateService) projectNativeContinuationStatus(ctx context.Context, view *helperNativeContinuationView, selection *nativeContinuationSelection, frame nativeContinuationFrame, status string) (*HelperNativeContinuationEvidence, error) {
	stage := "helper"
	fail := func() (*HelperNativeContinuationEvidence, error) {
		return nil, fmt.Errorf("native continuation %s binding differs", stage)
	}
	attempts, err := continuationAttempts(frame)
	if err != nil {
		return nil, err
	}
	if len(frame["helper"]) != 1 || len(frame["worker"]) != 1 {
		return fail()
	}
	var helper ActionAttempt
	row := frame["helper"][0]
	if decodeJSONWithNumbers(row.Raw, &helper) != nil || helper.Attempt.ID != selection.helper.AttemptID || row.Key != helper.Attempt.ID || row.Meta != continuationMeta(helper.Revision) || attempts[helper.Attempt.ID] == nil || actionHash(attempts[helper.Attempt.ID]) != actionHash(helper.Attempt) {
		return fail()
	}
	coordinate := helperCoordinate(helper.Context)
	coordinate.Workflow = selection.helper.Workflow
	if coordinate != selection.helper || helper.InputFingerprint != actionHash(helper.Input) || helper.State != "admitted" && helper.State != "completed" {
		return fail()
	}
	run, snap, err := view.checkpoint(selection.helper.RunID)
	if err != nil {
		return nil, err
	}
	hs := snap.Definitions[run.WorkflowRef].Jobs[selection.helper.JobID].Steps[0]
	helperContext := expressionContext{Inputs: selection.inputs}
	if selection.selected {
		helperContext.Needs = run.Jobs
	}
	expectedInput, err := renderMap(hs.Input, helperContext)
	if err != nil {
		return nil, err
	}
	var actualInput any
	if decodeJSONWithNumbers(helper.Input, &actualInput) != nil || actionHash(expectedInput) != actionHash(actualInput) {
		return fail()
	}
	var worker Worker
	stage = "worker"
	row = frame["worker"][0]
	if decodeJSONWithNumbers(row.Raw, &worker) != nil || row.Key != worker.ID || row.Meta != continuationMeta(worker.RunID, worker.ParentID, worker.Role, worker.Status) || worker.ID != selection.inputs["agent"] || worker.RunID != view.current.RootRunID || worker.Role != s.executor.nativeRole() || (!selection.selected && worker.Status != status || selection.selected && (worker.Status != status && !(selection.accepted && worker.Status == "closed"))) || worker.Error != "" || worker.TaskTurns < 1 || (worker.Remaining < 1 && !(selection.selected && selection.accepted && worker.Remaining == 0)) || worker.Remaining > worker.TaskTurns || worker.Definition == nil || worker.Definition.Bytes == "" || worker.SessionID == "" || (!selection.selected && (worker.Skill != nil || worker.SkillEvidence != nil)) || selection.selected && (worker.Skill == nil || worker.SkillEvidence == nil) || worker.SkillTurnUncertain || worker.SkillActiveMessageID != "" || (!selection.selected && len(worker.SkillChildPermits) != 0) || worker.FailureAcknowledgement != nil || worker.FailureClass != "" {
		return fail()
	}
	if len(frame["messages"]) != len(selection.history) {
		return fail()
	}
	initial, err := continuationCommitted(view, selection.producer, attempts)
	if err != nil {
		return nil, err
	}
	original := initial.AgentTask
	stage = "original delivery"
	model := original.Input.Model
	if model == "" {
		model = worker.Definition.Model
	}
	if !selection.selected && model != worker.Definition.Model || selection.selected && (worker.Skill == nil || model != worker.Skill.Model) {
		return fail()
	}
	if original.Reference != worker.ID || (!selection.selected && original.Input.Skill != nil || selection.selected && actionHash(original.Input.Skill) != actionHash(worker.Skill)) || original.Input.Definition == nil || NativeTaskDefinitionIdentity(original.Input.Definition) != NativeTaskDefinitionIdentity(worker.Definition) || NativeTaskDefinitionIdentity(original.Input.Definition) != NativeTaskDefinitionIdentity(selection.definition) || original.Input.Workspace != worker.TaskWorkspace || !helperNativeLiteral(model, 512, false) || original.Input.Turns != worker.TaskTurns || original.Input.Output == nil || original.Input.Output.RepairAttempts != 0 {
		return fail()
	}
	if err = validateNativeTaskEffort(worker.Definition); err != nil {
		return nil, err
	}
	if err = validateNativeTaskPolicy(worker.Definition); err != nil {
		return nil, err
	}
	if worker.Definition.NativePolicy != nil && (len(worker.ToolGrants) != 0 || actionHash(worker.Tools) != actionHash(worker.Definition.NativePolicy.NativeTools)) {
		return fail()
	}
	agent, err := renderValue(selection.step.With["agent"], expressionContext{Inputs: selection.inputs})
	stage = "future delivery"
	if err != nil || agent != worker.ID {
		return fail()
	}
	turnValue, err := renderValue(selection.step.With["turns"], expressionContext{Inputs: selection.inputs})
	if err != nil {
		return nil, err
	}
	turns, err := agentTaskTurns(turnValue)
	if err != nil || turns != worker.TaskTurns {
		return fail()
	}
	outputValue, err := resolveNamedOutput(selection.workflow, selection.step.With["output"])
	if err != nil {
		return nil, err
	}
	contract, err := ParseAgentOutputContract(outputValue)
	stage = "output contract"
	if err != nil || actionHash(contract) != actionHash(original.Input.Output) {
		return fail()
	}
	contractBytes, err := json.Marshal(contract)
	if err != nil {
		return nil, err
	}
	out := &HelperNativeContinuationEvidence{Version: 1, Kind: "helper-native-continuation-v1", ExecutionAuthority: "none", CurrentRun: view.current, CaptureIdentity: view.capture.Identity(), Producer: selection.producer, Continuation: selection.next, Agent: worker.ID, Role: worker.Role, SessionFingerprint: NativeTaskSessionFingerprint(worker.SessionID), DefinitionSHA256: helperNativeSHA([]byte(worker.Definition.Bytes)), DefinitionIdentity: NativeTaskDefinitionIdentity(worker.Definition), Delivery: HelperNativeDelivery{model, worker.Definition.ReasoningEffort, worker.TaskTurns}, OutputContractSHA256: helperNativeSHA(append([]byte("helper-native-dependency-output-contract-v2\x00"), contractBytes...)), NativeEffortProfile: worker.Definition.NativeEffortProfile, Messages: []HelperNativeContinuationMessage{}, Worker: HelperNativeDependencyWorker{worker.TaskTurns, worker.Remaining, worker.Status}}
	if worker.Definition.NativePolicy != nil {
		out.NativePolicyIdentity = actionHash(worker.Definition.NativePolicy)
	}
	out.Parent = selection.parent
	messageIDs := map[string]WorkerMessage{}
	stage = "message history"
	for index, row := range frame["messages"] {
		selected, err := continuationCommitted(view, selection.history[index], attempts)
		if err != nil {
			return nil, err
		}
		var message WorkerMessage
		if decodeJSONWithNumbers(row.Raw, &message) != nil || row.Key != message.ID || row.Meta != continuationMeta(message.WorkerID, message.RequestID, message.Sequence, message.Status) || message.Sequence != index+1 || message.Generation < 1 || message.Status != RunStatusSucceeded || message.Result.Status != RunStatusSucceeded || message.WorkerID != worker.ID || message.Result.SessionID != worker.SessionID || message.RepairOnly || message.UnsafeFailureClass != "" || message.FailureClass != "" || message.FailureAcknowledgement != nil || message.Error != "" || message.Model != model || message.RequestID != selected.AgentTask.Operation || selected.AgentTask.Reference != worker.ID || (!selection.selected && selected.AgentTask.Input.Skill != nil || selection.selected && actionHash(selected.AgentTask.Input.Skill) != actionHash(worker.Skill)) || NativeTaskDefinitionIdentity(selected.AgentTask.Input.Definition) != out.DefinitionIdentity || selected.AgentTask.Input.Workspace != worker.TaskWorkspace || selected.AgentTask.Input.Model != original.Input.Model || selected.AgentTask.Input.Turns != worker.TaskTurns || actionHash(selected.AgentTask.Input.Output) != actionHash(contract) {
			return fail()
		}
		if !helperNativeLiteral(message.ID, 256, false) || !helperNativeLiteral(message.TaskAttemptID, 256, false) || !helperNativeLiteral(message.Result.SessionID, 256, false) || len(message.RequestID) != 64 || !hexID(message.RequestID) {
			return fail()
		}
		if message.TaskAttemptID != selected.ID {
			owner := attempts[message.TaskAttemptID]
			if owner == nil || selected.TaskAttemptID != owner.ID || owner.RunID != selected.RunID || owner.JobID != selected.JobID || owner.StepID != selected.StepID || owner.Iteration != selected.Iteration || owner.Number >= selected.Number || owner.AgentTask == nil || actionHash(owner.AgentTask) != actionHash(selected.AgentTask) {
				return fail()
			}
		}
		if message.Prompt != selected.AgentTask.Input.Prompt || actionHash(message.Input) != actionHash(selected.AgentTask.Input.Input) || actionHash(message.Output) != actionHash(contract) {
			return fail()
		}
		value, err := dispatchStructuredOutput(message, selected.AgentTask)
		if err != nil || value == nil || actionHash(value) != actionHash(selected.Result.Outputs["structured"]) {
			return fail()
		}
		if err = validateRetainedNativeTaskEffort(worker, message); err != nil {
			return nil, err
		}
		if worker.Definition.NativePolicy == nil && message.Result.TaskPolicy != nil {
			return fail()
		}
		if err = validateRetainedNativeTaskPolicy(worker, message); err != nil {
			return nil, err
		}
		dispatchBytes, err := json.Marshal(selected.AgentTask.Input)
		if err != nil {
			return nil, err
		}
		inputBytes, err := json.Marshal(selected.AgentTask.Input.Input)
		if err != nil {
			return nil, err
		}
		structuredBytes, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		fact := HelperNativeContinuationMessage{SelectedAttemptID: selected.ID, MessageOwnerAttemptID: message.TaskAttemptID, InvocationID: message.ID, Sequence: message.Sequence, Generation: message.Generation, Status: message.Status,
			OperationDigest:     selected.AgentTask.Operation,
			DispatchInputDigest: helperNativeSHA(append([]byte("helper-native-dependency-input-v1\x00"), dispatchBytes...)),
			StructuredSHA256:    helperNativeSHA(structuredBytes),
			PromptSHA256:        helperNativeSHA(append([]byte("helper-native-dependency-prompt-v2\x00"), []byte(selected.AgentTask.Input.Prompt)...)),
			InputSHA256:         helperNativeSHA(append([]byte("helper-native-dependency-task-input-v2\x00"), inputBytes...)),
			OutputSHA256:        helperNativeSHA(append([]byte("helper-native-dependency-output-contract-v2\x00"), contractBytes...))}
		out.Messages = append(out.Messages, fact)
		out.AppliedEffort, out.AppliedPolicy = message.Result.TaskEffort, message.Result.TaskPolicy
		messageIDs[message.ID] = message
	}
	if len(out.Messages) == 0 {
		return fail()
	}
	out.Original, out.Latest = out.Messages[0], out.Messages[len(out.Messages)-1]
	usage, err := continuationUsage(frame, view.current.RootRunID, worker, messageIDs)
	if err != nil {
		return nil, err
	}
	out.Usage = usage
	raw, err := json.Marshal(out)
	if err != nil || len(raw) > 1<<20 {
		return nil, fmt.Errorf("native continuation evidence exceeds protocol bound")
	}
	return out, ctx.Err()
}

func continuationUsage(frame nativeContinuationFrame, root string, worker Worker, messages map[string]WorkerMessage) (UsageSummary, error) {
	values := []InvocationUsage{}
	indices := map[string]int{}
	for _, row := range frame["usage"] {
		var identity UsageIdentity
		if decodeJSONWithNumbers(row.Raw, &identity) != nil || row.Key != identity.ID || row.Meta != continuationMeta(identity.RunID) || identity.RunID != root || identity.WorkerID != worker.ID || identity.TaskAttemptID != messages[identity.ID].TaskAttemptID || messages[identity.ID].ID != identity.ID || !identity.Finished || identity.SessionID != "" && identity.SessionID != worker.SessionID {
			return UsageSummary{}, fmt.Errorf("native continuation usage association differs")
		}
		indices[identity.ID] = len(values)
		values = append(values, InvocationUsage{identity, map[string]UsageObservation{}})
	}
	for _, row := range frame["observations"] {
		parts := strings.Split(row.Key, "\x00")
		if len(parts) != 2 || row.Meta != continuationMeta(parts[0], parts[1]) {
			return UsageSummary{}, fmt.Errorf("native continuation usage key differs")
		}
		index, ok := indices[parts[0]]
		var observation UsageObservation
		if !ok || decodeJSONWithNumbers(row.Raw, &observation) != nil || !validContinuationUsage(observation) {
			return UsageSummary{}, fmt.Errorf("native continuation usage observation differs")
		}
		values[index].Observations[parts[1]] = observation
	}
	// Missing provider counters remain unknown, including a missing durable
	// usage identity. Do not turn an empty subset into complete zero usage.
	for id, message := range messages {
		if _, exists := indices[id]; !exists {
			values = append(values, InvocationUsage{UsageIdentity: UsageIdentity{ID: id, RunID: root, WorkerID: worker.ID, TaskAttemptID: message.TaskAttemptID, Finished: true}, Observations: map[string]UsageObservation{}})
		}
	}
	return SummarizeUsage(values), nil
}

func validContinuationUsage(value UsageObservation) bool {
	for _, count := range []*int64{value.InputTokens, value.CachedInputTokens, value.OutputTokens, value.DeltaInputTokens, value.DeltaCachedInputTokens, value.DeltaOutputTokens} {
		if count != nil && *count < 0 {
			return false
		}
	}
	for _, cost := range []*float64{value.CostUSD, value.DeltaCostUSD} {
		if cost != nil && (*cost < 0 || math.IsNaN(*cost) || math.IsInf(*cost, 0)) {
			return false
		}
	}
	return true
}
