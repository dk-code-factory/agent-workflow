package clirunner

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func reuseOccurrence(t *testing.T, report PlanAdmissionReport) PlanOccurrenceReuseEvidence {
	t.Helper()
	if len(report.Occurrences) == 0 || report.Occurrences[0].ReuseEvidence == nil {
		t.Fatalf("missing reuse evidence: %+v", report)
	}
	e := *report.Occurrences[0].ReuseEvidence
	if e.Status != "admitted" || len(e.Identity) != 64 || len(e.RuntimeIdentity) != 64 || len(e.WorkspaceIdentity) != 64 {
		t.Fatalf("unadmitted reuse evidence: %+v", e)
	}
	return e
}

func TestPlanReuseRelevantControlsAreIndependentOfGlobalProvenance(t *testing.T) {
	baseline := inspectTestPlan(t, nativePlanFixture())
	key := reuseOccurrence(t, baseline)
	for _, variant := range []string{"sibling-role", "unrelated-source", "unused-input", "selection-order", "task-input"} {
		t.Run(variant, func(t *testing.T) {
			request := nativePlanFixture()
			switch variant {
			case "sibling-role":
				replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, "writer-model", "unrelated-model", 1) })
			case "unrelated-source":
				request.Sources = append(request.Sources, PlanSource{Classification: "nonsecret", Input: workflows.AssetInput{Path: "unrelated.txt", Mode: 0644, Data: []byte("unrelated")}})
			case "unused-input":
				request.InputsClassification, request.Inputs = "nonsecret", map[string]any{"unused": "new enclosing input"}
				replacePlanSource(&request, request.Workflow, func(s string) string { return "on: {workflow_call: {inputs: {unused: {type: string}}}}\n" + s })
			case "selection-order":
				replacePlanSource(&request, request.Workflow, func(s string) string {
					return strings.Replace(s, "steps: [", "steps: [{id: sibling, uses: agent/run, with: {agent: reviewer.yaml, prompt: Other}}, ", 1)
				})
			case "task-input":
				replacePlanSource(&request, request.Workflow, func(s string) string {
					return strings.Replace(s, "prompt: Review", "prompt: Changed task prompt, input: {opaque: changed}", 1)
				})
			}
			changed := inspectTestPlan(t, request)
			got := reuseOccurrence(t, changed)
			if got != key {
				t.Fatalf("unrelated %s changed scoped identity: %+v != %+v", variant, got, key)
			}
			if changed.Identity == baseline.Identity || changed.Occurrences[0].RoleIdentity == baseline.Occurrences[0].RoleIdentity && variant != "selection-order" && variant != "task-input" {
				t.Fatal("global provenance stopped distinguishing enclosing changes")
			}
		})
	}
}

func TestPlanReuseInvalidatesRelevantResolvedChanges(t *testing.T) {
	baseline := reuseOccurrence(t, inspectTestPlan(t, nativePlanFixture()))
	for _, variant := range []string{"instructions", "definition-instructions", "model", "execution-inherited", "authentication-ref", "bridge-bytes", "bridge-ref", "workspace", "turns", "tools", "build", "output"} {
		t.Run(variant, func(t *testing.T) {
			request := nativePlanFixture()
			build := testPlanBuild()
			switch variant {
			case "instructions":
				replacePlanSource(&request, "role.md", func(s string) string { return s + "Changed instructions" })
			case "definition-instructions":
				replacePlanSource(&request, "workflows/reviewer.yaml", func(s string) string {
					return strings.Replace(s, "Inspect the proposal", "Inspect another proposal", 1)
				})
			case "model":
				replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, "reader-model", "new-model", 1) })
			case "execution-inherited":
				replacePlanSource(&request, request.Config, func(s string) string { return "execution: {cleanup: strict}\n" + s })
			case "authentication-ref":
				replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, "TOKEN_REFERENCE", "OTHER_TOKEN_REFERENCE", 1) })
			case "bridge-bytes":
				replacePlanSource(&request, "bridge/bridge.mjs", func(s string) string { return s + "//changed" })
			case "bridge-ref":
				for _, src := range request.Sources {
					if src.Input.Path == "bridge/bridge.mjs" {
						src.Input.Path = "bridge/other.mjs"
						request.Sources = append(request.Sources, src)
						break
					}
				}
				replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, "bridge/bridge.mjs", "bridge/other.mjs", 1) })
			case "workspace":
				request.Workspace = "/other-workspace"
			case "turns":
				replacePlanSource(&request, request.Workflow, func(s string) string { return strings.Replace(s, "prompt: Review", "prompt: Review, turns: 4", 1) })
			case "tools":
				replacePlanSource(&request, "workflows/reviewer.yaml", func(s string) string { return strings.Replace(s, "tool-policy: read-only\n", "", 1) })
			case "build":
				build["source_fingerprint"] = strings.Repeat("c", 64)
			case "output":
				replacePlanSource(&request, request.Workflow, func(s string) string {
					return strings.Replace(s, "prompt: Review", "prompt: Review, output: {format: json, repair-attempts: 0}", 1)
				})
			}
			report := inspectPlan(t.Context(), request, build)
			if len(report.Occurrences) == 0 || report.Occurrences[0].Status != "admitted" {
				t.Fatalf("mutation not admitted: %+v", report)
			}
			got := reuseOccurrence(t, report)
			if got.Identity == baseline.Identity {
				t.Fatal("relevant change retained reuse evidence")
			}
		})
	}
}

func TestPlanReuseSkillOmitsIncidentalBindingsAndUnusedAssets(t *testing.T) {
	baseline := reuseOccurrence(t, inspectTestPlan(t, selectedSkillPlanFixture()))
	if baseline.SkillStatus != "admitted" || baseline.SkillIdentity == "" {
		t.Fatal("missing scoped selected skill")
	}
	for _, variant := range []string{"unused-asset", "directory", "occurrence", "arguments", "entry", "resource", "resource-mode", "model"} {
		t.Run(variant, func(t *testing.T) {
			request := selectedSkillPlanFixture()
			switch variant {
			case "unused-asset":
				replacePlanSource(&request, "captures/review/unselected.txt", func(s string) string { return s + "changed unused asset" })
			case "directory":
				request.Inputs["selected"] = map[string]any{"directory": "/different-capture-root"}
			case "occurrence":
				replacePlanSource(&request, request.Workflow, func(s string) string {
					return strings.Replace(s, "steps: [", "steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Other}}, ", 1)
				})
			case "arguments":
				request.Inputs["subject"] = "Changed selected argument"
			case "entry":
				replacePlanSource(&request, "captures/review/SKILL.md", func(s string) string { return s + "Changed selected instructions" })
			case "resource":
				replacePlanSource(&request, "captures/review/note.txt", func(s string) string { return s + "Changed selected resource" })
			case "resource-mode":
				for i := range request.Sources {
					if request.Sources[i].Input.Path == "captures/review/note.txt" {
						request.Sources[i].Input.Mode = 0600
					}
				}
			case "model":
				replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, "reader-model", "other-model", 1) })
			}
			report := inspectTestPlan(t, request)
			if variant == "occurrence" {
				report.Occurrences = report.Occurrences[1:]
			}
			got := reuseOccurrence(t, report)
			stable := variant == "unused-asset" || variant == "directory" || variant == "occurrence"
			if (got == baseline) != stable {
				t.Fatalf("wrong scoped skill relevance: %s %+v %+v", variant, baseline, got)
			}
		})
	}
}

func TestPlanReusePreservesLegacyWireIdentityAndRejectsUnverified(t *testing.T) {
	report := inspectTestPlan(t, nativePlanFixture())
	before, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	for i := range report.Occurrences {
		report.Occurrences[i].ReuseEvidence = nil
		report.Occurrences[i].scopedSkillIdentity = ""
	}
	after, _ := json.Marshal(report)
	if string(before) != string(after) || strings.Contains(string(before), "runtime_identity") {
		t.Fatal("scoped evidence changed legacy wire")
	}
	report.Identity = ""
	if planDigest(report) != inspectTestPlan(t, nativePlanFixture()).Identity {
		t.Fatal("scoped evidence changed global plan identity")
	}
	request := nativePlanFixture()
	unverified := inspectPlan(t.Context(), request, map[string]string{})
	if unverified.Occurrences[0].ReuseEvidence != nil {
		t.Fatal("unverified engine gained scoped authority")
	}
	request.WorkspaceClassification = ""
	if r := inspectTestPlan(t, request); len(r.Occurrences) != 0 {
		t.Fatal("unverified workspace gained scoped evidence")
	}
	selected := inspectTestPlan(t, selectedSkillPlanFixture())
	saved, _ := json.Marshal(selected)
	e := reuseOccurrence(t, selected)
	encoded, _ := json.Marshal(e)
	for _, value := range []string{"TOKEN_REFERENCE", "bridge.mjs", "Captured role instructions", "the captured proposal", "note.txt", "/virtual-workspace"} {
		if strings.Contains(string(encoded), value) {
			t.Fatal("private scoped data leaked", value)
		}
	}
	for i := range selected.Occurrences {
		selected.Occurrences[i].ReuseEvidence = nil
		selected.Occurrences[i].scopedSkillIdentity = ""
	}
	restored, _ := json.Marshal(selected)
	if !reflect.DeepEqual(saved, restored) {
		t.Fatal("skill legacy wire changed")
	}
}

func TestPlanReuseCodexSandboxAndAuthenticationReferences(t *testing.T) {
	fixture := func() PlanAdmissionRequest {
		request := nativePlanFixture()
		replacePlanSource(&request, request.Config, func(string) string {
			return "agent-runtime: reader\nagents:\n  reader:\n    provider: codex-app-server\n    model: fixture-model\n    sandbox: read-only\n    authentication: {mode: native, credential-file: first-auth-reference}\n"
		})
		replacePlanSource(&request, "workflows/reviewer.yaml", func(s string) string { return strings.Replace(s, "tool-policy: read-only\n", "", 1) })
		return request
	}
	baseline := reuseOccurrence(t, inspectTestPlan(t, fixture()))
	for _, variant := range []string{"sandbox", "credential-file", "provider", "effort"} {
		t.Run(variant, func(t *testing.T) {
			request := fixture()
			switch variant {
			case "sandbox":
				replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, "sandbox: read-only", "sandbox: workspace-write", 1) })
			case "credential-file":
				replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, "first-auth-reference", "second-auth-reference", 1) })
			case "effort":
				replacePlanSource(&request, "workflows/reviewer.yaml", func(s string) string { return s + "reasoning-effort: high\n" })
			case "provider":
				request = nativePlanFixture()
				replacePlanSource(&request, "workflows/reviewer.yaml", func(s string) string { return strings.Replace(s, "tool-policy: read-only\n", "", 1) })
			}
			got := reuseOccurrence(t, inspectTestPlan(t, request))
			if got.Identity == baseline.Identity {
				t.Fatal("relevant runtime control retained identity")
			}
		})
	}
}

func TestPlanReusePendingRejectedAndMissingBridgeRemainHeld(t *testing.T) {
	for _, variant := range []string{"pending", "invalid-permission", "missing-bridge"} {
		t.Run(variant, func(t *testing.T) {
			request := nativePlanFixture()
			switch variant {
			case "pending":
				request.InputsClassification = "nonsecret"
				request.Envelope = &workflows.NativePlanEnvelope{Version: 1}
				replacePlanSource(&request, request.Workflow, func(s string) string {
					return strings.Replace(s, "prompt: Review", "prompt: '${{ steps.previous.outputs.prompt }}'", 1)
				})
			case "invalid-permission":
				replacePlanSource(&request, request.Config, func(s string) string {
					return strings.Replace(s, "    model: reader-model", "    permission-mode: dontAsk\n    model: reader-model", 1)
				})
			case "missing-bridge":
				for i, source := range request.Sources {
					if source.Input.Path == "bridge/bridge.mjs" {
						request.Sources = append(request.Sources[:i], request.Sources[i+1:]...)
						break
					}
				}
			}
			report := inspectTestPlan(t, request)
			for _, o := range report.Occurrences {
				if o.ReuseEvidence != nil && (o.ReuseEvidence.Status == "admitted" || o.ReuseEvidence.Identity != "") {
					t.Fatal("held occurrence gained reusable identity", o)
				}
			}
			if variant == "missing-bridge" && (report.Occurrences[0].ReuseEvidence == nil || report.Occurrences[0].ReuseEvidence.Reason != "bridge_identity_unverified") {
				t.Fatal("missing bridge not explicit", report)
			}
		})
	}
}

func TestPlanReuseSelectedSkillChildrenAndTableReordering(t *testing.T) {
	fixture := func() PlanAdmissionRequest {
		request := selectedSkillPlanFixture()
		request.Inputs["other"] = map[string]any{"directory": "/unused/other"}
		request.Skills = append(request.Skills, workflows.NativePlanSkill{Input: "other", Prefix: "captures/other"})
		request.Sources = append(request.Sources, PlanSource{Classification: "nonsecret", Input: workflows.AssetInput{Path: "captures/other/SKILL.md", Mode: 0644, Data: []byte("---\nname: other\ndescription: Unrelated skill\n---\nUnused skill instructions.\n")}})
		replacePlanSource(&request, request.Workflow, func(s string) string {
			return strings.Replace(s, "subject: {type: string}", "subject: {type: string}, other: {type: skill}", 1)
		})
		return request
	}
	baseline := reuseOccurrence(t, inspectTestPlan(t, fixture()))
	request := fixture()
	request.Skills[0], request.Skills[1] = request.Skills[1], request.Skills[0]
	replacePlanSource(&request, "captures/other/SKILL.md", func(s string) string { return s + "changed unrelated skill" })
	if got := reuseOccurrence(t, inspectTestPlan(t, request)); got != baseline {
		t.Fatal("unrelated skill/table ordering changed selected evidence", baseline, got)
	}
	// Exercise an actually admitted child profile, rather than fabricated child data.
	request = selectedSkillPlanFixture()
	replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, "reader-model", "claude-sonnet-4-6", 1) })
	replacePlanSource(&request, request.Workflow, func(s string) string {
		return strings.Replace(s, "evidence: {invocation: required}", "children: [{name: lookup, prompt: Read the resource, description: Look up data, tools: [Read], resources: [note.txt], model: inherit, max-turns: 2, max-calls: 1, background: false}], evidence: {invocation: required, children: [lookup]}", 1)
	})
	child := reuseOccurrence(t, inspectTestPlan(t, request))
	replacePlanSource(&request, request.Workflow, func(s string) string { return strings.Replace(s, "Read the resource", "Read another resource", 1) })
	changed := reuseOccurrence(t, inspectTestPlan(t, request))
	if child.SkillIdentity == changed.SkillIdentity || child.Identity == changed.Identity {
		t.Fatal("selected child prompt change retained scoped evidence")
	}
}

func TestPlanReuseExternalIdentitiesRemainExplicitlyUnsupported(t *testing.T) {
	request := nativePlanFixture()
	report := inspectTestPlan(t, request)
	occurrence := report.Occurrences[0]
	task := workflows.NativePlanTask{Definition: &workflows.AgentDefinition{DeveloperInstructions: "resolved"}}
	for _, role := range []Agent{
		{ManagedBuild: &ManagedBuild{Manifest: "/private/manifest"}},
		{Execution: Execution{NetworkRuntime: "unresolved"}},
		{Provider: "codex-app-server", Authentication: Authentication{Mode: "native"}},
	} {
		base := planReusableRuntime(request, role, "profile", testPlanBuild(), nil)
		evidence := planOccurrenceReuse(base, task, occurrence)
		if evidence.Status != "unsupported" || evidence.Reason == "" || evidence.Identity != "" || evidence.RuntimeIdentity != "" {
			t.Fatal("unresolved external identity gained reuse evidence", evidence)
		}
	}
}

func TestPlanReuseBrokerGrantsAndEnclosingRequestRemainSeparate(t *testing.T) {
	request := nativePlanFixture()
	request.InputsClassification = "nonsecret"
	request.Envelope = &workflows.NativePlanEnvelope{Version: 1, RequestID: "first-request"}
	replacePlanSource(&request, "workflows/reviewer.yaml", func(s string) string { return strings.Replace(s, "tool-policy: read-only\n", "", 1) })
	replacePlanSource(&request, request.Config, func(s string) string {
		return strings.Replace(s, "tools: [Read, Bash]", "tools: [Read]\n    mcp-grants: [{server: engine, tool: worker_status}]", 1)
	})
	first := inspectTestPlan(t, request)
	key := reuseOccurrence(t, first)
	request.Envelope.RequestID = "second-request"
	second := inspectTestPlan(t, request)
	if reuseOccurrence(t, second) != key || first.Identity == second.Identity {
		t.Fatal("new enclosing request polluted scoped evidence or lost exact provenance")
	}
	replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, "tool: worker_status", "tool: worker_send", 1) })
	if got := reuseOccurrence(t, inspectTestPlan(t, request)); got.Identity == key.Identity {
		t.Fatal("effective broker grant change retained reuse identity")
	}
}

func TestPlanReuseNeverBindsCredentialValues(t *testing.T) {
	t.Setenv("TOKEN_REFERENCE", "FIRST_PRIVATE_SECRET_VALUE")
	first := reuseOccurrence(t, inspectTestPlan(t, nativePlanFixture()))
	t.Setenv("TOKEN_REFERENCE", "SECOND_PRIVATE_SECRET_VALUE")
	second := reuseOccurrence(t, inspectTestPlan(t, nativePlanFixture()))
	if first != second {
		t.Fatal("credential values influenced cold scoped evidence")
	}
}

func TestPlanReuseContainerDeclarationsInvalidateWithoutRuntimeCalls(t *testing.T) {
	request := nativePlanFixture()
	replacePlanSource(&request, "workflows/reviewer.yaml", func(s string) string { return strings.Replace(s, "tool-policy: read-only\n", "", 1) })
	replacePlanSource(&request, request.Config, func(s string) string {
		return "execution: {mode: container, runtime: podman, image: fixture@sha256:" + strings.Repeat("a", 64) + "}\n" + s
	})
	first := reuseOccurrence(t, inspectTestPlan(t, request))
	replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, strings.Repeat("a", 64), strings.Repeat("b", 64), 1) })
	second := reuseOccurrence(t, inspectTestPlan(t, request))
	if first.Identity == second.Identity {
		t.Fatal("container declaration changed without invalidating scoped evidence")
	}
}
