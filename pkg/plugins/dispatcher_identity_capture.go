package plugins

import (
	"context"
	"encoding/json"
	"fmt"
)

// DispatchIdentityCaptureIntent admits the finite helper-only Iter preflight.
// Correlation, purpose and result coordinates cannot be selected by host JSON.
type DispatchIdentityCaptureIntent struct {
	Intent               DispatchIntent `json:"intent"`
	ExpectedIdentity     string         `json:"expected_identity,omitempty"`
	ExpectedPureIdentity string         `json:"expected_pure_identity,omitempty"`
}

func (i DispatchIdentityCaptureIntent) BoundIntent() DispatchSessionIntent {
	return DispatchSessionIntent{Intent: i.Intent, ExpectedIdentity: i.ExpectedIdentity, ExpectedPureIdentity: i.ExpectedPureIdentity, Purpose: "iter-identity", CorrelationKey: "cf-iter-identity-v1"}
}

func (i DispatchSessionIntent) IdentityCaptureIntent() (DispatchIdentityCaptureIntent, error) {
	if i.Purpose != "iter-identity" || i.CorrelationKey != "cf-iter-identity-v1" || i.NativeRole != "" || i.ResultWorkflow != "" || i.ResultJob != "" || i.ResultStep != "" || i.CaptureIdentity != "" {
		return DispatchIdentityCaptureIntent{}, fmt.Errorf("identity capture binding required")
	}
	return DispatchIdentityCaptureIntent{Intent: i.Intent, ExpectedIdentity: i.ExpectedIdentity, ExpectedPureIdentity: i.ExpectedPureIdentity}, nil
}

type DispatchIdentityCaptureRead struct {
	Capture DispatchIdentityCaptureIntent `json:"capture"`
	RunID   string                        `json:"run_id"`
}

func (i *DispatchIdentityCaptureIntent) UnmarshalJSON(raw []byte) error {
	// Reuse the exact nested intent/scope field checks, excluding workflow-only
	// selection and join fields before decoding that shared shape.
	if err := workflowFields(raw, "intent", "expected_identity", "expected_pure_identity"); err != nil {
		return err
	}
	var workflow DispatchWorkflowIntent
	if err := json.Unmarshal(raw, &workflow); err != nil {
		return err
	}
	*i = DispatchIdentityCaptureIntent{Intent: workflow.Intent, ExpectedIdentity: workflow.ExpectedIdentity, ExpectedPureIdentity: workflow.ExpectedPureIdentity}
	return nil
}

func (r *DispatchIdentityCaptureRead) UnmarshalJSON(raw []byte) error {
	type wire DispatchIdentityCaptureRead
	var value wire
	if err := decodeDispatchPayload(raw, &value); err != nil {
		return err
	}
	if err := workflowFields(raw, "capture", "run_id"); err != nil {
		return err
	}
	*r = DispatchIdentityCaptureRead(value)
	return nil
}

func (b *dispatcherBridge) handleIdentityCapture(ctx context.Context, call dispatcherCall) (json.RawMessage, error) {
	var capture DispatchIdentityCaptureIntent
	var read DispatchIdentityCaptureRead
	if call.Operation == "read_identity_capture_result" {
		if err := decodeDispatchPayload(call.Payload, &read); err != nil {
			return nil, err
		}
		capture = read.Capture
	} else if err := decodeDispatchPayload(call.Payload, &capture); err != nil {
		return nil, err
	}
	operation := map[string]string{"inspect_identity_capture_pure_v1": "inspect_plan_pure_v1", "inspect_identity_capture": "inspect_plan", "lookup_identity_capture": "lookup_session", "start_identity_capture": "start_session", "read_identity_capture_result": "identity_capture_result"}[call.Operation]
	if operation == "" {
		return nil, fmt.Errorf("unsupported identity capture operation")
	}
	var payload any = capture.BoundIntent()
	if operation == "identity_capture_result" {
		payload = DispatchSessionRead{Session: capture.BoundIntent(), RunID: read.RunID}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return b.handleBoundKind(ctx, dispatcherCall{Version: call.Version, Operation: operation, Payload: raw}, "iter-identity")
}
