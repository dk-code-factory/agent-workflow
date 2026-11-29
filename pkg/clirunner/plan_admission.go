package clirunner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"sort"
	"strings"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// PlanSource contains an explicit captured artifact. Nonsecret is an input-data
// classification, never a client assertion of provider capability. Secrets and
// unclassified artifacts are neither parsed nor hashed into a public report.
type PlanSource = workflows.NativePlanSource

type PlanAdmissionRequest struct {
	SchemaVersion           int                         `json:"schema_version"`
	Config                  string                      `json:"config"`
	WorkspaceClassification string                      `json:"workspace_classification"`
	Workspace               string                      `json:"workspace"`
	Workflow                string                      `json:"workflow"`
	Sources                 []PlanSource                `json:"sources"`
	InputsClassification    string                      `json:"inputs_classification"`
	Inputs                  map[string]any              `json:"inputs,omitempty"`
	Skills                  []workflows.NativePlanSkill `json:"skills,omitempty"`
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
	Coordinate       string                      `json:"coordinate"`
	Role             string                      `json:"role"`
	RoleIdentity     string                      `json:"role_identity"`
	Status           string                      `json:"status"`
	Reason           string                      `json:"reason,omitempty"`
	Definition       string                      `json:"definition,omitempty"`
	DefinitionDigest string                      `json:"definition_digest,omitempty"`
	Model            string                      `json:"model,omitempty"`
	Effort           string                      `json:"effort,omitempty"`
	NativePolicy     *workflows.NativeTaskPolicy `json:"native_policy,omitempty"`
	NativeTools      []string                    `json:"native_tools"`
	BrokerGrants     []workflows.ToolGrant       `json:"broker_grants"`
	FormattingTool   bool                        `json:"formatting_tool"`
	OutputDigest     string                      `json:"output_digest,omitempty"`
	Workspace        string                      `json:"workspace"`
	Turns            int                         `json:"turns"`
	TurnCeiling      int                         `json:"turn_ceiling"`
	Skill            string                      `json:"skill"`
	CatalogSelection string                      `json:"catalog_selection,omitempty"`
	SelectedSkill    *PlanSkillEvidence          `json:"selected_skill,omitempty"`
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

func planDigest(value any) string {
	data, err := json.Marshal(value) // Only internal typed values reach this helper.
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(append([]byte("native-plan-structural-v1\x00"), data...))
	return hex.EncodeToString(sum[:])
}

// InspectPlan is memory-only: no config loader, resolver, credential lookup,
// runtime pin/preflight, process, network, store, worker or journal is consulted.
// Captured static reusable/catalog occurrences use the same selected role.
// Unsupported dynamic, conversation and iteration shapes remain unadmitted.
func InspectPlan(ctx context.Context, request PlanAdmissionRequest) PlanAdmissionReport {
	return inspectPlan(ctx, request, buildinfo.Metadata())
}

func inspectPlan(ctx context.Context, request PlanAdmissionRequest, build map[string]string) PlanAdmissionReport {
	report := PlanAdmissionReport{SchemaVersion: 1, Kind: "native-plan-admission", PolicyRevision: "native-plan-structural-v1", EngineIdentity: "unverified", Build: build, ExecutionAuthority: "none", LocalRuntime: "not_checked", WorkerPolicy: "standard-engine-defaults", LiveConformance: "not_checked"}
	if managedHex(build["commit"], 40) && managedHex(build["source_fingerprint"], 64) && build["dirty"] == "false" {
		report.EngineIdentity = "verified_from_build_metadata"
	}
	fail := func(code string) PlanAdmissionReport {
		report.Admitted, report.Identity = false, ""
		report.Diagnostics = []string{code}
		return report
	}
	if request.SchemaVersion != 1 {
		return fail("unsupported_schema")
	}
	if ctx.Err() != nil {
		return fail("canceled")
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
	inputs := make([]workflows.NativePlanSource, len(request.Sources))
	files := map[string][]byte{}
	for i, source := range request.Sources {
		inputs[i] = source
		inputs[i].Input.Data = append([]byte(nil), source.Input.Data...)
		if !source.Input.Mode.IsDir() {
			files[source.Input.Path] = inputs[i].Input.Data
		}
	}
	cfg, err := decodeConfig(files[request.Config])
	if err != nil {
		return fail("invalid_config")
	}
	ids := make([]string, 0, len(cfg.Agents))
	for id := range cfg.Agents {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	instructionBudget := workflows.MaxHelperBytes
	for _, id := range ids {
		agent := cfg.Agents[id]
		agent, err = inheritRoleExecution(cfg, id, agent)
		if err != nil {
			return fail("invalid_execution_inheritance")
		}
		endpoint, err := url.Parse(agent.Authentication.Endpoint)
		if err != nil || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || agent.Authentication.Endpoint != "" && (endpoint.Host == "" || endpoint.Scheme != "http" && endpoint.Scheme != "https") {
			return fail("unsafe_credential_endpoint")
		}
		missing := false
		agent, err = loadRoleInstructions(ctx, agent, func(ref string) ([]byte, error) {
			data, ok := files[planSourceReference(request, ref)]
			if !ok {
				missing = true
				return nil, fmt.Errorf("missing instruction resource")
			}
			return data, nil
		}, &instructionBudget)
		if err != nil {
			if ctx.Err() != nil {
				return fail("canceled")
			}
			if missing {
				return fail("missing_instruction_resource")
			}
			return fail("invalid_instruction_resource")
		}
		cfg.Agents[id] = agent
	}
	if err := cfg.Validate(); err != nil {
		return fail("invalid_config")
	}
	plan, err := workflows.InspectNativePlan(ctx, inputs, request.Workflow, workflows.NativePlanSelection{Classification: request.InputsClassification, Inputs: request.Inputs, Skills: request.Skills, Workspace: request.Workspace})
	if err != nil {
		return fail(err.Error()) // InspectNativePlan returns fixed diagnostic codes.
	}
	report.Sources = plan.Sources.Entries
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
		evidence := PlanRoleEvidence{Scope: "configured-role-candidate", Role: id, Provider: role.Provider, Identity: planRoleIdentity(request, report.ConfigDigest, plan.Sources.ID, id, role, build), Selected: id == cfg.NativeRole(), Structural: "supported", Prerequisites: "unverified", Model: role.Model, Workspace: role.Workspace, Limits: role.Limits, Execution: role.Execution, ToolsSpecified: role.Tools != nil, NativeTools: append([]string(nil), role.Tools...), BrokerGrants: append([]workflows.ToolGrant(nil), role.MCPGrants...)}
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
		}
	}
	report.Admitted = len(plan.Tasks) > 0
	var roleWorkspace string
	roleWorkspaceReady := false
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
		evidence := PlanOccurrenceEvidence{Coordinate: task.Coordinate, Role: cfg.NativeRole(), RoleIdentity: selected.Identity, Status: "unadmitted", Skill: "none", Reason: task.Reason, CatalogSelection: task.CatalogSelection}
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
		if evidence.Status == "admitted" && report.EngineIdentity == "unverified" {
			evidence.Status, evidence.Reason = "unadmitted", "engine_identity_unverified"
		}
		if report.EngineIdentity == "unverified" && evidence.SelectedSkill != nil {
			evidence.SelectedSkill.Identity = ""
		}
		if evidence.Status != "admitted" {
			report.Admitted = false
		}
		report.Occurrences = append(report.Occurrences, evidence)
	}
	if ctx.Err() != nil {
		report.Admitted = false
		return fail("canceled")
	}
	if report.EngineIdentity == "unverified" {
		report.Diagnostics = append(report.Diagnostics, "engine_identity_unverified")
	}
	if report.Admitted {
		report.Identity = planDigest(report)
		if report.Identity == "" {
			return fail("invalid_plan_identity")
		}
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
		if err != nil || workflows.ValidateNativePlanOutput(admitted, task.Output) != nil {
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
		if definition.ToolPolicy != "" {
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
	e.NativePolicy, e.Effort = definition.NativePolicy, definition.ReasoningEffort
	if definition.NativePolicy != nil {
		e.NativeTools, e.BrokerGrants = append([]string{}, definition.NativePolicy.NativeTools...), []workflows.ToolGrant{}
	}
	if len(e.BrokerGrants) != 0 {
		e.Reason = "broker_catalog_unverified"
		return e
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
