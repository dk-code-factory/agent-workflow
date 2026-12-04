package plugins

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// DispatchPurePlanEvidence is the inspect_plan_pure_v1 projection. Identity is
// the shared evaluator's captured-config-only identity, not a controller's
// execution binding. No absolute paths, configuration, source bytes or input
// values are returned. The engine bridge checks the enclosing scope.
type DispatchPurePlanEvidence struct {
	DispatchPlanEvidence
	Kind                  string `json:"kind"`
	ConfigSHA256          string `json:"config_sha256,omitempty"`
	SourcesDigest         string `json:"sources_digest,omitempty"`
	InputsDigest          string `json:"inputs_digest,omitempty"`
	OriginalPackageDigest string `json:"original_package_digest"`
	DerivedPackageDigest  string `json:"derived_package_digest"`
	HostDigest            string `json:"host_digest"`
	RequestDigest         string `json:"request_digest"`
	WorkspaceDigest       string `json:"workspace_digest"`
}

// DispatchOccurrenceControls exposes effective structural controls only. These
// values do not attest runtime availability, credentials or live conformance.
type DispatchOccurrenceControls struct {
	Model          string                `json:"model"`
	Effort         string                `json:"effort"`
	EffortProfile  string                `json:"effort_profile,omitempty"`
	NativeTools    []string              `json:"native_tools"`
	BrokerGrants   []workflows.ToolGrant `json:"broker_grants"`
	Turns          int                   `json:"turns"`
	TurnCeiling    int                   `json:"turn_ceiling"`
	FormattingTool bool                  `json:"formatting_tool"`
}

func dispatchPureDigest(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(append([]byte("dispatcher-pure-v1\x00"), raw...))
	return hex.EncodeToString(sum[:])
}

// InspectDispatchPlanPure only reads the installed closure and workspace
// configuration through engine-owned capture, then invokes the shared in-memory
// evaluator. It never opens controller state or invokes operation callbacks.
func InspectDispatchPlanPure(ctx context.Context, i DispatchSessionIntent) (*DispatchPurePlanEvidence, error) {
	request, _, err := CaptureDispatchPlan(ctx, i)
	if err != nil {
		return nil, err
	}
	report := clirunner.InspectPlan(ctx, request)
	return dispatchPurePlanProjection(i, request, report)
}

func dispatchPurePlanProjection(i DispatchSessionIntent, request clirunner.PlanAdmissionRequest, report clirunner.PlanAdmissionReport) (*DispatchPurePlanEvidence, error) {
	if err := CompareDispatchPureIdentity(i, report); err != nil {
		return nil, err
	}
	p := &DispatchPurePlanEvidence{
		DispatchPlanEvidence: DispatchPlanProjection(report), Kind: "dispatcher-plan-pure-v1",
		ConfigSHA256: report.ConfigDigest, OriginalPackageDigest: i.Intent.Scope.OriginalDigest,
		DerivedPackageDigest: i.Intent.DerivedDigest, HostDigest: i.Intent.Scope.HostDigest,
		RequestDigest: i.Intent.Scope.RequestDigest, WorkspaceDigest: i.Provenance().WorkspaceDigest,
	}
	// Identity-unverified failures intentionally discard source/config evidence
	// in the shared evaluator. Do not reconstruct it from unadmitted inputs.
	if report.ConfigDigest != "" {
		p.SourcesDigest = dispatchPureDigest(report.Sources)
		p.InputsDigest = dispatchPureDigest(request.Inputs)
	}
	for n, o := range report.Occurrences {
		e := &p.Occurrences[n]
		e.Reason, e.DefinitionSHA256, e.DefinitionDigest, e.ControlsDigest = o.Reason, o.DefinitionSHA256, o.DefinitionDigest, o.ControlsDigest
		if o.Status == "admitted" {
			e.EffectiveControls = &DispatchOccurrenceControls{Model: o.Model, Effort: o.Effort, EffortProfile: o.EffortProfile, NativeTools: append([]string{}, o.NativeTools...), BrokerGrants: append([]workflows.ToolGrant{}, o.BrokerGrants...), Turns: o.Turns, TurnCeiling: o.TurnCeiling, FormattingTool: o.FormattingTool}
		}
	}
	return p, nil
}

// CompareDispatchPureIdentity compares an independently recaptured workspace
// report before the actual controller adds its execution boundary. Existing
// callers can omit the optional pure binding and retain their original flow.
func CompareDispatchPureIdentity(i DispatchSessionIntent, report clirunner.PlanAdmissionReport) error {
	if i.ExpectedPureIdentity != "" && (!report.Bound || report.Identity != i.ExpectedPureIdentity) {
		return fmt.Errorf("dispatcher pure plan identity differs")
	}
	return nil
}
