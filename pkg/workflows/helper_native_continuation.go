package workflows

import (
	"context"
	"encoding/json"
	"fmt"
)

// HelperNativeContinuationEvidence observes a source-associated ordinary worker.
// It is neither a reservation nor permission to dispatch another turn. The
// existing agent/run admission independently rechecks and debits its allowance.
type HelperNativeContinuationEvidence struct {
	Version              int                                 `json:"version"`
	Kind                 string                              `json:"kind"`
	ExecutionAuthority   string                              `json:"execution_authority"`
	CurrentRun           *HelperCurrentRun                   `json:"current_run"`
	CaptureIdentity      string                              `json:"capture_identity"`
	Parent               HelperNativeContinuationParent      `json:"parent"`
	Producer             HelperNativeContinuationCoordinate  `json:"producer"`
	Continuation         HelperNativeContinuationCoordinate  `json:"continuation"`
	Original             HelperNativeContinuationMessage     `json:"original"`
	Latest               HelperNativeContinuationMessage     `json:"latest"`
	Agent                string                              `json:"agent"`
	Role                 string                              `json:"role"`
	SessionFingerprint   string                              `json:"session_fingerprint"`
	DefinitionSHA256     string                              `json:"definition_sha256"`
	DefinitionIdentity   string                              `json:"definition_identity"`
	Delivery             HelperNativeDelivery                `json:"delivery"`
	OutputContractSHA256 string                              `json:"output_contract_sha256"`
	NativeEffortProfile  string                              `json:"native_effort_profile"`
	NativePolicyIdentity string                              `json:"native_policy_identity"`
	AppliedEffort        *NativeTaskEffortEvidence           `json:"applied_effort,omitempty"`
	AppliedPolicy        *NativeTaskPolicyEvidence           `json:"applied_policy,omitempty"`
	Worker               HelperNativeDependencyWorker        `json:"worker"`
	Messages             []HelperNativeContinuationMessage   `json:"messages"`
	Usage                UsageSummary                        `json:"usage"`
	Uncertainty          HelperNativeContinuationUncertainty `json:"uncertainty"`
}

// Iteration is the actual parent reusable repeat, separately from the flat
// native step's own iteration. It is derived from the retained physical edge.
type HelperNativeContinuationParent struct {
	Workflow  string `json:"workflow"`
	RunID     string `json:"run_id"`
	JobID     string `json:"job_id"`
	Iteration int    `json:"iteration"`
}

type HelperNativeContinuationCoordinate struct {
	Workflow  string `json:"workflow"`
	RunID     string `json:"run_id"`
	JobID     string `json:"job_id"`
	StepID    string `json:"step_id"`
	Iteration int    `json:"iteration"`
}

type HelperNativeContinuationMessage struct {
	SelectedAttemptID     string `json:"selected_attempt_id"`
	MessageOwnerAttemptID string `json:"message_owner_attempt_id"`
	InvocationID          string `json:"invocation_id"`
	Sequence              int    `json:"sequence"`
	Generation            int64  `json:"generation"`
	Status                string `json:"status"`
	OperationDigest       string `json:"operation_digest"`
	DispatchInputDigest   string `json:"dispatch_input_digest"`
	StructuredSHA256      string `json:"structured_sha256"`
	PromptSHA256          string `json:"prompt_sha256"`
	InputSHA256           string `json:"input_sha256"`
	OutputSHA256          string `json:"output_sha256"`
}

// These are durable facts at the final read fence, not a promise about a later
// dispatch. Unsafe, active, uncertain and exhausted observations are refused.
type HelperNativeContinuationUncertainty struct {
	Active       bool   `json:"active"`
	Uncertain    bool   `json:"uncertain"`
	FailureClass string `json:"failure_class"`
}

func decodeHelperNativeContinuation(raw []byte) error {
	var request struct {
		Operation string `json:"operation"`
	}
	var fields map[string]json.RawMessage
	if nativePlanStrictJSON(raw, &request) != nil || json.Unmarshal(raw, &fields) != nil || len(fields) != 1 || fields["operation"] == nil || request.Operation != "get_current_native_continuation_v1" {
		return fmt.Errorf("native continuation accepts only operation")
	}
	return nil
}

type helperNativeContinuationView struct {
	family  *helperIdentityFamilyRead
	current *HelperCurrentRun
	capture *NativePlanCapture
}

func (s *taskStateService) nativeContinuationView(ctx context.Context, invocation *helperInvocation) (*helperNativeContinuationView, error) {
	f, ok := ctx.Value(fenceKey{}).(executionFence)
	if !ok || f.owner == "" || invocation == nil || s.executor == nil || invocation.phase == "bindings" {
		return nil, fmt.Errorf("native continuation requires an admitted helper and actual executor")
	}
	family, err := s.store.newHelperIdentityFamily(ctx, invocation.action.RunID, f.id)
	if err != nil {
		return nil, err
	}
	view := &verifiedNativePlanRead{id: invocation.action.RunID, identity: family}
	_, _, bound, err := s.executor.loadVerifiedNativePlanRead(ctx, view.id, view)
	if err != nil {
		return nil, err
	}
	current, err := s.store.currentHelperRunObserved(ctx, invocation, family)
	if err != nil {
		return nil, err
	}
	if bound == nil || bound.Capture == nil || bound.ExpectedIdentity != current.NativePlanIdentity || s.executor.checkCapturedNativePlanEnvelope(bound.Capture) != nil {
		return nil, nativePlanInvalid()
	}
	return &helperNativeContinuationView{family, current, bound.Capture}, nil
}

func (s *taskStateService) readHelperNativeContinuation(ctx context.Context, invocation *helperInvocation) (*HelperNativeContinuationEvidence, error) {
	entry, err := s.nativeContinuationView(ctx, invocation)
	if err != nil {
		return nil, err
	}
	selection, err := selectNativeContinuation(ctx, entry)
	if err != nil {
		return nil, err
	}
	frame, err := s.store.nativeContinuationFrame(ctx, entry, selection)
	if err != nil {
		return nil, err
	}
	out, err := s.projectNativeContinuation(ctx, entry, selection, frame)
	if err != nil {
		return nil, err
	}
	// Independently refresh installed/current source and policy. Never turn a
	// helper's changed physical owner or checkpoint into a public-read retry.
	final, err := s.nativeContinuationView(ctx, invocation)
	if err != nil {
		return nil, err
	}
	if *entry.current != *final.current || entry.capture.Identity() != final.capture.Identity() {
		return nil, fmt.Errorf("native continuation ownership or source changed")
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = entry.family.checkRows(ctx, tx); err != nil {
		return nil, err
	}
	if err = final.family.checkRows(ctx, tx); err != nil {
		return nil, err
	}
	if err = checkFence(ctx, tx); err != nil {
		return nil, err
	}
	if err = checkEffectAdmission(ctx, tx, entry.current.RuntimeOwner.RunID); err != nil {
		return nil, err
	}
	var admitted string
	if err = tx.QueryRowContext(ctx, "SELECT run_id FROM admission_requests WHERE request_id=?", entry.current.Provenance.AdmissionRequestID()).Scan(&admitted); err != nil || admitted != entry.current.RootRunID {
		return nil, fmt.Errorf("native continuation admission changed: %v", err)
	}
	var finalizing bool
	if err = tx.QueryRowContext(ctx, "SELECT finalizing FROM executions WHERE run_id=? AND generation=?", entry.current.RuntimeOwner.RunID, entry.current.RuntimeOwner.Generation).Scan(&finalizing); err != nil || finalizing {
		return nil, fmt.Errorf("native continuation owner is finalizing: %v", err)
	}
	again, err := readNativeContinuationFrame(ctx, tx, entry.current.RootRunID, selection)
	if err != nil {
		return nil, err
	}
	if actionHash(frame) != actionHash(again) {
		return nil, fmt.Errorf("native continuation journal, worker, message or usage changed")
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
