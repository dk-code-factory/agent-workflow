package clirunner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"sort"
	"unicode/utf8"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/internal/contextfailure"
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
	if _, err := workflows.CanonicalAssetPath(record.Config); err != nil {
		return planVerificationRecord{}, invalidPlanVerification()
	}
	workflow, err := workflows.CanonicalLocalRef(record.Workflow)
	if err != nil || workflow != record.Workflow {
		return planVerificationRecord{}, invalidPlanVerification()
	}
	return record, nil
}

func recordedPlanEngine() bool {
	build := buildinfo.Metadata()
	return managedHex(build["commit"], 40) && managedHex(build["source_fingerprint"], 64) && build["dirty"] == "false"
}

// Verification diagnostics are fixed except for identifiable interrupted reads.
func planVerificationError(err error) error {
	if contextfailure.InterruptionOnly(err) {
		return err
	}
	return invalidPlanVerification()
}

// Recompute with this process's real build metadata, never a supplied Build map
// or a retained report. The protocol fixes fresh schema/classification labels;
// CaptureNativePlan/InspectPlan still enforce bytes, paths and secret guards.
func recapturePlanVerification(ctx context.Context, sources *workflows.NativePlanCapture, config, entry string) (*capturedPlan, error) {
	if sources == nil || !recordedPlanEngine() {
		return nil, invalidPlanVerification()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	record := sources.Record()
	request := PlanAdmissionRequest{
		SchemaVersion: 1, Config: config, Workflow: entry,
		WorkspaceClassification: "nonsecret", Workspace: record.Selection.Workspace,
		Sources: record.Sources, InputsClassification: record.Selection.Classification,
		Inputs: record.Selection.Inputs, Skills: record.Selection.Skills, Envelope: record.Selection.Envelope, NativeRole: record.Selection.NativeRole,
	}
	capture, err := capturePlan(ctx, request)
	if err != nil {
		return nil, planVerificationError(err)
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
	if err != nil {
		return nil, planVerificationError(err)
	}
	if actual.identity != c.identity || !reflect.DeepEqual(actual.build, c.build) {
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
	if err != nil {
		return nil, planVerificationError(err)
	}
	if actual.identity != record.PlanSHA256 || actual.sources.Record().Identity != record.SourceSHA256 {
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
	if err != nil || !c.planExecutionSupported(cfg.Execution) {
		return Config{}, invalidPlanVerification()
	}
	for _, role := range cfg.Agents {
		if role.ManagedBuild != nil || len(role.MCPGrants) != 0 && c.request.Envelope == nil || !c.planExecutionSupported(role.Execution) {
			return Config{}, invalidPlanVerification()
		}
	}
	if _, err := nativeTaskRole(cfg, cfg.NativeRole()); err != nil {
		return Config{}, invalidPlanVerification()
	}
	// discoverMCP returns an allocated empty filtered catalog without grants.
	// Preserve that exact [] identity even though no server is contacted.
	catalog, err := planEngineBrokerCatalog(cfg)
	if err != nil {
		return Config{}, err
	}
	return withNativePlanCatalog(stampNativePlanRoles(cfg), catalog), nil
}

// This role-only helper remains a partial comparison. It does not invoke
// workflow projection or replace the complete actual-engine verifier below.
// Build/source recapture and all snapshot/ownership/effect checks still apply.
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
	if err != nil {
		return nil, planVerificationError(err)
	}
	if capture.identity != expected {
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
	capture, err := restorePlanVerification(ctx, source, raw)
	if err != nil {
		return workflows.NativePlanStructuralControls{}, nil, runtimeexec.Policy{}, err
	}
	return r.nativePlanControls(capture)
}

// AdmitNativePlanOccurrence is only the imminent control comparison. The
// executor must independently verify the complete fresh owned family before
// entering this dispatch. Re-read just config/instructions from the immutable
// capture and compare the current runner; never recapture unrelated resources
// or retain a successful comparison across effects.
func (r *Runner) AdmitNativePlanOccurrence(ctx context.Context, source *workflows.NativePlanCapture, raw json.RawMessage, request workflows.AgentRequest) (workflows.AgentRequest, error) {
	record, err := decodePlanVerificationRecord(raw)
	if err != nil || source == nil || !recordedPlanEngine() || !reflect.DeepEqual(record.Build, buildinfo.Metadata()) || record.SourceSHA256 != source.Identity() {
		return request, invalidPlanVerification()
	}
	if err := ctx.Err(); err != nil {
		return request, err
	}
	selection := source.Selection()
	capture := &capturedPlan{sources: source, request: PlanAdmissionRequest{Config: record.Config, Workflow: record.Workflow, Workspace: selection.Workspace, Envelope: selection.Envelope, NativeRole: selection.NativeRole}}
	controls, _, _, err := r.nativePlanControls(capture)
	if err != nil {
		return request, err
	}
	return controls.Occurrence(request)
}

func (r *Runner) nativePlanControls(capture *capturedPlan) (workflows.NativePlanStructuralControls, json.RawMessage, runtimeexec.Policy, error) {
	var controls workflows.NativePlanStructuralControls
	if r == nil || r.Workspace != capture.request.Workspace {
		return controls, nil, runtimeexec.Policy{}, invalidPlanVerification()
	}
	original, err := capture.workspaceConfig()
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
	scopeRole := role
	if scopeRole.Workspace == "" {
		scopeRole.Workspace = capture.request.Workspace
	}
	controls.Occurrence = func(request workflows.AgentRequest) (workflows.AgentRequest, error) {
		return admitNativeOccurrenceControls(projected.NativeRole(), scopeRole, request)
	}
	controls.Task = func(definition *workflows.AgentDefinition) (*workflows.AgentDefinition, error) {
		return admitNativeTaskControls(role, definition)
	}
	controls.Output = func(contract *workflows.AgentOutputContract) error {
		return admitNativeOutputControls(projected.NativeRole(), role, contract)
	}
	controls.Skill = func(plan *workflows.SkillInvocation) (*workflows.SkillInvocation, error) {
		return admitSkillTaskControls(role, plan)
	}
	roles, err := json.Marshal(projected)
	return controls, roles, projected.CommandExecutionPolicy(), err
}

// VerifyNativePlan is the actual engine's complete retained-source comparison.
// Runtime availability stays separate; ordinary execution prerequisites still run.
func (r *Runner) VerifyNativePlan(ctx context.Context, source *workflows.NativePlanCapture, raw json.RawMessage, run workflows.Run, snap workflows.Snapshot) error {
	verifier, err := r.PrepareNativePlanVerification(ctx, source, raw, run.OriginID)
	if err != nil {
		return err
	}
	return verifier.VerifyNativePlan(ctx, source, raw, run, snap)
}

// VerifyNativePlanAdmission checks the actual engine's complete pure envelope
// before pinning, discovery, prerequisites or owned asset staging. Runtime
// implementation contracts and occurrence witnesses do not exist at this gate.
func (r *Runner) VerifyNativePlanAdmission(ctx context.Context, source *workflows.NativePlanCapture, raw json.RawMessage, run workflows.Run, snap workflows.Snapshot) error {
	capture, err := restorePlanVerification(ctx, source, raw)
	if err != nil {
		return planVerificationError(err)
	}
	if capture.request.Envelope == nil || run.NativePlanSHA != capture.identity || snap.NativePlan == nil || snap.NativePlan.SHA256 != capture.identity {
		return invalidPlanVerification()
	}
	controls, roles, policy, err := r.nativePlanControls(capture)
	if err != nil || !bytes.Equal(roles, snap.Roles) || !reflect.DeepEqual(policy, snap.Execution) {
		return invalidPlanVerification()
	}
	projection, err := source.PrepareEnvelopeSnapshotVerification(ctx, capture.request.Workflow, run.OriginID, controls)
	if err != nil {
		return err
	}
	return projection.VerifyAdmission(ctx, run, snap)
}

// PrepareNativePlanVerification never caches across captures or store reads.
// One complete pure source projection serves the independently checked members.
func (r *Runner) PrepareNativePlanVerification(ctx context.Context, source *workflows.NativePlanCapture, raw json.RawMessage, origin string) (workflows.NativePlanVerifier, error) {
	capture, err := restorePlanVerification(ctx, source, raw)
	if err != nil {
		return nil, planVerificationError(err)
	}
	controls, roles, policy, err := r.nativePlanControls(capture)
	if err != nil {
		return nil, err
	}
	// This supported envelope excludes network runtime pins. PinPolicy here
	// only derives the ordinary local UID/GID defaults; it performs no probes.
	if policy.NetworkRuntime != "" || policy.Network != nil {
		return nil, invalidPlanVerification()
	}
	policy, err = runtimeexec.PinPolicy(ctx, policy)
	if err != nil {
		return nil, err
	}
	if capture.request.Envelope != nil {
		projection, err := source.PrepareEnvelopeSnapshotVerification(ctx, capture.request.Workflow, origin, controls)
		if err != nil {
			return nil, err
		}
		return projection.BindEngineVerification(capture.identity, raw, roles, policy), nil
	}
	projection, err := source.PrepareSnapshotVerification(ctx, capture.request.Workflow, origin, true, controls)
	if err != nil {
		return nil, err
	}
	identity := capture.identity
	engine := bytes.Clone(raw)
	return workflows.NativePlanVerifierFunc(func(ctx context.Context, actual *workflows.NativePlanCapture, record json.RawMessage, run workflows.Run, snap workflows.Snapshot) error {
		if actual != source || !bytes.Equal(record, engine) || identity != run.NativePlanSHA || snap.NativePlan == nil || snap.NativePlan.SHA256 != identity || run.OriginID != origin || !bytes.Equal(roles, snap.Roles) || !reflect.DeepEqual(policy, snap.Execution) {
			return invalidPlanVerification()
		}
		// Preserve the complete supported ordinary envelope; no field is erased to
		// make a comparison pass. Other envelopes require their own trusted binding.
		if snap.Parallel != 4 || snap.Package != nil || len(snap.Event) != 0 || snap.RequestID != "" || len(snap.SecretRefs) != 0 || len(snap.CredentialAliases) != 0 || len(snap.RequiredSecrets) != 0 || len(snap.ActionContracts) != 0 || !workflows.JSONValuesEqual(snap.Metadata, map[string]any{"origin_run_id": origin}) {
			return invalidPlanVerification()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return projection.Verify(ctx, run, snap)
	}), nil
}

// NativePlanRunner derives the complete ordinary configuration from exact owned
// capture bytes, after actual-engine recapture. It performs no runtime lookup;
// Run/Prepare/Resume still apply their ordinary execution prerequisites.
func NativePlanRunner(ctx context.Context, bound *workflows.NativePlanExecution) (*Runner, error) {
	if bound == nil {
		return nil, invalidPlanVerification()
	}
	capture, err := restorePlanVerification(ctx, bound.Capture, bound.Engine)
	if err != nil {
		return nil, planVerificationError(err)
	}
	if capture.identity != bound.ExpectedIdentity || capture.request.Workflow != bound.Entry {
		return nil, invalidPlanVerification()
	}
	var cfg Config
	if capture.request.NativeRole != "" {
		cfg, err = capture.projectedRoleConfig()
	} else {
		cfg, err = capture.executionConfig()
	}
	if err != nil {
		return nil, invalidPlanVerification()
	}
	return &Runner{Config: cfg, Workspace: capture.request.Workspace}, nil
}

func (c *capturedPlan) planExecutionSupported(execution Execution) bool {
	if c.request.Envelope == nil {
		return planExecutionHasNoExternalPins(execution)
	}
	// Network runtime identities require an independent runtime capture protocol.
	// Container image/runtime declarations are structural; ordinary admission pins
	// them and retains the exact implementation in the occurrence witness.
	return execution.NetworkRuntime == "" && execution.Network == nil
}

// Engine broker schemas are engine-owned and can be pinned without discovery.
// External MCP catalogs need an independent captured-server identity protocol.
func planEngineBrokerCatalog(cfg Config) ([]workflows.ToolDefinition, error) {
	wanted := map[workflows.ToolGrant]bool{}
	for _, role := range cfg.Agents {
		for _, grant := range role.MCPGrants {
			if grant.Server != "engine" {
				return nil, invalidPlanVerification()
			}
			wanted[grant] = true
		}
	}
	out := []workflows.ToolDefinition{}
	for _, definition := range workflows.EngineTools() {
		grant := workflows.ToolGrant{Server: definition.Server, Tool: definition.Name}
		if !wanted[grant] {
			continue
		}
		pinned, err := fingerprintTool(definition)
		if err != nil {
			return nil, err
		}
		out = append(out, pinned)
		delete(wanted, grant)
	}
	if len(wanted) != 0 {
		return nil, invalidPlanVerification()
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Server == out[j].Server {
			return out[i].Name < out[j].Name
		}
		return out[i].Server < out[j].Server
	})
	return out, nil
}

// PrepareNativePlanHistory reconstructs only an owned completed family's read
// verifier. Store completion validation and separate CURRENT effect gates are
// mandatory; this does not change nativePlanControls or runtime inspection.
func (r *Runner) PrepareNativePlanHistory(ctx context.Context, source *workflows.NativePlanCapture, raw json.RawMessage, origin string) (workflows.NativePlanVerifier, error) {
	if r == nil || source == nil || r.Workspace != source.Record().Selection.Workspace {
		return nil, invalidPlanVerification()
	}
	capture, err := restorePlanVerification(ctx, source, raw)
	if err != nil {
		return nil, err
	}
	bound := &workflows.NativePlanExecution{Capture: source, Engine: raw, Entry: capture.request.Workflow, ExpectedIdentity: capture.identity}
	pinned, err := NativePlanRunner(ctx, bound)
	if err != nil {
		return nil, err
	}
	return pinned.PrepareNativePlanVerification(ctx, source, raw, origin)
}
