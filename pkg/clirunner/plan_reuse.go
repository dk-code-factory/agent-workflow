package clirunner

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// PlanOccurrenceReuseEvidence is versioned application analysis evidence, never
// execution authority. It excludes enclosing request/occurrence identities and
// task prompt/input values: applications must bind their own task semantics.
// It is deliberately absent from legacy report JSON and whole-plan identities.
type PlanOccurrenceReuseEvidence struct {
	Version           int    `json:"version"`
	Status            string `json:"status"`
	Reason            string `json:"reason,omitempty"`
	Identity          string `json:"identity,omitempty"`
	RuntimeIdentity   string `json:"runtime_identity,omitempty"`
	WorkspaceIdentity string `json:"workspace_identity,omitempty"`
	SkillStatus       string `json:"skill_status"`
	SkillIdentity     string `json:"skill_identity,omitempty"`
}

const planReuseVersion = "native-occurrence-reuse-v1"

func planReuseDigest(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	hash := sha256.New()
	_, _ = hash.Write([]byte(planReuseVersion + "\x00"))
	_, _ = hash.Write(raw)
	return hex.EncodeToString(hash.Sum(nil))
}

// Only the admitted materialization matters here. SourceDigest can include
// unused source files; OriginID, ID and Occurrence belong to execution binding.
// None of those enclosing identities may invalidate an unchanged selected skill.
func planScopedSkillIdentity(plan *workflows.SkillInvocation) string {
	if plan == nil || plan.Binding.Assets == nil {
		return ""
	}
	entries, err := plan.Binding.Assets.ManifestEntries()
	if err != nil || workflows.ValidateAssetEntries(entries) != nil {
		return ""
	}
	copy := *plan
	copy.ID, copy.Occurrence, copy.Workspace = "", "", ""
	binding := copy.Binding
	assets := *binding.Assets
	assets.OriginID, assets.Entries = "", entries
	binding.SourceDigest, binding.Assets = "", &assets
	copy.Binding = binding
	return planReuseDigest(copy)
}

// planReuseRuntimeBase is immutable and inspection-local. Resolve and hash the
// selected role's shared instruction bytes and runtime references once, rather
// than copying them into every occurrence's JSON preimage.
type planReuseRuntimeBase struct {
	identity string
	reason   string
}

func planReusableRuntime(request PlanAdmissionRequest, role Agent, profile string, build map[string]string, sources map[string]workflows.AssetEntry) planReuseRuntimeBase {
	unsupported := func(reason string) planReuseRuntimeBase { return planReuseRuntimeBase{reason: reason} }
	// Captured YAML does not resolve/verify a managed manifest. Do not hash its
	// path and pretend that it pins a resolved binary, policy or build profile.
	if role.ManagedBuild != nil {
		return unsupported("managed_build_identity_unverified")
	}
	if role.Execution.NetworkRuntime != "" && role.Execution.Network == nil {
		return unsupported("network_runtime_identity_unverified")
	}
	if role.Provider == "codex-app-server" && role.Authentication.Mode == "native" && role.Authentication.CredentialFile == "" {
		return unsupported("authentication_reference_unverified")
	}
	if role.Provider == "claude-sdk" {
		// This helper resolves only the declared/default variable name.
		reference, err := claudeSDKCredentialReference(role.Authentication)
		if err != nil {
			return unsupported("authentication_reference_unverified")
		}
		role.Authentication.CredentialEnv = reference
	}
	// Resolve references without opening any file, credential or executable.
	role.Workspace = ""
	for _, ref := range []*string{&role.Bridge, &role.Authentication.CredentialFile} {
		if *ref != "" && !path.IsAbs(*ref) {
			*ref = path.Join(request.Workspace, path.Dir(request.Config), *ref)
		}
	}
	var bridge, sdk workflows.AssetEntry
	if role.Bridge != "" {
		var ok bool
		bridge, ok = sources[planSourceReference(request, role.Bridge)]
		if !ok {
			return unsupported("bridge_identity_unverified")
		}
		sdk = sources[path.Join(path.Dir(planSourceReference(request, role.Bridge)), "node_modules/@anthropic-ai/claude-agent-sdk/package.json")]
	}
	// Keep only shared resolved controls here. Role defaults for model, tools
	// and grants are replaced by each occurrence's effective admitted controls.
	role.Instructions = nil
	role.Model, role.Tools, role.MCPGrants = "", nil, nil
	if role.Execution.Mode == "" {
		role.Execution.Mode = "local"
	}
	return planReuseRuntimeBase{identity: planReuseDigest(struct {
		Role         Agent
		Profile      string
		Build        map[string]string
		Policy       string
		WorkerPolicy string
		Bridge, SDK  workflows.AssetEntry
	}{role, profile, build, planPolicyRevision, "standard-engine-defaults", bridge, sdk})}
}

func planOccurrenceReuse(base planReuseRuntimeBase, task workflows.NativePlanTask, occurrence PlanOccurrenceEvidence) *PlanOccurrenceReuseEvidence {
	e := &PlanOccurrenceReuseEvidence{Version: 1, Status: "unsupported", SkillStatus: "none", Reason: base.reason}
	if base.identity == "" {
		return e
	}
	e.RuntimeIdentity = planReuseDigest(struct {
		RuntimeBase              string
		Instructions             string
		Model, Effort, Workspace string
		NativeTools              []string
		BrokerGrants             []workflows.ToolGrant
		PolicyControls           *workflows.NativeTaskPolicy
		Turns, TurnCeiling       int
		FormattingTool           bool
		OutputDigest             string
	}{base.identity, task.Definition.DeveloperInstructions, occurrence.Model, occurrence.Effort, occurrence.Workspace, occurrence.NativeTools, occurrence.BrokerGrants, occurrence.NativePolicy, occurrence.Turns, occurrence.TurnCeiling, occurrence.FormattingTool, occurrence.OutputDigest})
	e.WorkspaceIdentity = planReuseDigest(occurrence.Workspace)
	if occurrence.Skill == "selected" {
		e.SkillStatus, e.SkillIdentity = "admitted", occurrence.scopedSkillIdentity
		if e.SkillIdentity == "" {
			e.Reason = "skill_identity_unverified"
			e.SkillStatus = "unsupported"
			e.RuntimeIdentity, e.WorkspaceIdentity = "", ""
			return e
		}
	}
	e.Status = "admitted"
	e.Identity = planReuseDigest([]string{e.RuntimeIdentity, e.WorkspaceIdentity, e.SkillStatus, e.SkillIdentity})
	return e
}
