package workflows

import (
	"context"
	"encoding/json"
	"fmt"
)

// HelperSelectedNativeDependencyEvidence observes only the original selected
// message. It grants no acceptance, continuation, retry or child authority.
type HelperSelectedNativeDependencyEvidence struct {
	Version            int                               `json:"version"`
	Kind               string                            `json:"kind"`
	ExecutionAuthority string                            `json:"execution_authority"`
	CaptureIdentity    string                            `json:"capture_identity"`
	Dependency         *HelperNativeDependencyEvidenceV2 `json:"dependency"`
	Skill              selectedNativeSkill               `json:"skill"`
	Evidence           selectedNativeEvidence            `json:"evidence"`
	Children           []selectedNativeChild             `json:"children"`
	NativePolicy       selectedNativePolicy              `json:"native_policy"`
	Usage              UsageSummary                      `json:"usage"`
	Uncertainty        selectedNativeUncertainty         `json:"uncertainty"`
}
type selectedNativeSkill struct {
	Identity               string `json:"identity"`
	InvocationID           string `json:"invocation_id"`
	BindingIdentity        string `json:"binding_identity"`
	SourceDigest           string `json:"source_digest"`
	Profile                string `json:"profile"`
	EntryContentSHA256     string `json:"entry_content_sha256"`
	ManifestSHA256         string `json:"manifest_sha256"`
	OccurrenceSHA256       string `json:"occurrence_sha256"`
	ArgumentsSHA256        string `json:"arguments_sha256"`
	ResourcesSHA256        string `json:"resources_sha256"`
	EffectiveToolsSHA256   string `json:"effective_tools_sha256"`
	ChildrenContractSHA256 string `json:"children_contract_sha256"`
	ResolvedEffort         string `json:"resolved_effort"`
}
type selectedNativeEvidence struct {
	Basis                 string                      `json:"basis"`
	MessageID             string                      `json:"message_id"`
	SessionFingerprint    string                      `json:"session_fingerprint"`
	LedgerSHA256          string                      `json:"ledger_sha256"`
	ObservationCount      int                         `json:"observation_count"`
	ObservationKindCounts map[string]int              `json:"observation_kind_counts"`
	InvocationComplete    bool                        `json:"invocation_complete"`
	Complete              bool                        `json:"complete"`
	Observations          []selectedNativeObservation `json:"observations"`
}
type selectedNativeObservation struct {
	Kind               string `json:"kind"`
	KeySHA256          string `json:"key_sha256"`
	SessionFingerprint string `json:"session_fingerprint"`
	TurnIDSHA256       string `json:"turn_id_sha256,omitempty"`
	CallIDSHA256       string `json:"call_id_sha256,omitempty"`
	BodySHA256         string `json:"body_sha256,omitempty"`
	RawSHA256          string `json:"raw_sha256"`
}
type selectedNativeChild struct {
	ContractSHA256        string `json:"contract_sha256"`
	InvocationID          string `json:"invocation_id"`
	ParentCallFingerprint string `json:"parent_call_fingerprint"`
	ChildIDFingerprint    string `json:"child_id_fingerprint"`
	PermitFingerprint     string `json:"permit_fingerprint"`
	Status                string `json:"status"`
	ResultSHA256          string `json:"result_sha256"`
	EvidenceSHA256        string `json:"evidence_sha256"`
	Complete              bool   `json:"complete"`
}
type selectedNativePolicy struct {
	NativeEffortProfile  string                    `json:"native_effort_profile"`
	NativePolicyIdentity string                    `json:"native_policy_identity"`
	TaskPolicy           *NativeTaskPolicyEvidence `json:"task_policy"`
}
type selectedNativeUncertainty struct {
	Active                bool   `json:"active"`
	SelectedTurnUncertain bool   `json:"selected_turn_uncertain"`
	UncertainAttempts     int    `json:"uncertain_attempts"`
	UnsafeFailure         bool   `json:"unsafe_failure"`
	FailureClass          string `json:"failure_class"`
}

func decodeHelperSelectedNativeDependency(raw []byte) error {
	var request struct {
		Operation string `json:"operation"`
	}
	var fields map[string]json.RawMessage
	if nativePlanStrictJSON(raw, &request) != nil || json.Unmarshal(raw, &fields) != nil || len(fields) != 1 || fields["operation"] == nil || request.Operation != "get_current_selected_native_dependency_v1" {
		return fmt.Errorf("selected native dependency accepts only operation")
	}
	return nil
}

func (s *taskStateService) readHelperSelectedNativeDependency(ctx context.Context, invocation *helperInvocation) (*HelperSelectedNativeDependencyEvidence, error) {
	entry, engineRaw, err := s.selectedNativeDependencyView(ctx, invocation)
	if err != nil {
		return nil, err
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if err = entry.family.checkRows(ctx, tx); err == nil {
		err = checkFence(ctx, tx)
	}
	var frame *selectedNativeFrame
	if err == nil {
		frame, err = readSelectedNativeFrame(ctx, tx, entry)
	}
	rollbackErr := tx.Rollback()
	if err != nil {
		return nil, err
	}
	if rollbackErr != nil {
		return nil, rollbackErr
	}
	out, err := s.projectSelectedNativeDependency(ctx, entry, frame, engineRaw)
	if err != nil {
		return nil, err
	}
	// No helper retry: the physical helper, owner, capture and current policy
	// must survive an independently fresh full proof under this same caller end.
	final, _, err := s.selectedNativeDependencyView(ctx, invocation)
	if err != nil {
		return nil, err
	}
	if *entry.current != *final.current || entry.capture.Identity() != final.capture.Identity() {
		return nil, fmt.Errorf("selected dependency ownership or source changed")
	}
	tx, err = s.store.db.BeginTx(ctx, nil)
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
		return nil, fmt.Errorf("selected dependency admission changed: %v", err)
	}
	var finalizing bool
	if err = tx.QueryRowContext(ctx, "SELECT finalizing FROM executions WHERE run_id=? AND generation=?", entry.current.RuntimeOwner.RunID, entry.current.RuntimeOwner.Generation).Scan(&finalizing); err != nil || finalizing {
		return nil, fmt.Errorf("selected dependency owner is finalizing: %v", err)
	}
	again, err := readSelectedNativeFrame(ctx, tx, entry)
	if err != nil {
		return nil, err
	}
	if actionHash(frame.rows) != actionHash(again.rows) {
		return nil, fmt.Errorf("selected dependency journal, worker, message, child or usage changed")
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Selected-only owned view also retains the actual verified engine bytes for
// original source projection; ordinary continuation behavior stays unchanged.
func (s *taskStateService) selectedNativeDependencyView(ctx context.Context, invocation *helperInvocation) (*helperNativeContinuationView, json.RawMessage, error) {
	f, ok := ctx.Value(fenceKey{}).(executionFence)
	if !ok || f.owner == "" || invocation == nil || s.executor == nil || invocation.phase == "bindings" {
		return nil, nil, fmt.Errorf("native continuation requires an admitted helper and actual executor")
	}
	family, err := s.store.newHelperIdentityFamily(ctx, invocation.action.RunID, f.id)
	if err != nil {
		return nil, nil, err
	}
	view := &verifiedNativePlanRead{id: invocation.action.RunID, identity: family}
	_, _, bound, err := s.executor.loadVerifiedNativePlanRead(ctx, view.id, view)
	if err != nil {
		return nil, nil, err
	}
	current, err := s.store.currentHelperRunObserved(ctx, invocation, family)
	if err != nil {
		return nil, nil, err
	}
	if bound == nil || bound.Capture == nil || bound.ExpectedIdentity != current.NativePlanIdentity || s.executor.checkCapturedNativePlanEnvelope(bound.Capture) != nil {
		return nil, nil, nativePlanInvalid()
	}
	return &helperNativeContinuationView{family, current, bound.Capture}, append(json.RawMessage(nil), bound.Engine...), nil
}
