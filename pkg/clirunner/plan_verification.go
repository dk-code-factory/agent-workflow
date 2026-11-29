package clirunner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"unicode/utf8"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// This private protocol retains only scalar references and identities. Sources,
// inputs, skills and workspace are always taken from the owned immutable capture.
// Its small independent bound does not enlarge source or SDK runtime budgets.
const maxPlanVerificationRecordBytes = 64 << 10

type planVerificationRecord struct {
	Version      int               `json:"version"`
	Policy       string            `json:"policy"`
	PlanSHA256   string            `json:"plan_sha256"`
	SourceSHA256 string            `json:"source_sha256"`
	Build        map[string]string `json:"build"`
	Config       string            `json:"config"`
	Workflow     string            `json:"workflow"`
}

func invalidPlanVerification() error { return fmt.Errorf("invalid_native_plan_verification") }

func decodePlanVerificationRecord(raw json.RawMessage) (planVerificationRecord, error) {
	var record planVerificationRecord
	if len(raw) == 0 || len(raw) > maxPlanVerificationRecordBytes || !utf8.Valid(raw) {
		return record, invalidPlanVerification()
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	if decoder.Decode(&record) != nil || decoder.Decode(new(any)) != io.EOF {
		return planVerificationRecord{}, invalidPlanVerification()
	}
	// Exact typed canonical bytes reject duplicate decoded keys, case aliases,
	// omitted/reserved fields and trailing data without another JSON parser.
	canonical, err := json.Marshal(record)
	if err != nil || !bytes.Equal(canonical, raw) || record.Version != 1 || record.Policy != planPolicyRevision || len(record.Build) == 0 || !managedHex(record.PlanSHA256, 64) || !managedHex(record.SourceSHA256, 64) {
		return planVerificationRecord{}, invalidPlanVerification()
	}
	for _, ref := range []string{record.Config, record.Workflow} {
		canonical, err := workflows.CanonicalLocalRef(ref)
		if err != nil || canonical != ref {
			return planVerificationRecord{}, invalidPlanVerification()
		}
	}
	return record, nil
}

func recordedPlanEngine() bool {
	build := buildinfo.Metadata()
	return managedHex(build["commit"], 40) && managedHex(build["source_fingerprint"], 64) && build["dirty"] == "false"
}

// Recompute with this process's real build metadata, never a supplied Build map
// or a retained report. The protocol fixes fresh schema/classification labels;
// CaptureNativePlan/InspectPlan still enforce bytes, paths and secret guards.
func recapturePlanVerification(ctx context.Context, sources *workflows.NativePlanCapture, config, entry string) (*capturedPlan, error) {
	if sources == nil || ctx.Err() != nil || !recordedPlanEngine() {
		return nil, invalidPlanVerification()
	}
	record := sources.Record()
	request := PlanAdmissionRequest{
		SchemaVersion: 1, Config: config, Workflow: entry,
		WorkspaceClassification: "nonsecret", Workspace: record.Selection.Workspace,
		Sources: record.Sources, InputsClassification: record.Selection.Classification,
		Inputs: record.Selection.Inputs, Skills: record.Selection.Skills,
	}
	capture, err := capturePlan(ctx, request)
	if err != nil {
		return nil, invalidPlanVerification()
	}
	return capture, nil
}

// Only an actual capture may emit this private storage record. Reinspection
// prevents an arbitrary same-package capturedPlan value from asserting success.
func (c *capturedPlan) verificationRecord(ctx context.Context) (json.RawMessage, error) {
	if c == nil || c.sources == nil {
		return nil, invalidPlanVerification()
	}
	actual, err := recapturePlanVerification(ctx, c.sources, c.request.Config, c.request.Workflow)
	if err != nil || actual.identity != c.identity || !reflect.DeepEqual(actual.build, c.build) {
		return nil, invalidPlanVerification()
	}
	record := planVerificationRecord{Version: 1, Policy: planPolicyRevision, PlanSHA256: actual.identity, SourceSHA256: actual.sources.Record().Identity, Build: buildinfo.Metadata(), Config: actual.request.Config, Workflow: actual.request.Workflow}
	raw, err := json.Marshal(record)
	if err != nil || len(raw) > maxPlanVerificationRecordBytes {
		return nil, invalidPlanVerification()
	}
	return raw, nil
}

// This returns private captured structure only, not full snapshot verification
// or execution authority. Caller-supplied identities are comparisons, not inputs
// to InspectPlan's engine metadata. Owned storage validation remains separate.
func restorePlanVerification(ctx context.Context, sources *workflows.NativePlanCapture, raw json.RawMessage) (*capturedPlan, error) {
	record, err := decodePlanVerificationRecord(raw)
	if err != nil || sources == nil || !recordedPlanEngine() || !reflect.DeepEqual(record.Build, buildinfo.Metadata()) || record.SourceSHA256 != sources.Record().Identity {
		return nil, invalidPlanVerification()
	}
	actual, err := recapturePlanVerification(ctx, sources, record.Config, record.Workflow)
	if err != nil || actual.identity != record.PlanSHA256 || actual.sources.Record().Identity != record.SourceSHA256 {
		return nil, invalidPlanVerification()
	}
	return actual, nil
}

// The supported subset has no host-derived runtime identity or discovered MCP
// authority. Unused server configuration remains exact; it is never contacted.
func planExecutionHasNoExternalPins(execution Execution) bool {
	return (execution.Mode == "" || execution.Mode == "local") && execution.NetworkRuntime == "" && execution.Network == nil && execution.Image == "" && execution.Runtime == ""
}

func (c *capturedPlan) projectedRoleConfig() (Config, error) {
	cfg, err := c.executionConfig()
	if err != nil || !planExecutionHasNoExternalPins(cfg.Execution) {
		return Config{}, invalidPlanVerification()
	}
	for _, role := range cfg.Agents {
		if role.ManagedBuild != nil || len(role.MCPGrants) != 0 || !planExecutionHasNoExternalPins(role.Execution) {
			return Config{}, invalidPlanVerification()
		}
	}
	if _, err := nativeTaskRole(cfg, cfg.NativeRole()); err != nil {
		return Config{}, invalidPlanVerification()
	}
	// discoverMCP starts with a nil catalog and visits no servers without grants.
	return withNativePlanCatalog(stampNativePlanRoles(cfg), nil), nil
}

// A partial private comparison only: this deliberately does not implement
// workflows.NativePlanVerifier or invoke workflow projection. Build/source/
// record recomputation must precede it; all other snapshot/ownership/effect
// fields must still be verified by a later full verifier before activation.
func (r *Runner) verifyPlanRoleSnapshot(c *capturedPlan, roles json.RawMessage, execution runtimeexec.Policy) error {
	if r == nil || c == nil || r.Workspace != c.request.Workspace {
		return invalidPlanVerification()
	}
	expected, err := c.projectedRoleConfig()
	if err != nil || !reflect.DeepEqual(r.Config, expected) || !reflect.DeepEqual(execution, expected.CommandExecutionPolicy()) {
		return invalidPlanVerification()
	}
	raw, err := json.Marshal(expected)
	if err != nil || !bytes.Equal(raw, roles) {
		return invalidPlanVerification()
	}
	return nil
}

// BindNativePlan captures this engine's actual request and compares the caller's
// expected structural identity. A public report is never accepted as authority.
func BindNativePlan(ctx context.Context, request PlanAdmissionRequest, expected string) (*workflows.NativePlanExecution, error) {
	if !managedHex(expected, 64) {
		return nil, invalidPlanVerification()
	}
	capture, err := capturePlan(ctx, request)
	if err != nil || capture.identity != expected {
		return nil, invalidPlanVerification()
	}
	raw, err := capture.verificationRecord(ctx)
	if err != nil {
		return nil, err
	}
	return &workflows.NativePlanExecution{ExpectedIdentity: expected, Entry: request.Workflow, Capture: capture.sources, Engine: raw}, nil
}

// NativePlanControls derives the exact pure projection while comparing this
// actual runner's complete configuration, before any pinning or discovery.
func (r *Runner) NativePlanControls(ctx context.Context, source *workflows.NativePlanCapture, raw json.RawMessage) (workflows.NativePlanStructuralControls, json.RawMessage, runtimeexec.Policy, error) {
	var controls workflows.NativePlanStructuralControls
	capture, err := restorePlanVerification(ctx, source, raw)
	if err != nil || r == nil || r.Workspace != capture.request.Workspace {
		return controls, nil, runtimeexec.Policy{}, invalidPlanVerification()
	}
	original, err := capture.executionConfig()
	if err != nil {
		return controls, nil, runtimeexec.Policy{}, invalidPlanVerification()
	}
	projected, err := capture.projectedRoleConfig()
	if err != nil || !reflect.DeepEqual(r.Config, original) && !reflect.DeepEqual(r.Config, projected) {
		return controls, nil, runtimeexec.Policy{}, invalidPlanVerification()
	}
	role, err := nativeTaskRole(projected, projected.NativeRole())
	if err != nil {
		return controls, nil, runtimeexec.Policy{}, invalidPlanVerification()
	}
	controls.Task = func(definition *workflows.AgentDefinition) (*workflows.AgentDefinition, error) { return admitNativeTaskControls(role, definition) }
	controls.Output = func(contract *workflows.AgentOutputContract) error { return admitNativeOutputControls(projected.NativeRole(), role, contract) }
	controls.Skill = func(plan *workflows.SkillInvocation) (*workflows.SkillInvocation, error) { return admitSkillTaskControls(role, plan) }
	roles, err := json.Marshal(projected)
	return controls, roles, projected.CommandExecutionPolicy(), err
}

// VerifyNativePlan is the actual engine's complete retained-source comparison.
// Runtime availability stays separate; ordinary execution prerequisites still run.
func (r *Runner) VerifyNativePlan(ctx context.Context, source *workflows.NativePlanCapture, raw json.RawMessage, run workflows.Run, snap workflows.Snapshot) error {
	capture, err := restorePlanVerification(ctx, source, raw)
	if err != nil || capture.identity != run.NativePlanSHA || snap.NativePlan == nil || snap.NativePlan.SHA256 != capture.identity {
		return invalidPlanVerification()
	}
	controls, roles, policy, err := r.NativePlanControls(ctx, source, raw)
	if err != nil || !bytes.Equal(roles, snap.Roles) || !reflect.DeepEqual(policy, snap.Execution) {
		return invalidPlanVerification()
	}
	// This first bound envelope supports the ordinary four-slot engine, with
	// no external event/package/action/credential routing. Other declarations
	// remain available through legacy admission and require a future bound model.
	if snap.Parallel != 4 || snap.Package != nil || len(snap.Event) != 0 || snap.RequestID != "" || len(snap.SecretRefs) != 0 || len(snap.CredentialAliases) != 0 || len(snap.RequiredSecrets) != 0 || len(snap.ActionContracts) != 0 || !workflows.JSONValuesEqual(snap.Metadata, map[string]any{"origin_run_id": run.OriginID}) {
		return invalidPlanVerification()
	}
	return source.VerifySnapshot(ctx, capture.request.Workflow, run, snap, controls)
}

// NativePlanRunner derives the complete ordinary configuration from exact owned
// capture bytes, after actual-engine recapture. It performs no runtime lookup;
// Run/Prepare/Resume still apply their ordinary execution prerequisites.
func NativePlanRunner(ctx context.Context, bound *workflows.NativePlanExecution) (*Runner, error) {
	if bound == nil {
		return nil, invalidPlanVerification()
	}
	capture, err := restorePlanVerification(ctx, bound.Capture, bound.Engine)
	if err != nil || capture.identity != bound.ExpectedIdentity || capture.request.Workflow != bound.Entry {
		return nil, invalidPlanVerification()
	}
	cfg, err := capture.executionConfig()
	if err != nil {
		return nil, invalidPlanVerification()
	}
	return &Runner{Config: cfg, Workspace: capture.request.Workspace}, nil
}
