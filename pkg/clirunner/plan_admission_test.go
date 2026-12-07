package clirunner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// Synthetic engine metadata exercises structural identity without creating an
// artifact build or allowing request data to attest engine/provider capability.
func testPlanBuild() map[string]string {
	build := buildinfo.Metadata()
	build["commit"], build["source_fingerprint"], build["dirty"] = strings.Repeat("a", 40), strings.Repeat("b", 64), "false"
	return build
}

func inspectTestPlan(t *testing.T, request PlanAdmissionRequest) PlanAdmissionReport {
	t.Helper()
	return inspectPlan(t.Context(), request, testPlanBuild())
}

func nativePlanFixture() PlanAdmissionRequest {
	request := PlanAdmissionRequest{SchemaVersion: 1, Config: "agents.yml", Workflow: "workflows/main.yml", Workspace: "/virtual-workspace", WorkspaceClassification: "nonsecret"}
	for name, data := range map[string]string{
		"agents.yml":              "agent-runtime: reader\nagents:\n  reader:\n    provider: claude-sdk\n    bridge: bridge/bridge.mjs\n    model: reader-model\n    tools: [Read, Bash]\n    instructions: [role.md]\n    authentication: {mode: native, credential-env: TOKEN_REFERENCE}\n  writer:\n    provider: claude-sdk\n    bridge: bridge/bridge.mjs\n    model: writer-model\n    tools: [Write]\n    authentication: {mode: native, credential-env: TOKEN_REFERENCE}\n",
		"workflows/main.yml":      "jobs: {review: {steps: [{id: inspect, uses: agent/run, with: {agent: reviewer.yaml, prompt: Review}}]}}\n",
		"workflows/reviewer.yaml": "name: reviewer\ndescription: Review changes\ninstructions: Inspect the proposal\ntool-policy: read-only\n",
		"role.md":                 "Captured role instructions.\n", "bridge/bridge.mjs": "// captured bridge, never executed\n",
		"bridge/node_modules/@anthropic-ai/claude-agent-sdk/package.json": `{"version":"0.3.334"}`,
	} {
		request.Sources = append(request.Sources, PlanSource{Classification: "nonsecret", Input: workflows.AssetInput{Path: name, Mode: 0644, Data: []byte(data)}})
	}
	return request
}

func replacePlanSource(request *PlanAdmissionRequest, name string, edit func(string) string) {
	for i := range request.Sources {
		if request.Sources[i].Input.Path == name {
			request.Sources[i].Input.Data = []byte(edit(string(request.Sources[i].Input.Data)))
		}
	}
}

func TestInspectPlanDefaultBindingAndExactRoleIsolation(t *testing.T) {
	request := nativePlanFixture()
	before, _ := json.Marshal(request)
	first := inspectTestPlan(t, request)
	if !first.Admitted || first.Identity == "" || len(first.Occurrences) != 1 || len(first.Roles) != 2 {
		t.Fatal("default native plan not bound", first)
	}
	task := first.Occurrences[0]
	if task.Role != "reader" || task.Model != "reader-model" || task.Skill != "none" || task.Workspace != request.Workspace || !reflect.DeepEqual(task.NativeTools, []string{"Read"}) || task.NativePolicy.Profile != claudeNativeReadOnlyProfile {
		t.Fatal("selected occurrence borrowed another role's controls", task)
	}
	if first.ExecutionAuthority != "none" || first.LocalRuntime != "not_checked" || first.LiveConformance != "not_checked" {
		t.Fatal("structural evidence acquired execution/live authority", first)
	}
	for left, right := 0, len(request.Sources)-1; left < right; left, right = left+1, right-1 {
		request.Sources[left], request.Sources[right] = request.Sources[right], request.Sources[left]
	}
	if reordered := inspectTestPlan(t, request); reordered.Identity != first.Identity {
		t.Fatal("source ordering changed canonical identity", reordered.Identity, first.Identity)
	}
	replacePlanSource(&request, "agents.yml", func(s string) string { return strings.Replace(s, "agent-runtime: reader", "agent-runtime: writer", 1) })
	writer := inspectTestPlan(t, request)
	if !writer.Admitted || writer.Identity == first.Identity || writer.Occurrences[0].Model != "writer-model" || len(writer.Occurrences[0].NativeTools) != 0 || writer.Occurrences[0].Role == task.Role {
		t.Fatal("same-provider role selection was not isolated", writer)
	}
	original := nativePlanFixture()
	// Compare input content without relying on the map-derived fixture order.
	for _, src := range original.Sources {
		found := false
		for _, input := range request.Sources {
			if input.Input.Path == src.Input.Path && input.Input.Path != "agents.yml" {
				found = reflect.DeepEqual(input, src)
			}
		}
		if src.Input.Path != "agents.yml" && !found {
			t.Fatal("inspection changed its captured input", string(before), src.Input.Path)
		}
	}
}

func TestInspectPlanInvalidatesChangedCapturedSources(t *testing.T) {
	baseline := inspectTestPlan(t, nativePlanFixture())
	for _, name := range []string{"agents.yml", "workflows/main.yml", "workflows/reviewer.yaml", "role.md", "bridge/bridge.mjs"} {
		t.Run(name, func(t *testing.T) {
			request := nativePlanFixture()
			replacePlanSource(&request, name, func(s string) string { return s + "\n# changed captured bytes\n" })
			changed := inspectTestPlan(t, request)
			if !changed.Admitted || changed.Identity == baseline.Identity || changed.Roles[0].Identity == baseline.Roles[0].Identity {
				t.Fatal("changed source retained old plan/role identity", name, changed)
			}
		})
	}
}

func TestInspectPlanRejectsUnclassifiedSourcesWithoutDigests(t *testing.T) {
	for _, class := range []string{"secret", "", "unknown"} {
		t.Run(class, func(t *testing.T) {
			request := nativePlanFixture()
			for i := range request.Sources {
				request.Sources[i].Classification = class
				request.Sources[i].Input.Data = []byte("SECRET_CANARY_191")
			}
			if plan, err := workflows.InspectNativePlan(t.Context(), request.Sources, request.Workflow); err == nil || plan != nil {
				t.Fatal("workflow helper bypassed source classification", plan, err)
			}
			report := inspectTestPlan(t, request)
			encoded, err := json.Marshal(report)
			if err != nil || report.Admitted || report.Identity != "" || report.ConfigDigest != "" || len(report.Sources) != 0 || strings.Contains(string(encoded), "SECRET_CANARY_191") {
				t.Fatal("secret/unclassified bytes reached public evidence", string(encoded), err)
			}
		})
	}
}

func TestInspectPlanKeepsUnsupportedOccurrencesUnadmitted(t *testing.T) {
	for _, variant := range []string{"skill", "catalog", "unresolved-catalog", "reusable", "dynamic-model", "condition", "parent-condition", "missing-definition", "missing-instruction", "sdk-version", "unsupported-output", "duplicate", "non-yaml"} {
		t.Run(variant, func(t *testing.T) {
			request := nativePlanFixture()
			switch variant {
			case "skill":
				replacePlanSource(&request, request.Workflow, func(s string) string {
					return "on: {workflow_call: {inputs: {selected: {type: skill}}}}\njobs: {review: {steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Review, skill: {input: selected, evidence: {invocation: required}}}}]}}\n"
				})
			case "catalog":
				replacePlanSource(&request, request.Workflow, func(s string) string {
					return strings.Replace(s, "agent: reviewer.yaml", "agent: {select: review, definitions: {review: reviewer.yaml}}", 1)
				})
			case "unresolved-catalog":
				replacePlanSource(&request, request.Workflow, func(s string) string {
					return strings.Replace(s, "agent: reviewer.yaml", "agent: {select: '${{ inputs.choice }}', definitions: {review: reviewer.yaml}}", 1)
				})
			case "reusable":
				replacePlanSource(&request, request.Workflow, func(s string) string { return "jobs: {review: {uses: workflows/child.yml}}\n" })
			case "dynamic-model":
				replacePlanSource(&request, request.Workflow, func(s string) string {
					return strings.Replace(s, "prompt: Review", "prompt: Review, model: '${{ inputs.model }}'", 1)
				})
			case "condition":
				replacePlanSource(&request, request.Workflow, func(s string) string {
					return strings.Replace(s, "id: inspect,", "id: inspect, if: '${{ inputs.ready }}',", 1)
				})
			case "parent-condition":
				replacePlanSource(&request, request.Workflow, func(s string) string {
					return "jobs: {review: {steps: [{id: outer, if: '${{ inputs.ready }}', sequence: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Review}}]}]}}\n"
				})
			case "missing-definition":
				replacePlanSource(&request, request.Workflow, func(s string) string { return strings.Replace(s, "reviewer.yaml", "missing.yaml", 1) })
			case "missing-instruction":
				replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, "role.md", "missing.md", 1) })
			case "sdk-version":
				replacePlanSource(&request, "bridge/node_modules/@anthropic-ai/claude-agent-sdk/package.json", func(s string) string { return `{"version":"unknown"}` })
			case "unsupported-output":
				replacePlanSource(&request, request.Workflow, func(s string) string { return strings.Replace(s, "prompt: Review", "prompt: Review, output: json", 1) })
			case "duplicate":
				request.Sources = append(request.Sources, request.Sources[0])
			case "non-yaml":
				replacePlanSource(&request, request.Workflow, func(s string) string { return strings.Replace(s, "reviewer.yaml", "reviewer.md", 1) })
				for i := range request.Sources {
					if request.Sources[i].Input.Path == "workflows/reviewer.yaml" {
						request.Sources[i].Input.Path = "workflows/reviewer.md"
					}
				}
			}
			report := inspectTestPlan(t, request)
			if variant == "catalog" {
				if !report.Admitted || report.Identity == "" || len(report.Occurrences) != 1 || report.Occurrences[0].CatalogSelection != "review" {
					t.Fatal("original static catalog scenario did not receive its now-supported binding", report)
				}
				return
			}
			if variant == "sdk-version" {
				assertPlanRuntimeUnverified(t, report)
				if report.Identity == inspectTestPlan(t, nativePlanFixture()).Identity {
					t.Fatal("changed captured SDK bytes retained the old identity", report)
				}
				return
			}
			if report.Admitted || report.Identity != "" || len(report.Diagnostics)+len(report.Occurrences) == 0 {
				t.Fatal("unhandled occurrence obtained a successful whole-plan binding", variant, report)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if report := inspectPlan(ctx, nativePlanFixture(), testPlanBuild()); report.Admitted || report.Identity != "" || !reflect.DeepEqual(report.Diagnostics, []string{"canceled"}) {
		t.Fatal("canceled inspection produced admission", report)
	}
}

func TestInspectPlanDoesNotStartConfiguredCommandsOrProbeState(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "command-started")
	command := filepath.Join(root, "configured-command")
	if err := os.WriteFile(command, []byte(fmt.Sprintf("#!/bin/sh\nprintf started > %q\nexit 1\n", marker)), 0700); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	gateway := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer gateway.Close()
	t.Setenv("TOKEN_REFERENCE", "ENV_SECRET_CANARY_191")
	request := nativePlanFixture()
	request.Workspace = root
	replacePlanSource(&request, request.Config, func(s string) string {
		s = strings.ReplaceAll(s, "provider: claude-sdk", "provider: claude-sdk\n    command: "+command)
		return strings.ReplaceAll(s, "authentication: {mode: native, credential-env: TOKEN_REFERENCE}", "authentication: {mode: gateway, endpoint: '"+gateway.URL+"', credential-env: TOKEN_REFERENCE}")
	})
	for _, variant := range []string{"success", "missing-runtime"} {
		if variant == "missing-runtime" {
			replacePlanSource(&request, "bridge/node_modules/@anthropic-ai/claude-agent-sdk/package.json", func(s string) string { return "{}" })
		}
		report := inspectTestPlan(t, request)
		assertPlanRuntimeUnverified(t, report)
		encoded, _ := json.Marshal(report)
		if calls.Load() != 0 || strings.Contains(string(encoded), "ENV_SECRET_CANARY_191") {
			t.Fatal("inspection queried a provider or read a credential", calls.Load(), string(encoded))
		}
		if _, err := os.Lstat(marker); !os.IsNotExist(err) {
			t.Fatal("inspection executed the configured command", err)
		}
		if _, err := os.Lstat(filepath.Join(root, ".agent-workflow")); !os.IsNotExist(err) {
			t.Fatal("inspection created controller state", err)
		}
	}
}

func TestInspectPlanDefaultSelectorStepModelAndSourceModes(t *testing.T) {
	request := nativePlanFixture()
	replacePlanSource(&request, request.Config, func(s string) string {
		s = strings.Replace(s, "agent-runtime: reader\n", "", 1)
		return strings.Replace(s, "  reader:", "  codex:", 1)
	})
	replacePlanSource(&request, request.Workflow, func(s string) string {
		return strings.Replace(s, "prompt: Review", "prompt: Review, model: step-model", 1)
	})
	baseline := inspectTestPlan(t, request)
	if !baseline.Admitted || baseline.Occurrences[0].Role != "codex" || baseline.Occurrences[0].Model != "step-model" {
		t.Fatal("default role or step model precedence changed", baseline)
	}
	for i := range request.Sources {
		if request.Sources[i].Input.Path == "role.md" {
			request.Sources[i].Input.Mode = 0600
		}
	}
	if changed := inspectTestPlan(t, request); !changed.Admitted || changed.Identity == baseline.Identity {
		t.Fatal("changed source mode retained a binding", changed)
	}
	replacePlanSource(&request, request.Config, func(s string) string {
		return strings.Replace(s, "    provider: claude-sdk", "    provider: claude-sdk\n    execution: {mode: container, image: declared-image}", 1)
	})
	if container := inspectTestPlan(t, request); container.Admitted || container.Identity != "" {
		t.Fatal("same-provider container role borrowed local read-only support", container)
	}
}

func TestInspectPlanUnsafeIdentityErrorsContainNoValuesOrDigests(t *testing.T) {
	for _, variant := range []string{"workspace", "endpoint", "malformed-config"} {
		t.Run(variant, func(t *testing.T) {
			request := nativePlanFixture()
			switch variant {
			case "workspace":
				request.Workspace, request.WorkspaceClassification = "/SECRET_CANARY_191", "secret"
			case "endpoint":
				replacePlanSource(&request, request.Config, func(s string) string {
					return strings.Replace(s, "mode: native,", "mode: gateway, endpoint: 'https://user:SECRET_CANARY_191@example.invalid',", 1)
				})
			case "malformed-config":
				replacePlanSource(&request, request.Config, func(s string) string { return "unsupported: SECRET_CANARY_191" })
			}
			report := inspectTestPlan(t, request)
			encoded, _ := json.Marshal(report)
			if report.Admitted || report.Identity != "" || report.ConfigDigest != "" || len(report.Sources) != 0 || strings.Contains(string(encoded), "SECRET_CANARY_191") {
				t.Fatal("unsafe identity material reached a public binding", string(encoded))
			}
		})
	}
}

func TestPlanConfigCaptureRetainsFileLoaderInheritance(t *testing.T) {
	request := nativePlanFixture()
	cleanup := "strict"
	if runtime.GOOS == "darwin" {
		// Local strict cleanup is deliberately unsupported on macOS.
		cleanup = "process-group"
	}
	replacePlanSource(&request, request.Config, func(s string) string {
		return fmt.Sprintf("execution: {mode: local, cleanup: %s}\n", cleanup) + s
	})
	root := t.TempDir()
	for _, source := range request.Sources {
		if source.Input.Path != request.Config && source.Input.Path != "role.md" {
			continue
		}
		if err := os.WriteFile(filepath.Join(root, source.Input.Path), source.Input.Data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	loaded, err := LoadConfig(filepath.Join(root, request.Config))
	if err != nil {
		t.Fatal(err)
	}
	report := inspectTestPlan(t, request)
	if !report.Admitted {
		t.Fatal(report)
	}
	for _, candidate := range report.Roles {
		role := loaded.Agents[candidate.Role]
		if role.Execution.Mode != "local" || role.Execution.Cleanup != cleanup || !reflect.DeepEqual(candidate.Execution, role.Execution) || candidate.Model != role.Model || candidate.ToolsSpecified != (role.Tools != nil) {
			t.Fatal("memory/file admission controls disagree", candidate, role)
		}
	}
	if loaded.Agents["reader"].InstructionText != "Captured role instructions.\n\n" {
		t.Fatal("shared instruction capture changed", loaded.Agents["reader"].InstructionText)
	}
}

func TestInspectPlanNeverBindsUnknownEngineIdentity(t *testing.T) {
	build := testPlanBuild()
	build["source_fingerprint"] = "unrecorded"
	report := inspectPlan(t.Context(), nativePlanFixture(), build)
	if report.Admitted || report.Identity != "" || report.EngineIdentity != "unverified" {
		t.Fatal("unrecorded engine acquired a binding", report)
	}
	for _, role := range report.Roles {
		if role.Identity != "" {
			t.Fatal("unrecorded engine acquired a role binding", role)
		}
	}
	for _, task := range report.Occurrences {
		if task.Status == "admitted" || task.RoleIdentity != "" {
			t.Fatal("unrecorded engine acquired an occurrence binding", task)
		}
	}
	actual := InspectPlan(t.Context(), nativePlanFixture())
	if actual.Build["source_fingerprint"] != buildinfo.SourceFingerprint {
		t.Fatal("public API substituted client/test engine metadata", actual.Build)
	}
}

func TestInspectPlanSeparatesFormattingFromNativeGrant(t *testing.T) {
	request := nativePlanFixture()
	replacePlanSource(&request, request.Workflow, func(s string) string {
		return strings.Replace(s, "prompt: Review", "prompt: Review, output: {schema: {type: object}, repair-attempts: 0}", 1)
	})
	report := inspectTestPlan(t, request)
	if !report.Admitted || len(report.Occurrences) != 1 {
		t.Fatal(report)
	}
	task := report.Occurrences[0]
	if !task.FormattingTool || !reflect.DeepEqual(task.NativeTools, []string{"Read"}) || len(task.BrokerGrants) != 0 || task.OutputDigest == "" {
		t.Fatal("formatting broadened native or broker authority", task)
	}
}

func TestInspectPlanRejectsDynamicNamedOutput(t *testing.T) {
	for _, value := range []string{"literal", "${{ inputs.choice }}"} {
		t.Run(value, func(t *testing.T) {
			request := nativePlanFixture()
			replacePlanSource(&request, request.Workflow, func(s string) string {
				return "on: {workflow_call: {inputs: {choice: {type: string, default: a}}}}\nschemas: {result: {type: object, properties: {value: {type: string, enum: ['" + value + "']}}}}\n" + strings.Replace(s, "prompt: Review", "prompt: Review, output: {schema: result, repair-attempts: 0}", 1)
			})
			report := inspectTestPlan(t, request)
			if len(report.Occurrences) != 1 {
				t.Fatal("named schema did not reach occurrence inspection", report)
			}
			task := report.Occurrences[0]
			if value == "literal" {
				if !report.Admitted || report.Identity == "" || task.Status != "admitted" || task.OutputDigest == "" || !task.FormattingTool || !reflect.DeepEqual(task.NativeTools, []string{"Read"}) || len(task.BrokerGrants) != 0 {
					t.Fatal("static named schema lost its exact native/formatting binding", report)
				}
			} else if report.Admitted || report.Identity != "" || task.Status != "unadmitted" || task.Reason != "unresolved_output_contract" || task.OutputDigest != "" {
				t.Fatal("dynamic named schema acquired a resolved control binding", report)
			}
		})
	}
}

func TestInspectPlanRespectsSelectedRoleTurnCeiling(t *testing.T) {
	for _, tc := range []struct {
		name, turns string
		ceiling     int
		admitted    bool
	}{
		{"exceeds", "2", 1, false},
		{"equal", "1", 1, true},
		{"default-turns", "", 1, true},
		{"uncapped-role", "2", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := nativePlanFixture()
			replacePlanSource(&request, request.Config, func(s string) string {
				return strings.Replace(s, "    model: reader-model", fmt.Sprintf("    limits: {max-turns: %d}\n    model: reader-model", tc.ceiling), 1)
			})
			if tc.turns != "" {
				replacePlanSource(&request, request.Workflow, func(s string) string {
					return strings.Replace(s, "prompt: Review", "prompt: Review, turns: "+tc.turns, 1)
				})
			}
			report := inspectTestPlan(t, request)
			if report.Admitted != tc.admitted || len(report.Occurrences) != 1 || (report.Identity != "") != tc.admitted {
				t.Fatal("turn ceiling admission disagreed", report)
			}
			task := report.Occurrences[0]
			if !tc.admitted && (task.Status != "unadmitted" || task.Reason != "unsupported_turn_controls" || task.OutputDigest != "" || task.DefinitionDigest != "") {
				t.Fatal("rejected turn budget retained control identity", task)
			}
		})
	}
}

func TestInspectPlanExplainsUnsupportedRoleWithoutBorrowingSupport(t *testing.T) {
	request := nativePlanFixture()
	replacePlanSource(&request, request.Config, func(s string) string {
		return s + "  unsupported:\n    provider: codex-app-server\n    model: isolated-model\n    tools: [Read]\n    authentication: {mode: native}\n"
	})
	report := inspectTestPlan(t, request)
	if !report.Admitted || len(report.Roles) != 3 || len(report.Occurrences) != 1 || report.Occurrences[0].Role != "reader" {
		t.Fatal("unsupported candidate changed the independent selected role", report)
	}
	for _, role := range report.Roles {
		if role.Role == "unsupported" {
			if role.Structural != "unsupported" || role.Reason != "uncertified_codex_tool_subset" || role.Selected || role.Prerequisites != "unverified" {
				t.Fatal("unsupported role lost its fixed control-specific reason", role)
			}
		} else if role.Structural != "supported" || role.Reason != "" {
			t.Fatal("unsupported role contaminated a supported candidate", role)
		}
	}
}

func assertPlanRuntimeUnverified(t *testing.T, report PlanAdmissionReport) {
	t.Helper()
	if !report.Admitted || report.Identity == "" || len(report.Occurrences) != 1 || report.Occurrences[0].Status != "admitted" {
		t.Fatal("runtime availability erased supported structural evidence", report)
	}
	if report.ExecutionAuthority != "none" || report.LocalRuntime != "not_checked" || report.LiveConformance != "not_checked" {
		t.Fatal("structural evidence claimed execution or runtime verification", report)
	}
	for _, role := range report.Roles {
		if role.Prerequisites != "unverified" {
			t.Fatal("captured metadata verified runtime prerequisites", role)
		}
	}
}
