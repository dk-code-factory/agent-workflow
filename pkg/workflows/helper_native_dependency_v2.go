package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
)

// HelperNativeDependencyEvidenceV2 is a read-only projection of one actual
// committed direct dependency. It grants neither acceptance nor retry authority.
type HelperNativeDependencyEvidenceV2 struct {
	*HelperNativeDependencyEvidence
	SelectedAttemptID     string                        `json:"selected_attempt_id"`
	MessageOwnerAttemptID string                        `json:"message_owner_attempt_id"`
	PromptSHA256          string                        `json:"prompt_sha256"`
	InputSHA256           string                        `json:"input_sha256"`
	OutputSHA256          string                        `json:"output_sha256"`
	Message               HelperNativeDependencyMessage `json:"message"`
	Worker                HelperNativeDependencyWorker  `json:"worker"`
}

type HelperNativeDependencyMessage struct {
	Sequence   int    `json:"sequence"`
	Generation int64  `json:"generation"`
	Status     string `json:"status"`
}

// RemainingTurns is the current worker allowance, including child allocations.
// It is not a historical before/after budget for the selected message.
type HelperNativeDependencyWorker struct {
	TaskTurns      int    `json:"task_turns"`
	RemainingTurns int    `json:"remaining_turns"`
	Status         string `json:"status"`
}

type helperNativeDependencyV2Fields struct {
	selected, owner, prompt, input, output string
	message                                HelperNativeDependencyMessage
	worker                                 HelperNativeDependencyWorker
	ownerAttempt                           *Attempt
}

func decodeHelperNativeDependencyV2(raw []byte) error {
	var request struct {
		Operation string `json:"operation"`
	}
	var fields map[string]json.RawMessage
	if nativePlanStrictJSON(raw, &request) != nil || json.Unmarshal(raw, &fields) != nil || len(fields) != 1 || fields["operation"] == nil || request.Operation != "get_current_native_dependency_v2" {
		return fmt.Errorf("native dependency v2 accepts only operation")
	}
	return nil
}

func (s *taskStateService) readHelperNativeDependencyV2(ctx context.Context, invocation *helperInvocation) (*HelperNativeDependencyEvidenceV2, error) {
	var fields helperNativeDependencyV2Fields
	base, err := s.readHelperNativeDependencyBound(ctx, invocation, &fields)
	if err != nil {
		return nil, err
	}
	base.Version, base.Kind = 2, "helper-native-dependency-v2"
	return &HelperNativeDependencyEvidenceV2{HelperNativeDependencyEvidence: base,
		SelectedAttemptID: fields.selected, MessageOwnerAttemptID: fields.owner,
		PromptSHA256: fields.prompt, InputSHA256: fields.input, OutputSHA256: fields.output,
		Message: fields.message, Worker: fields.worker}, nil
}

func (s *taskStateService) projectHelperNativeDependencyV2(ctx context.Context, out *helperNativeDependencyV2Fields, selected *Attempt, worker Worker, message WorkerMessage) error {
	dispatch := selected.AgentTask
	if message.Prompt != dispatch.Input.Prompt {
		return fmt.Errorf("native dependency v2 original delivery differs")
	}
	if message.Sequence < 1 || message.Generation < 1 || message.Status != RunStatusSucceeded || worker.TaskTurns < 1 || worker.Remaining < 0 || worker.Remaining > worker.TaskTurns {
		return fmt.Errorf("native dependency v2 retained message or worker budget differs")
	}
	if message.TaskAttemptID != selected.ID {
		owner, err := s.helperNativeOriginalAttempt(ctx, selected.RunID, message.TaskAttemptID)
		if err != nil {
			return err
		}
		if selected.TaskAttemptID != owner.ID || owner.JobID != selected.JobID || owner.StepID != selected.StepID || owner.Iteration != selected.Iteration || owner.Number >= selected.Number || owner.AgentTask == nil || actionHash(owner.AgentTask) != actionHash(dispatch) {
			return fmt.Errorf("native dependency v2 message owner alias differs")
		}
		out.ownerAttempt = owner
	}
	input, err := json.Marshal(dispatch.Input.Input)
	if err != nil {
		return err
	}
	output, err := json.Marshal(dispatch.Input.Output)
	if err != nil {
		return err
	}
	messageInput, err := json.Marshal(message.Input)
	if err != nil {
		return err
	}
	messageOutput, err := json.Marshal(message.Output)
	if err != nil {
		return err
	}
	if !bytes.Equal(input, messageInput) || !bytes.Equal(output, messageOutput) {
		return fmt.Errorf("native dependency v2 original delivery differs")
	}
	out.selected, out.owner = selected.ID, message.TaskAttemptID
	out.prompt = helperNativeSHA(append([]byte("helper-native-dependency-prompt-v2\x00"), []byte(dispatch.Input.Prompt)...))
	out.input = helperNativeSHA(append([]byte("helper-native-dependency-task-input-v2\x00"), input...))
	out.output = helperNativeSHA(append([]byte("helper-native-dependency-output-contract-v2\x00"), output...))
	out.message = HelperNativeDependencyMessage{Sequence: message.Sequence, Generation: message.Generation, Status: message.Status}
	out.worker = HelperNativeDependencyWorker{TaskTurns: worker.TaskTurns, RemainingTurns: worker.Remaining, Status: worker.Status}
	return nil
}
