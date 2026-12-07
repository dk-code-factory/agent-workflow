package clirunner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path"
	"reflect"
	"strings"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/internal/contextfailure"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// PlanSource contains an explicit captured artifact. Nonsecret is an input-data
// classification, never a client assertion of provider capability. Secrets and
// unclassified artifacts are neither parsed nor hashed into a public report.
type PlanSource = workflows.NativePlanSource

type PlanAdmissionRequest struct {
	// NativeRole selects one configured native runtime for this capture only.
	NativeRole              string                        `json:"native_role,omitempty"`
	Envelope                *workflows.NativePlanEnvelope `json:"envelope,omitempty"`
	SchemaVersion           int                           `json:"schema_version"`
	Config                  string                        `json:"config"`
	WorkspaceClassification string                        `json:"workspace_classification"`
	Workspace               string                        `json:"workspace"`
	Workflow                string                        `json:"workflow"`
	Sources                 []PlanSource                  `json:"sources"`
	InputsClassification    string                        `json:"inputs_classification"`
	Inputs                  map[string]any                `json:"inputs,omitempty"`
	Skills                  []workflows.NativePlanSkill   `json:"skills,omitempty"`
}

type PlanRoleEvidence struct {
	Scope          string                `json:"scope"`
	Provider       string                `json:"provider"`
	RuntimeProfile string                `json:"runtime_profile"`
	Role           string                `json:"role"`
	Identity       string                `json:"identity"`
	Selected       bool                  `json:"selected"`
	Structural     string                `json:"structural"`
	Reason         string                `json:"reason,omitempty"`
	Prerequisites  string                `json:"prerequisites"`
	Model          string                `json:"model"`
	Workspace      string                `json:"workspace"`
	Limits         Limits                `json:"limits"`
	Execution      Execution             `json:"execution"`
	ToolsSpecified bool                  `json:"native_tools_specified"`
	NativeTools    []string              `json:"native_tools"`
	BrokerGrants   []workflows.ToolGrant `json:"broker_grants"`
}

type PlanOccurrenceEvidence struct {
	// Raw definition evidence for scoped projections. Excluded from this
	// report's wire form and digest to preserve existing plan identities.
	DefinitionSHA256 string                      `json:"-"`
	Coordinate       string                      `json:"coordinate"`
	Role             string                      `json:"role"`
	RoleIdentity     string                      `json:"role_identity"`
	Status           string                      `json:"status"`
	Reason           string                      `json:"reason,omitempty"`
	Definition       string                      `json:"definition,omitempty"`
	DefinitionDigest string                      `json:"definition_digest,omitempty"`
	Model            string                      `json:"model,omitempty"`
	Effort           string                      `json:"effort,omitempty"`
	EffortProfile    string                      `json:"effort_profile,omitempty"`
	NativePolicy     *workflows.NativeTaskPolicy `json:"native_policy,omitempty"`
	NativeTools      []string                    `json:"native_tools"`
	BrokerGrants     []workflows.ToolGrant       `json:"broker_grants"`
	FormattingTool   bool                        `json:"formatting_tool"`
	OutputDigest     string                      `json:"output_digest,omitempty"`
	Workspace        string                      `json:"workspace"`
	Turns            int                         `json:"turns"`
	ControlsDigest   string                      `json:"controls_digest,omitempty"`
	TurnCeiling      int                         `json:"turn_ceiling"`
	Skill            string                      `json:"skill"`
	CatalogSelection string                      `json:"catalog_selection,omitempty"`
	SelectedSkill    *PlanSkillEvidence          `json:"selected_skill,omitempty"`

	// Application reuse evidence is separate from exact execution binding.
	ReuseEvidence       *PlanOccurrenceReuseEvidence `json:"-"`
	scopedSkillIdentity string                       `json:"-"`
}

// PlanSkillEvidence exposes structural controls and classified asset identities.
// Free-text arguments and child prompts are bound through digests, not echoed.
type PlanSkillEvidence struct {
	Identity                     string                 `json:"identity"`
	Binding                      workflows.SkillBinding `json:"-"`
	BindingRef                   string                 `json:"binding_ref"`
	Profile                      string                 `json:"profile"`
	ArgumentsDigest              string                 `json:"arguments_digest"`
	ChildrenDigest               string                 `json:"children_digest"`
	Resources                    []string               `json:"resources"`
	EffectiveTools               []string               `json:"effective_parent_tools"`
	ResolvedEffort               string                 `json:"resolved_effort"`
	ContinuationRequiresEvidence bool                   `json:"continuation_requires_evidence"`
}

// PlanAdmissionReport is structural evidence, never permission to execute.
// Only fully bound supported occurrences receive a whole-plan identity.
type PlanAdmissionReport struct {
	// Process-local cause, never serialized or restored from a public report.
	interruption       error
	Bound              bool                               `json:"bound"`
	Pending            bool                               `json:"pending"`
	SelectedRole       string                             `json:"selected_role,omitempty"`
	SelectedRuntime    string                             `json:"selected_runtime,omitempty"`
	SelectionBinding   string                             `json:"selection_binding,omitempty"`
	RoleSelection      string                             `json:"role_selection,omitempty"`
	EnvelopeDigest     string                             `json:"envelope_digest,omitempty"`
	Boundaries         []workflows.NativePlanBoundary     `json:"boundaries,omitempty"`
	SchemaVersion      int                                `json:"schema_version"`
	Kind               string                             `json:"kind"`
	PolicyRevision     string                             `json:"policy_revision"`
	EngineIdentity     string                             `json:"engine_identity"`
	Build              map[string]string                  `json:"build"`
	ExecutionAuthority string                             `json:"execution_authority"`
	LocalRuntime       string                             `json:"local_runtime"`
	WorkerPolicy       string                             `json:"worker_policy"`
	LiveConformance    string                             `json:"live_conformance"`
	Admitted           bool                               `json:"admitted"`
	Identity           string                             `json:"identity,omitempty"`
	ConfigDigest       string                             `json:"config_digest,omitempty"`
	Sources            []workflows.AssetEntry             `json:"sources,omitempty"`
	Roles              []PlanRoleEvidence                 `json:"roles,omitempty"`
	Occurrences        []PlanOccurrenceEvidence           `json:"occurrences,omitempty"`
	Diagnostics        []string                           `json:"diagnostics,omitempty"`
	SkillBindings      *workflows.NativePlanSkillBindings `json:"skill_bindings,omitempty"`
}

const planPolicyRevision = "native-plan-structural-v2"

func planDigest(value any) string {
	data, err := json.Marshal(value) // Only internal typed values reach this helper.
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(append([]byte(planPolicyRevision+"\x00"), data...))
	return hex.EncodeToString(sum[:])
}

// InspectPlan is memory-only: no config loader, resolver, credential lookup,
// runtime pin/preflight, process, network, store, worker or journal is consulted.
// Captured static reusable/catalog occurrences use the same selected role.
// Unsupported dynamic, conversation and iteration shapes remain unadmitted.
func InspectPlan(ctx context.Context, request PlanAdmissionRequest) PlanAdmissionReport {
	return inspectPlan(ctx, request, buildinfo.Metadata())
}

// InspectPlanRuntime exposes the configured default role/profile before a
// consumer selects its catalog. It performs only classified captured config
// admission; no workflow occurrence or execution identity is granted.
func InspectPlanRuntime(ctx context.Context, request PlanAdmissionRequest) PlanAdmissionReport {
	return inspectPlanSelection(ctx, request, buildinfo.Metadata(), true)
}
func inspectPlan(ctx context.Context, request PlanAdmissionRequest, build map[string]string) PlanAdmissionReport {
	return inspectPlanSelection(ctx, request, build, false)
}
func inspectPlanSelection(ctx context.Context, request PlanAdmissionRequest, build map[string]string, runtimeOnly bool) PlanAdmissionReport {
	return inspectPlanSelectionComponent(ctx, request, build, runtimeOnly, nil)
}

// ownedPlanInspection is local to one synchronous inspection. Public reports
// never retain the classified source buffers.
type ownedPlanInspection struct {
	report  PlanAdmissionReport
	capture *workflows.NativePlanCapture
}

func inspectPlanSelectionComponent(ctx context.Context, request PlanAdmissionRequest, build map[string]string, runtimeOnly bool, component *workflows.NativeComponentSelection) PlanAdmissionReport {
	return inspectPlanOwned(ctx, request, build, runtimeOnly, component).report
}

func inspectPlanOwned(ctx context.Context, request PlanAdmissionRequest, build map[string]string, runtimeOnly bool, component *workflows.NativeComponentSelection) ownedPlanInspection {
	var capture *workflows.NativePlanCapture
	report := inspectPlanSelectionInto(ctx, request, build, runtimeOnly, component, &capture)
	return ownedPlanInspection{report: report, capture: capture}
}

func inspectPlanSelectionInto(ctx context.Context, request PlanAdmissionRequest, build map[string]string, runtimeOnly bool, component *workflows.NativeComponentSelection, owned **workflows.NativePlanCapture) PlanAdmissionReport {
	return inspectPlanSelectionUsing(ctx, request, build, runtimeOnly, component, owned, nil)
}

// inspectPlanCapture accepts no caller source mapping or supplied success. The
// opaque capture revalidates its owned bytes; the ordinary admission body below
// still derives fresh controls, policy and materialization on every call.
func inspectPlanCapture(ctx context.Context, source *workflows.NativePlanCapture, config, workflow string, build map[string]string, component *workflows.NativeComponentSelection) (ownedPlanInspection, PlanAdmissionRequest) {
	selection := source.Selection()
	request := PlanAdmissionRequest{
		SchemaVersion: 1, Config: config, Workflow: workflow,
		WorkspaceClassification: "nonsecret", Workspace: selection.Workspace,
		InputsClassification: selection.Classification, Inputs: selection.Inputs,
		Skills: selection.Skills, Envelope: selection.Envelope, NativeRole: selection.NativeRole,
	}
	var capture *workflows.NativePlanCapture
	report := inspectPlanSelectionUsing(ctx, request, build, false, component, &capture, source)
	return ownedPlanInspection{report: report, capture: capture}, request
}

func inspectPlanSelectionUsing(ctx context.Context, request PlanAdmissionRequest, build map[string]string, runtimeOnly bool, component *workflows.NativeComponentSelection, owned **workflows.NativePlanCapture, source *workflows.NativePlanCapture) PlanAdmissionReport {
	report := PlanAdmissionReport{SchemaVersion: 1, Kind: "native-plan-admission", PolicyRevision: planPolicyRevision, EngineIdentity: "unverified", Build: build, ExecutionAuthority: "none", LocalRuntime: "not_checked", WorkerPolicy: "standard-engine-defaults", LiveConformance: "not_checked"}
	if managedHex(build["commit"], 40) && managedHex(build["source_fingerprint"], 64) && build["dirty"] == "false" {
		report.EngineIdentity = "verified_from_build_metadata"
	}
	fail := func(code string) PlanAdmissionReport {
		report.Admitted, report.Bound, report.Identity = false, false, ""
		for n := range report.Occurrences {
			report.Occurrences[n].ReuseEvidence = nil
		}
		if code == "input_identity_unverified" || code == "source_identity_unverified" {
			report.ConfigDigest = ""
			report.Sources = nil
			report.Roles = nil
			report.Occurrences = nil
			report.SkillBindings = nil
			report.EnvelopeDigest = ""
			report.Boundaries = nil
		}
		report.Diagnostics = []string{code}
		return report
	}
	failError := func(err error) PlanAdmissionReport {
		if contextfailure.InterruptionOnly(err) {
			report.interruption = err
			return fail("canceled")
		}
		return fail(err.Error())
	}
	if request.SchemaVersion != 1 {
		return fail("unsupported_schema")
	}
	if err := ctx.Err(); err != nil {
		return failError(err)
	}
	if request.WorkspaceClassification != "nonsecret" {
		return fail("workspace_identity_unverified")
	}
	if !path.IsAbs(request.Workspace) || path.Clean(request.Workspace) != request.Workspace || strings.ContainsAny(request.Workspace, "\x00\\") {
		return fail("invalid_workspace_identity")
	}
	if len(request.Sources) > workflows.MaxHelperFiles {
		return fail("source_limit")
	}
	var total int64
	for _, source := range request.Sources {
		if source.Classification != "nonsecret" {
			return fail("source_identity_unverified")
		}
		if int64(len(source.Input.Data)) > workflows.MaxHelperBytes-total {
			return fail("source_limit")
		}
		total += int64(len(source.Input.Data))
	}
	var capture *workflows.NativePlanCapture
	var err error
	if source == nil {
		capture, err = workflows.CaptureNativePlan(ctx, request.Sources, workflows.NativePlanSelection{Classification: request.InputsClassification, Inputs: request.Inputs, Skills: request.Skills, Workspace: request.Workspace, Envelope: request.Envelope, NativeRole: request.NativeRole})
	} else {
		capture, err = source.RevalidateOwned(ctx)
	}
	if err != nil {
		return failError(err)
	}
	cfg, ids, code := loadCapturedConfig(ctx, request, capture)
	if code != "" {
		if code == "canceled" {
			return failError(ctx.Err())
		}
		return fail(code)
	}
	report.SelectedRole, report.RoleSelection = cfg.NativeRole(), "configured-default-for-all-occurrences"
	if request.NativeRole != "" {
		report.RoleSelection = "explicit-configured-role-for-all-occurrences"
	}
	report.SelectionBinding = "captured-config-only"
	if request.Envelope != nil {
		report.EnvelopeDigest = planDigest(request.Envelope)
	}
	manifest := capture.SourceManifest()
	report.Sources = manifest.Entries
	for _, entry := range report.Sources {
		if entry.Path == request.Config && entry.Kind == "file" {
			report.ConfigDigest = entry.SHA256
		}
	}
	if report.ConfigDigest == "" {
		return fail("missing_config")
	}
	var selected PlanRoleEvidence
	for _, id := range ids {
		role := cfg.Agents[id]
		evidence := PlanRoleEvidence{Scope: "configured-role-candidate", Role: id, Provider: role.Provider, Identity: planRoleIdentity(request, report.ConfigDigest, manifest.ID, id, role, build), Selected: id == cfg.NativeRole(), Structural: "supported", Prerequisites: "unverified", Model: role.Model, Workspace: role.Workspace, Limits: role.Limits, Execution: role.Execution, ToolsSpecified: role.Tools != nil, NativeTools: append([]string(nil), role.Tools...), BrokerGrants: append([]workflows.ToolGrant(nil), role.MCPGrants...)}
		if report.EngineIdentity == "unverified" {
			evidence.Identity = ""
		}
		if role.Tools != nil {
			evidence.NativeTools = append([]string{}, role.Tools...)
		}
		if evidence.Execution.Mode == "" {
			evidence.Execution.Mode = "local"
		}
		switch role.Provider {
		case "claude-sdk":
			evidence.RuntimeProfile = "claude-sdk@" + ClaudeSDKVersion
		case "codex-app-server":
			evidence.RuntimeProfile = "codex-app-server@" + CodexProtocolVersion
		}
		if _, reason, err := checkNativeTaskRole(cfg, id); err != nil {
			evidence.Structural, evidence.Reason = "unsupported", reason
		}
		report.Roles = append(report.Roles, evidence)
		if evidence.Selected {
			selected = evidence
			report.SelectedRuntime = evidence.RuntimeProfile
		}
	}
	if runtimeOnly {
		return report
	}
	var plan *workflows.NativePlan
	if component == nil {
		plan, err = capture.Inspect(ctx, request.Workflow)
	} else {
		plan, err = capture.InspectComponentControls(ctx, request.Workflow, *component)
	}
	if err != nil {
		return failError(err)
	}
	report.Boundaries = plan.Boundaries
	report.Admitted = len(plan.Tasks) > 0
	report.Bound = len(plan.Tasks) > 0 || len(plan.Boundaries) > 0
	if len(plan.Boundaries) > 0 {
		report.Pending = true
		report.Admitted = false
	}
	var roleWorkspace string
	roleWorkspaceReady := false
	var reuseRuntime *planReuseRuntimeBase
	definitionInstructions := make(map[string]string)
	// Materialization gives every occurrence a separate definition struct but
	// retains the exact immutable captured source bytes/path. Reuse capture's
	// raw SHA instead of rehashing large repeated (including rejected) sources.
	definitionSources := make(map[string]workflows.AssetEntry, len(report.Sources))
	for _, entry := range report.Sources {
		if entry.Kind == "file" {
			definitionSources[entry.Path] = entry
		}
	}
	for _, task := range plan.Tasks {
		if task.Skill != nil {
			binding, err := plan.SkillBinding(task.SkillBinding)
			if err != nil {
				return fail("invalid_skill_binding")
			}
			invocation := *task.Skill
			invocation.Binding = *binding
			task.Skill = &invocation
		}
		evidence := PlanOccurrenceEvidence{Coordinate: task.Coordinate, Role: cfg.NativeRole(), RoleIdentity: selected.Identity, Status: "unadmitted", Skill: "none", Reason: task.Reason, CatalogSelection: task.CatalogSelection, ControlsDigest: task.ControlsDigest}
		if task.Definition != nil {
			source, ok := definitionSources[task.Definition.Source]
			if !ok || source.Size != int64(len(task.Definition.Bytes)) {
				return fail("source_identity_unverified")
			}
			evidence.DefinitionSHA256 = source.SHA256
		}
		if task.Pending && request.Envelope != nil {
			evidence.Status = "pending"
			report.Pending = true
		}
		if task.Reason != "" || task.Skill != nil {
			evidence.Skill = "unverified"
		}
		if task.Reason == "" {
			role, err := nativeTaskRole(cfg, cfg.NativeRole())
			if err != nil {
				evidence.Reason = "unsupported_native_role"
			} else {
				if !roleWorkspaceReady {
					roleWorkspace = planRoleWorkspace(request, role)
					roleWorkspaceReady = true
				}
				evidence.Workspace = planOccurrenceWorkspace(request.Workspace, roleWorkspace, task)
				if strings.ContainsAny(evidence.Workspace, "\x00\\") || !workerWorkspaceWithinScope(roleWorkspace, evidence.Workspace) {
					evidence.Reason = "unsupported_workspace_controls"
				} else {
					role.Workspace = roleWorkspace
					evidence = inspectNativeOccurrence(evidence, role, task)
				}
			}
		}
		if skill := evidence.SelectedSkill; skill != nil {
			binding := skill.Binding
			compact := binding
			assets := *binding.Assets
			assets.Entries = nil
			compact.Assets = &assets
			if report.SkillBindings == nil {
				report.SkillBindings = &workflows.NativePlanSkillBindings{}
			}
			skill.BindingRef = report.SkillBindings.Add(binding)
			skill.Binding = compact
		}
		if request.Envelope == nil && len(evidence.BrokerGrants) > 0 {
			evidence.Status, evidence.Reason = "unadmitted", "broker_catalog_unverified"
		}
		if evidence.Status == "admitted" && report.EngineIdentity == "unverified" {
			evidence.Status, evidence.Reason = "unadmitted", "engine_identity_unverified"
		}
		if report.EngineIdentity == "unverified" && evidence.SelectedSkill != nil {
			evidence.SelectedSkill.Identity = ""
		}
		if evidence.Status != "admitted" {
			report.Admitted = false
			if evidence.Status != "pending" {
				report.Bound = false
			}
		}
		if evidence.Status == "admitted" {
			if reuseRuntime == nil {
				base := planReusableRuntime(request, cfg.Agents[cfg.NativeRole()], selected.RuntimeProfile, build, definitionSources)
				reuseRuntime = &base
			}
			// The evaluator parses each immutable captured definition once by
			// canonical source. Occurrence admission changes model/policy only;
			// DeveloperInstructions remains that source's resolved string.
			// The source is a memo key, never part of the relevant digest.
			instructionIdentity := ""
			if reuseRuntime.identity != "" {
				var found bool
				instructionIdentity, found = definitionInstructions[task.Definition.Source]
				if !found {
					instructionIdentity = planReuseDigest(task.Definition.DeveloperInstructions)
					definitionInstructions[task.Definition.Source] = instructionIdentity
				}
			}
			evidence.ReuseEvidence = planOccurrenceReuse(*reuseRuntime, instructionIdentity, evidence)
		}
		report.Occurrences = append(report.Occurrences, evidence)
	}
	if err := ctx.Err(); err != nil {
		if !report.Bound {
			return report
		}
		return failError(err)
	}
	if report.EngineIdentity == "unverified" {
		report.Bound = false
		report.Diagnostics = append(report.Diagnostics, "engine_identity_unverified")
	}
	if report.Bound && request.Envelope != nil && component == nil {
		role, err := nativeTaskRole(cfg, cfg.NativeRole())
		if err != nil {
			return fail("unsupported_native_role")
		}
		controls := workflows.NativePlanStructuralControls{
			Task: func(d *workflows.AgentDefinition) (*workflows.AgentDefinition, error) {
				return admitNativeTaskControls(role, d)
			},
			Output: func(o *workflows.AgentOutputContract) error {
				return admitNativeOutputControls(cfg.NativeRole(), role, o)
			},
			Skill: func(s *workflows.SkillInvocation) (*workflows.SkillInvocation, error) {
				return admitSkillTaskControls(role, s)
			},
		}
		if err := capture.ValidateStructuralControls(ctx, request.Workflow, controls); err != nil {
			if contextfailure.InterruptionOnly(err) {
				return failError(err)
			}
			return fail("unsupported_pending_controls")
		}
	}
	if report.Bound {
		report.Identity = planDigest(report)
		if report.Identity == "" {
			return fail("invalid_plan_identity")
		}
	}
	if report.Bound && !runtimeOnly && component == nil {
		*owned = capture
	}
	return report
}

// Selected workspaces have already passed shared admission and request-wide
// construction accounting. Reuse their immutable text before scope checks.
func planOccurrenceWorkspace(base, roleWorkspace string, task workflows.NativePlanTask) string {
	if task.Skill != nil {
		return task.Skill.Workspace
	}
	if task.Workspace == "" {
		return roleWorkspace
	}
	if path.IsAbs(task.Workspace) {
		return task.Workspace
	}
	return path.Join(base, task.Workspace)
}

func inspectNativeOccurrence(e PlanOccurrenceEvidence, role Agent, task workflows.NativePlanTask) PlanOccurrenceEvidence {
	for _, member := range task.CatalogMembers {
		admitted, err := admitNativeTaskControls(role, member)
		if err != nil || workflows.ValidateNativePlanOutput(admitted, task.Output) != nil || admitted != nil && admitted.NativeEffortProfile != "" && task.Skill != nil {
			e.Reason = "unsupported_catalog_member_controls"
			return e
		}
	}
	definition, err := admitNativeTaskControls(role, task.Definition)
	if err != nil {
		e.Reason = "unsupported_definition_controls"
		return e
	}
	if err := admitNativeOutputControls(e.Role, role, task.Output); err != nil {
		e.Reason = "unsupported_output_controls"
		return e
	}
	if err := workflows.ValidateNativePlanOutput(definition, task.Output); err != nil {
		e.Reason = "unsupported_policy_output_controls"
		return e
	}
	ceiling := workflows.EffectiveWorkerTurnCeiling(workflows.DefaultWorkerLimits().MaxTurns, role.Limits.MaxTurns)
	turns, err := workflows.ResolveWorkerTurns(task.Turns, ceiling)
	if err != nil {
		e.Reason = "unsupported_turn_controls"
		return e
	}
	if task.Skill != nil {
		if definition.ToolPolicy != "" || definition.NativeEffortProfile != "" {
			e.Reason = "unsupported_skill_policy"
			return e
		}
		plan := *task.Skill
		plan.Children = append([]workflows.SkillChild(nil), task.Skill.Children...)
		if task.SkillDefaultModel {
			plan.Model = definition.Model
			for i := range plan.Children {
				plan.Children[i].Model = definition.Model
			}
		}
		admitted, err := admitSkillTaskControls(role, &plan)
		if err != nil {
			e.Reason = "unsupported_skill_controls"
			return e
		}
		if !workerWorkspaceWithinScope(role.Workspace, admitted.Workspace) {
			e.Reason = "unsupported_workspace_controls"
			return e
		}
		e.scopedSkillIdentity = planScopedSkillIdentity(admitted)
		e.Skill, e.Workspace = "selected", admitted.Workspace
		e.Model, e.Effort = admitted.Model, admitted.Effort
		e.SelectedSkill = &PlanSkillEvidence{Identity: planDigest(admitted), Binding: admitted.Binding, Profile: admitted.Profile, ArgumentsDigest: planDigest(admitted.Arguments), ChildrenDigest: planDigest(admitted.Children), Resources: append([]string{}, admitted.Resources...), EffectiveTools: append([]string{}, admitted.EffectiveTools...), ResolvedEffort: admitted.ResolvedEffort, ContinuationRequiresEvidence: admitted.ContinuationRequiresEvidence}
		e.NativeTools, e.BrokerGrants = append([]string{}, role.Tools...), append([]workflows.ToolGrant{}, role.MCPGrants...)
		e.Status, e.Reason, e.Turns, e.TurnCeiling = "admitted", "", turns, ceiling
		e.Definition, e.DefinitionDigest = definition.Source, planDigest(definition.Bytes)
		e.FormattingTool, e.OutputDigest = task.Output != nil && task.Output.Schema != nil, planDigest(task.Output)
		return e
	}
	e.Model = definition.Model
	if task.Model != "" {
		e.Model = task.Model
	}
	if e.Model == "" || strings.Contains(e.Model, "${{") {
		e.Reason = "unresolved_model"
		return e
	}
	e.NativeTools, e.BrokerGrants = append([]string{}, role.Tools...), append([]workflows.ToolGrant{}, role.MCPGrants...)
	e.EffortProfile = definition.NativeEffortProfile
	if e.EffortProfile != "" && e.Model != workflows.ClaudeNativeHighModel {
		e.Reason = "native_effort_model_changed"
		return e
	}
	e.NativePolicy, e.Effort = definition.NativePolicy, definition.ReasoningEffort
	if definition.NativePolicy != nil {
		e.NativeTools, e.BrokerGrants = append([]string{}, definition.NativePolicy.NativeTools...), []workflows.ToolGrant{}
	}
	if len(e.BrokerGrants) != 0 {
		if _, err := planEngineBrokerCatalog(Config{Agents: map[string]Agent{"selected": role}}); err != nil {
			e.Reason = "broker_catalog_unverified"
			return e
		}
	}
	e.Status, e.Reason, e.Turns, e.TurnCeiling = "admitted", "", turns, ceiling
	e.Definition, e.DefinitionDigest = definition.Source, planDigest(definition.Bytes)
	e.FormattingTool = task.Output != nil && task.Output.Schema != nil
	e.OutputDigest = planDigest(task.Output)
	if e.OutputDigest == "" {
		e.Status, e.Reason = "unadmitted", "invalid_output_identity"
	}
	return e
}

func planRoleWorkspace(request PlanAdmissionRequest, role Agent) string {
	if role.Workspace == "" {
		return request.Workspace
	}
	if path.IsAbs(role.Workspace) {
		return path.Clean(role.Workspace)
	}
	return path.Join(request.Workspace, path.Dir(request.Config), role.Workspace)
}

func planRoleIdentity(request PlanAdmissionRequest, configDigest, sources, id string, role Agent, build map[string]string) string {
	// Only declared nonsecret config and captured instruction bytes reach here;
	// credential references are retained, never resolved to credential values.
	role.Workspace = planRoleWorkspace(request, role)
	for _, ref := range []*string{&role.Bridge, &role.Authentication.CredentialFile} {
		if *ref != "" && !path.IsAbs(*ref) {
			*ref = path.Join(request.Workspace, path.Dir(request.Config), *ref)
		}
	}
	return planDigest(struct {
		ConfigReference string
		ConfigDigest    string
		Sources         string
		Role            string
		ResolvedRole    Agent
		Build           map[string]string
		Inputs          map[string]any
		Skills          []workflows.NativePlanSkill
	}{request.Config, configDigest, sources, id, role, build, request.Inputs, request.Skills})
}

func planSourceReference(request PlanAdmissionRequest, ref string) string {
	if strings.ContainsAny(ref, "\x00\\") {
		return ""
	}
	if path.IsAbs(ref) {
		ref = path.Clean(ref)
		prefix := strings.TrimSuffix(request.Workspace, "/") + "/"
		if !strings.HasPrefix(ref, prefix) {
			return "" // An absolute resource outside the declared capture has no source.
		}
		return strings.TrimPrefix(ref, prefix)
	}
	return path.Join(path.Dir(request.Config), ref)
}

// The actual imminent occurrence and effect-free inspection use exactly the
// same selected profile, turn, output, tool-policy and workspace checks.
func admitNativeOccurrenceControls(id string, role Agent, request workflows.AgentRequest) (workflows.AgentRequest, error) {
	if _, err := workflows.AgentTaskPrompt(request.Prompt, request.Input); err != nil {
		return request, err
	}
	if request.AgentID != id || request.Definition == nil {
		return request, invalidPlanVerification()
	}
	task := workflows.NativePlanTask{Definition: request.Definition, Output: request.Output, Model: request.Model, Workspace: request.Workspace, Turns: request.Turns, Skill: request.Skill}
	evidence := PlanOccurrenceEvidence{Role: id, Status: "unadmitted", Workspace: request.Workspace}
	if evidence.Workspace == "" {
		evidence.Workspace = role.Workspace
	}
	if !workerWorkspaceWithinScope(role.Workspace, evidence.Workspace) {
		return request, invalidPlanVerification()
	}
	evidence = inspectNativeOccurrence(evidence, role, task)
	if evidence.Status != "admitted" {
		return request, invalidPlanVerification()
	}
	request.Model, request.Workspace, request.Turns = evidence.Model, evidence.Workspace, evidence.Turns
	return request, nil
}

// InspectPlanRuntime compares captured role selection with this actual runner
// without requiring an admitted graph, probing runtime availability or granting
// a plan identity. It is suitable for catalog selection before full admission.
func (r *Runner) InspectPlanRuntime(ctx context.Context, request PlanAdmissionRequest) PlanAdmissionReport {
	report := InspectPlanRuntime(ctx, request)
	reject := func() PlanAdmissionReport {
		report.Bound, report.Admitted, report.Identity = false, false, ""
		report.SelectionBinding = "unverified"
		report.SelectedRole, report.SelectedRuntime = "", ""
		report.Roles = nil
		report.Diagnostics = []string{"configured_runtime_selection_changed"}
		return report
	}
	if r == nil || r.Workspace != request.Workspace || report.SelectedRole == "" {
		return reject()
	}
	sources, err := workflows.CaptureNativePlan(ctx, request.Sources, workflows.NativePlanSelection{Classification: request.InputsClassification, Inputs: request.Inputs, Skills: request.Skills, Workspace: request.Workspace, Envelope: request.Envelope, NativeRole: request.NativeRole})
	if err != nil {
		return reject()
	}
	captured := &capturedPlan{request: request, sources: sources}
	original, err := captured.workspaceConfig()
	if err != nil {
		return reject()
	}
	if !reflect.DeepEqual(r.Config, original) {
		projected, err := captured.projectedRoleConfig()
		if err != nil || !reflect.DeepEqual(r.Config, projected) {
			return reject()
		}
	}
	report.SelectionBinding = "actual-configured-runner"
	return report
}
