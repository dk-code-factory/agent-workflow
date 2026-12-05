package clirunner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func admissionBridgeMetadata(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	metadata := filepath.Join(root, "node_modules/@anthropic-ai/claude-agent-sdk/package.json")
	if err := os.MkdirAll(filepath.Dir(metadata), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metadata, []byte(`{"version":"0.3.332"}`), 0644); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(root, "bridge.mjs")
}

func admissionJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func sameAdmissionError(t *testing.T, structural, execution error) {
	t.Helper()
	if structural == nil && execution == nil {
		return
	}
	if structural == nil || execution == nil || structural.Error() != execution.Error() {
		t.Fatalf("structural/execution disagreement: %v / %v", structural, execution)
	}
}

func TestNativeTaskControlsAgreeWithExecutionAndIsolateRoles(t *testing.T) {
	bridge := admissionBridgeMetadata(t)
	cfg := Config{Agents: map[string]Agent{
		"reader": {Provider: "claude-sdk", Bridge: bridge, Model: "reader-model", Tools: []string{"Read", "Bash", "Grep", "Read"}},
		"empty":  {Provider: "claude-sdk", Bridge: bridge, Model: "empty-model", Tools: []string{"Write"}},
	}}
	for _, id := range []string{"reader", "empty"} {
		for _, variant := range []string{"default", "override", "read-only", "effort", "unknown-policy", "retained-grant"} {
			t.Run(id+"/"+variant, func(t *testing.T) {
				definition := &workflows.AgentDefinition{Name: "task"}
				switch variant {
				case "override":
					definition.Model = "definition-model"
				case "read-only":
					definition.ToolPolicy = "read-only"
				case "effort":
					definition.ReasoningEffort = "high"
				case "unknown-policy":
					definition.ToolPolicy = "unknown"
				case "retained-grant":
					definition.ToolPolicy = "read-only"
					definition.NativePolicy = &workflows.NativeTaskPolicy{Mode: "read-only", Profile: "changed"}
				}
				before := admissionJSON(t, []any{cfg, definition})
				role, err := nativeTaskRole(cfg, id)
				if err != nil {
					t.Fatal(err)
				}
				structural, structuralErr := admitNativeTaskControls(role, definition)
				selected := cfg
				selected.AgentRuntime = id
				execution, executionErr := (&Runner{Config: selected}).AdmitNativeTask(definition)
				sameAdmissionError(t, structuralErr, executionErr)
				if !reflect.DeepEqual(structural, execution) {
					t.Fatal("different admitted definition", structural, execution)
				}
				rejected := variant == "effort" || variant == "unknown-policy" || variant == "retained-grant"
				if (structuralErr != nil) != rejected {
					t.Fatal("unexpected structural admission", structural, structuralErr)
				}
				if !rejected {
					wantModel := role.Model
					if variant == "override" {
						wantModel = "definition-model"
					}
					if structural.Model != wantModel {
						t.Fatal("model changed across roles", structural.Model, wantModel)
					}
					if variant == "read-only" {
						want := []string{}
						if id == "reader" {
							want = []string{"Grep", "Read"}
						}
						if !reflect.DeepEqual(structural.NativePolicy.NativeTools, want) {
							t.Fatal("role grant changed", structural.NativePolicy)
						}
					} else if structural.NativePolicy != nil {
						t.Fatal("default plan acquired a policy", structural.NativePolicy)
					}
				}
				if after := admissionJSON(t, []any{cfg, definition}); before != after {
					t.Fatal("admission mutated its source controls")
				}
			})
		}
	}
	for _, id := range []string{"missing", "compatibility", "codex-subset"} {
		cfg.Agents["compatibility"] = Agent{Provider: "codex-cli"}
		cfg.Agents["codex-subset"] = Agent{Provider: "codex-app-server", Tools: []string{}}
		_, structuralErr := nativeTaskRole(cfg, id)
		cfg.AgentRuntime = id
		_, executionErr := (&Runner{Config: cfg}).AdmitNativeTask(&workflows.AgentDefinition{})
		sameAdmissionError(t, structuralErr, executionErr)
		if structuralErr == nil {
			t.Fatal("unsupported role admitted", id)
		}
	}
}

func TestNativeTaskControlsKeepRuntimePrerequisiteOrdering(t *testing.T) {
	role := Agent{Provider: "claude-sdk", Bridge: filepath.Join(t.TempDir(), "missing", "bridge.mjs"), Model: "model", Tools: []string{"Read"}}
	runner := &Runner{Config: Config{AgentRuntime: "native", Agents: map[string]Agent{"native": role}}}
	definition := &workflows.AgentDefinition{ToolPolicy: "read-only"}
	if got, err := admitNativeTaskControls(role, definition); err != nil || got.NativePolicy.Profile != claudeNativeReadOnlyProfile {
		t.Fatal("pure controls consulted unavailable SDK files", got, err)
	}
	for _, variant := range []string{"prerequisite", "retained", "effort", "declaration", "default"} {
		t.Run(variant, func(t *testing.T) {
			copy := *definition
			want := "bridge dependencies unavailable"
			switch variant {
			case "retained":
				copy.NativePolicy = &workflows.NativeTaskPolicy{Profile: "changed"}
			case "effort":
				copy.ReasoningEffort = "high"
				want = "requires the pinned local Sonnet 4.6 high profile"
			case "declaration":
				copy.ToolPolicy = "unknown"
				want = "requires the pinned local Claude SDK runtime"
			case "default":
				copy.ToolPolicy = ""
				want = ""
			}
			_, err := runner.AdmitNativeTask(&copy)
			if want == "" {
				if err != nil {
					t.Fatal("default plan gained an SDK prerequisite", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatal("prerequisite/error ordering changed", err, want)
			}
		})
	}
}

func TestSkillTaskControlsAgreeWithExecution(t *testing.T) {
	bridge := admissionBridgeMetadata(t)
	for _, provider := range []string{"claude-sdk", "codex-app-server"} {
		for _, variant := range []string{"default", "container", "missing-model", "effort", "retained-profile", "tools", "child"} {
			t.Run(provider+"/"+variant, func(t *testing.T) {
				role := Agent{Provider: provider, Bridge: bridge}
				plan := &workflows.SkillInvocation{Version: workflows.SkillAdmissionVersion, Binding: workflows.SkillBinding{Version: workflows.SkillAdmissionVersion, Assets: &workflows.AssetBundle{}}, Model: "claude-sonnet-4-6"}
				switch variant {
				case "container":
					role.Execution.Mode = "container"
				case "missing-model":
					plan.Model = ""
				case "effort":
					plan.Effort = "high"
				case "retained-profile":
					plan.Profile = "changed"
				case "tools":
					if provider == "claude-sdk" {
						role.Tools = []string{"Bash"}
					} else {
						role.Sandbox = "workspace-write"
					}
				case "child":
					if provider == "claude-sdk" {
						role.Tools = []string{"Read"}
					}
					plan.Children = []workflows.SkillChild{{Name: "review", Type: "aw-child-review", Prompt: "Review captured resource.", Description: "Review", Tools: []string{"Read"}, Resources: []string{"reference.txt"}, Model: plan.Model, MaxTurns: 2, MaxCalls: 1}}
				}
				before := admissionJSON(t, []any{role, plan})
				structural, structuralErr := admitSkillTaskControls(role, plan)
				execution, executionErr := (&Runner{Config: Config{AgentRuntime: "native", Agents: map[string]Agent{"native": role}}}).AdmitSkillTask(plan)
				sameAdmissionError(t, structuralErr, executionErr)
				if !reflect.DeepEqual(structural, execution) {
					t.Fatal("different skill profile", structural, execution)
				}
				admitted := variant == "default" || variant == "child" && provider == "claude-sdk"
				if (structuralErr == nil) != admitted {
					t.Fatal("unexpected skill admission", structural, structuralErr)
				}
				if admitted {
					want := claudeSkillProfile
					if provider == "codex-app-server" {
						want = codexSkillProfile
					} else if variant == "child" {
						want = claudeSkillChildProfile
					}
					if structural.Profile != want || structural.Model != plan.Model {
						t.Fatal("lost selected profile/model", structural)
					}
				}
				if after := admissionJSON(t, []any{role, plan}); before != after {
					t.Fatal("skill admission mutated source controls")
				}
			})
		}
	}
}

func TestSkillTaskControlsKeepRuntimePrerequisiteOrdering(t *testing.T) {
	role := Agent{Provider: "claude-sdk", Bridge: filepath.Join(t.TempDir(), "missing", "bridge.mjs")}
	runner := &Runner{Config: Config{AgentRuntime: "native", Agents: map[string]Agent{"native": role}}}
	plan := &workflows.SkillInvocation{Version: workflows.SkillAdmissionVersion, Binding: workflows.SkillBinding{Version: workflows.SkillAdmissionVersion, Assets: &workflows.AssetBundle{}}, Model: "model"}
	if got, err := admitSkillTaskControls(role, plan); err != nil || got.Profile != claudeSkillProfile {
		t.Fatal("pure skill controls consulted unavailable SDK files", got, err)
	}
	for _, variant := range []string{"prerequisite", "retained-profile", "invalid", "container", "missing-model", "effort"} {
		t.Run(variant, func(t *testing.T) {
			copy := *plan
			selected := role
			want := "bridge dependencies unavailable"
			switch variant {
			case "retained-profile":
				copy.Profile = "changed"
			case "invalid":
				copy.Version = 0
				want = "invalid admitted skill contract"
			case "container":
				selected.Execution.Mode = "container"
				want = "container projection is not certified"
			case "missing-model":
				copy.Model = ""
				want = "require a pinned model"
			case "effort":
				copy.Effort = "high"
				want = "reasoning-effort honoring is not certified"
			}
			runner.Config.Agents["native"] = selected
			_, err := runner.AdmitSkillTask(&copy)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatal("skill prerequisite/error ordering changed", err, want)
			}
		})
	}
}

func TestNativeOutputControlsAgreeWithExecution(t *testing.T) {
	for _, provider := range []string{"claude-sdk", "codex-app-server"} {
		for _, variant := range []string{"none", "schema", "repair", "unsupported-schema"} {
			t.Run(provider+"/"+variant, func(t *testing.T) {
				role := Agent{Provider: provider}
				var contract *workflows.AgentOutputContract
				if variant != "none" {
					contract = &workflows.AgentOutputContract{Schema: map[string]any{"type": "object"}}
				}
				if variant == "repair" {
					contract.RepairAttempts = 1
				}
				if variant == "unsupported-schema" {
					contract.Schema["properties"] = map[string]any{"__proto__": map[string]any{"type": "string"}}
				}
				err := admitNativeOutputControls("native", role, contract)
				runner := &Runner{Config: Config{AgentRuntime: "native", Agents: map[string]Agent{"native": role}}}
				sameAdmissionError(t, err, runner.AdmitNativeOutput(contract))
				rejected := provider == "claude-sdk" && variant == "unsupported-schema" || provider == "codex-app-server" && variant == "repair"
				if (err != nil) != rejected {
					t.Fatal("output control acceptance changed", err)
				}
			})
		}
	}
}
