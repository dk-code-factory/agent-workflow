package plugins

import (
	"context"
	"encoding/json"
	"fmt"
)

// DispatchWorkflowIntent identifies the enclosing installed workflow. Its
// admission key is the original request, never a subsidiary correlation or a
// caller-selected native result. Both plan comparisons are required for start.
type DispatchWorkflowIntent struct {
	// CaptureIdentity is the actual subsidiary plan identity, not a source inventory digest.
	CaptureIdentity      string         `json:"capture_identity,omitempty"`
	NativeRole           string         `json:"native_role,omitempty"`
	Intent               DispatchIntent `json:"intent"`
	ExpectedIdentity     string         `json:"expected_identity,omitempty"`
	ExpectedPureIdentity string         `json:"expected_pure_identity,omitempty"`
}

// BoundIntent uses the shared capture/admission machinery without exposing its
// internal workflow purpose or permitting caller-supplied result coordinates.
func (i DispatchWorkflowIntent) BoundIntent() DispatchSessionIntent {
	return DispatchSessionIntent{CaptureIdentity: i.CaptureIdentity, NativeRole: i.NativeRole, Intent: i.Intent, Purpose: "workflow", ExpectedIdentity: i.ExpectedIdentity, ExpectedPureIdentity: i.ExpectedPureIdentity}
}

// WorkflowIntent is valid only for the internal enclosing-workflow binding.
func (i DispatchSessionIntent) WorkflowIntent() (DispatchWorkflowIntent, error) {
	if i.Purpose != "workflow" || i.CorrelationKey != "" || i.ResultWorkflow != "" || i.ResultJob != "" || i.ResultStep != "" {
		return DispatchWorkflowIntent{}, fmt.Errorf("enclosing workflow binding required")
	}
	return DispatchWorkflowIntent{CaptureIdentity: i.CaptureIdentity, NativeRole: i.NativeRole, Intent: i.Intent, ExpectedIdentity: i.ExpectedIdentity, ExpectedPureIdentity: i.ExpectedPureIdentity}, nil
}

type DispatchWorkflowRead struct {
	Workflow DispatchWorkflowIntent `json:"workflow"`
	RunID    string                 `json:"run_id"`
}

func (b *dispatcherBridge) handleWorkflow(ctx context.Context, call dispatcherCall) (json.RawMessage, error) {
	var workflow DispatchWorkflowIntent
	var read DispatchWorkflowRead
	if call.Operation == "workflow_status" || call.Operation == "wait_workflow_status" || call.Operation == "read_workflow_gates" || call.Operation == "read_workflow_result" {
		if err := decodeDispatchPayload(call.Payload, &read); err != nil {
			return nil, err
		}
		workflow = read.Workflow
	} else if err := decodeDispatchPayload(call.Payload, &workflow); err != nil {
		return nil, err
	}
	operation := map[string]string{"inspect_workflow_reuse_v1": "inspect_plan_reuse_v1", "inspect_workflow_pure_v1": "inspect_plan_pure_v1", "inspect_workflow": "inspect_plan", "lookup_workflow": "lookup_session", "start_workflow": "start_session", "workflow_status": "workflow_status", "wait_workflow_status": "wait_workflow_status", "read_workflow_result": "read_workflow_result", "read_workflow_gates": "read_gates"}[call.Operation]
	if operation == "" {
		return nil, fmt.Errorf("unsupported enclosing workflow operation")
	}
	var payload any = workflow.BoundIntent()
	if call.Operation == "workflow_status" || call.Operation == "wait_workflow_status" || call.Operation == "read_workflow_gates" || call.Operation == "read_workflow_result" {
		payload = DispatchSessionRead{Session: workflow.BoundIntent(), RunID: read.RunID}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return b.handleBound(ctx, dispatcherCall{Version: call.Version, Operation: operation, Payload: raw}, true)
}

// The public enclosing wire shape is exact at both the installed bridge and
// controller HTTP boundary, including duplicate keys and case aliases.
func (i *DispatchWorkflowIntent) UnmarshalJSON(raw []byte) error {
	type wire DispatchWorkflowIntent
	var value wire
	if err := decodeDispatchPayload(raw, &value); err != nil {
		return err
	}
	if err := workflowFields(raw, "capture_identity", "native_role", "intent", "expected_identity", "expected_pure_identity"); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	if intent := fields["intent"]; intent != nil {
		if err := workflowFields(intent, "scope", "derived_root", "derived_digest", "inputs", "secret_refs", "task_group"); err != nil {
			return err
		}
		var nested map[string]json.RawMessage
		if err := json.Unmarshal(intent, &nested); err != nil {
			return err
		}
		if scope := nested["scope"]; scope != nil {
			if err := workflowFields(scope, "version", "request_id", "request_digest", "skill", "workspace", "original_root", "original_digest", "host_digest"); err != nil {
				return err
			}
		}
	}
	*i = DispatchWorkflowIntent(value)
	return nil
}

func (r *DispatchWorkflowRead) UnmarshalJSON(raw []byte) error {
	type wire DispatchWorkflowRead
	var value wire
	if err := decodeDispatchPayload(raw, &value); err != nil {
		return err
	}
	if err := workflowFields(raw, "workflow", "run_id"); err != nil {
		return err
	}
	*r = DispatchWorkflowRead(value)
	return nil
}

func workflowFields(raw []byte, names ...string) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	for key := range fields {
		found := false
		for _, name := range names {
			if key == name {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("unsupported enclosing workflow field %q", key)
		}
	}
	return nil
}
