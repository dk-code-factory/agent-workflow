package clirunner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func selectedSkillPlanFixture() PlanAdmissionRequest {
	request := nativePlanFixture()
	request.InputsClassification = "nonsecret"
	request.Inputs = map[string]any{"selected": map[string]any{"directory": "/captured/review"}, "subject": "the captured proposal"}
	request.Skills = []workflows.NativePlanSkill{{Input: "selected", Prefix: "captures/review"}}
	replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, "tools: [Read, Bash]", "tools: [Read]", 1) })
	replacePlanSource(&request, "workflows/reviewer.yaml", func(s string) string { return strings.Replace(s, "tool-policy: read-only\n", "", 1) })
	replacePlanSource(&request, request.Workflow, func(string) string {
		return "on: {workflow_call: {inputs: {selected: {type: skill, required: true}, subject: {type: string}}}}\njobs: {review: {steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Review, skill: {input: selected, arguments: 'Review ${{ inputs.subject }}', resources: [note.txt], evidence: {invocation: required}}}}]}}\n"
	})
	for name, data := range map[string]string{
		"captures/review/SKILL.md":       "---\nname: review\ndescription: Review captured proposals\n---\nRead note.txt.\n",
		"captures/review/note.txt":       "A classified review resource.\n",
		"captures/review/unselected.txt": "Retain complete source identity.\n",
	} {
		request.Sources = append(request.Sources, PlanSource{Classification: "nonsecret", Input: workflows.AssetInput{Path: name, Mode: 0644, Data: []byte(data)}})
	}
	return request
}

func TestInspectPlanSelectedSkillBindsSharedControls(t *testing.T) {
	request := selectedSkillPlanFixture()
	before, _ := json.Marshal(request)
	report := inspectTestPlan(t, request)
	if !report.Admitted || report.Identity == "" || len(report.Occurrences) != 1 {
		t.Fatal("selected skill was not admitted", report)
	}
	occurrence := report.Occurrences[0]
	skill := occurrence.SelectedSkill
	if occurrence.Skill != "selected" || skill == nil || skill.Identity == "" || skill.Binding.SourceDigest == "" || skill.Profile != claudeSkillProfile || occurrence.Model != "reader-model" || occurrence.Workspace != request.Workspace {
		t.Fatal("selected skill lost exact role/default-model/workspace controls", occurrence)
	}
	role := Agent{Provider: "claude-sdk", Tools: []string{"Read"}}
	binding, err := report.SkillBindings.Binding(skill.BindingRef)
	if err != nil {
		t.Fatal(err)
	}
	plan := &workflows.SkillInvocation{Version: 1, Binding: *binding, Model: occurrence.Model, Arguments: "Review the captured proposal", Resources: []string{"note.txt"}, Workspace: request.Workspace}
	shared, err := admitSkillTaskControls(role, plan)
	if err != nil || skill.Identity != planDigest(shared) || skill.ArgumentsDigest != planDigest(plan.Arguments) {
		t.Fatal("inspection disagreed with execution's shared skill rule", skill, shared, err)
	}
	paths := []string{}
	for _, entry := range binding.Assets.Entries {
		paths = append(paths, entry.Path)
	}
	if !reflect.DeepEqual(paths, []string{".claude-plugin/plugin.json", "skills/review/SKILL.md", "skills/review/note.txt"}) {
		t.Fatal("projection did not bind exact entry, resource and synthetic manifest", paths)
	}
	encoded, _ := json.Marshal(report)
	if strings.Contains(string(encoded), "the captured proposal") || strings.Contains(string(encoded), "Read note.txt") {
		t.Fatal("free text was echoed instead of bound", string(encoded))
	}
	after, _ := json.Marshal(request)
	if string(before) != string(after) {
		t.Fatal("inspection mutated captured inputs")
	}
	replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, "agent-runtime: reader", "agent-runtime: writer", 1) })
	other := inspectTestPlan(t, request)
	if other.Admitted || other.Identity != "" || other.Occurrences[0].Reason != "unsupported_skill_controls" {
		t.Fatal("same-provider writer borrowed reader's selected-skill profile", other)
	}
}

func TestInspectPlanSelectedSkillDoesNotBindDefaultSibling(t *testing.T) {
	request := selectedSkillPlanFixture()
	replacePlanSource(&request, request.Workflow, func(s string) string {
		return strings.Replace(s, "steps: [", "steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Independent}}, ", 1)
	})
	report := inspectTestPlan(t, request)
	if !report.Admitted || len(report.Occurrences) != 2 || report.Occurrences[0].Skill != "none" || report.Occurrences[0].SelectedSkill != nil || report.Occurrences[1].Skill != "selected" {
		t.Fatal("selected binding leaked into default sibling", report)
	}
}

// Library callers can supply arbitrary Go values. Reject a custom encoder
// before it can execute application code, even when classified as nonsecret.
type planMarshalerTrap struct{ called *bool }

func (trap planMarshalerTrap) MarshalJSON() ([]byte, error) {
	*trap.called = true
	return []byte(`"trap"`), nil
}

func TestInspectPlanSelectedSkillRefusesExecutableOrUnboundedInputs(t *testing.T) {
	for _, variant := range []string{"marshaler", "depth", "size", "direct-classification"} {
		t.Run(variant, func(t *testing.T) {
			request := selectedSkillPlanFixture()
			called := false
			switch variant {
			case "marshaler":
				request.Inputs["subject"] = planMarshalerTrap{called: &called}
			case "depth":
				var nested any = "value"
				for i := 0; i < 70; i++ {
					nested = []any{nested}
				}
				request.Inputs["subject"] = nested
			case "size":
				request.Inputs["subject"] = strings.Repeat("x", (1<<20)+1)
			case "direct-classification":
				plan, err := workflows.InspectNativePlan(t.Context(), request.Sources, request.Workflow, workflows.NativePlanSelection{Inputs: request.Inputs, Skills: request.Skills, Workspace: request.Workspace})
				if err == nil || plan != nil {
					t.Fatal("public workflow helper bypassed input classification", plan, err)
				}
				return
			}
			report := inspectTestPlan(t, request)
			if called || report.Admitted || report.Identity != "" || len(report.Sources) != 0 || report.ConfigDigest != "" {
				t.Fatal("unsafe Go value reached encoding or public identity", variant, called, report)
			}
		})
	}
}

func TestInspectPlanSelectedSkillInvalidatesCaptureAndSelection(t *testing.T) {
	baseline := inspectTestPlan(t, selectedSkillPlanFixture())
	for _, variant := range []string{"entry", "resource", "unselected", "mode", "input", "arguments", "definition", "workspace"} {
		t.Run(variant, func(t *testing.T) {
			request := selectedSkillPlanFixture()
			switch variant {
			case "entry", "resource", "unselected":
				name := map[string]string{"entry": "SKILL.md", "resource": "note.txt", "unselected": "unselected.txt"}[variant]
				replacePlanSource(&request, "captures/review/"+name, func(s string) string { return s + "\nChanged classified bytes.\n" })
			case "mode":
				for i := range request.Sources {
					if request.Sources[i].Input.Path == "captures/review/note.txt" {
						request.Sources[i].Input.Mode = 0600
					}
				}
			case "input":
				request.Inputs["subject"] = "another proposal"
			case "arguments":
				replacePlanSource(&request, request.Workflow, func(s string) string { return strings.Replace(s, "Review ${{", "Inspect ${{", 1) })
			case "definition":
				replacePlanSource(&request, "workflows/reviewer.yaml", func(s string) string { return s + "model: explicit-skill-model\n" })
			case "workspace":
				request.Workspace = "/another-workspace"
			}
			changed := inspectTestPlan(t, request)
			if !changed.Admitted || changed.Identity == baseline.Identity || changed.Occurrences[0].RoleIdentity == baseline.Occurrences[0].RoleIdentity && variant != "workspace" {
				t.Fatal("changed capture/selection retained a stale binding", variant, changed)
			}
		})
	}
}

func TestInspectPlanSelectedSkillConcreteDenials(t *testing.T) {
	variants := []string{"unclassified-input", "secret-input", "credential-input", "unknown-input", "missing-required-input", "missing-capture", "duplicate-capture", "invalid-prefix", "missing-entry", "bad-metadata", "second-skill", "missing-resource", "traversal", "dynamic-resource", "credential-resource", "credential-source-path", "secret-resource", "unclassified-resource", "package", "relative-directory", "read-only", "repair", "effort", "bash", "mcp", "bad-child", "unknown-argument", "state-argument", "bad-selection", "missing-sdk", "dynamic-model", "empty-model"}
	for _, variant := range variants {
		t.Run(variant, func(t *testing.T) {
			request := selectedSkillPlanFixture()
			editWorkflow := func(old, value string) {
				replacePlanSource(&request, request.Workflow, func(s string) string { return strings.Replace(s, old, value, 1) })
			}
			switch variant {
			case "unclassified-input":
				request.InputsClassification = ""
			case "secret-input":
				request.InputsClassification = "secret"
			case "credential-input":
				request.Inputs["subject"] = "sk-ant-api03-" + strings.Repeat("a", 80)
			case "unknown-input":
				request.Inputs["unknown"] = "value"
			case "missing-required-input":
				delete(request.Inputs, "selected")
			case "missing-capture":
				request.Skills = nil
			case "duplicate-capture":
				request.Skills = append(request.Skills, request.Skills[0])
			case "invalid-prefix":
				request.Skills[0].Prefix = "../captures/review"
			case "missing-entry":
				for i := range request.Sources {
					if request.Sources[i].Input.Path == "captures/review/SKILL.md" {
						request.Sources[i].Input.Path = "captures/review/README.md"
					}
				}
			case "bad-metadata":
				replacePlanSource(&request, "captures/review/SKILL.md", func(s string) string { return strings.Replace(s, "description:", "tools: [Bash]\ndescription:", 1) })
			case "second-skill":
				request.Sources = append(request.Sources, PlanSource{Classification: "nonsecret", Input: workflows.AssetInput{Path: "captures/review/nested/SKILL.md", Mode: 0644, Data: []byte("another entry")}})
			case "missing-resource":
				editWorkflow("resources: [note.txt]", "resources: [missing.txt]")
			case "traversal":
				editWorkflow("resources: [note.txt]", "resources: [../note.txt]")
			case "dynamic-resource":
				editWorkflow("resources: [note.txt]", "resources: ['${{ inputs.subject }}']")
			case "credential-resource":
				replacePlanSource(&request, "captures/review/note.txt", func(string) string { return "sk-ant-api03-" + strings.Repeat("a", 80) })
			case "credential-source-path":
				for i := range request.Sources {
					if request.Sources[i].Input.Path == "captures/review/unselected.txt" {
						request.Sources[i].Input.Path = "captures/review/sk-ant-api03-" + strings.Repeat("a", 80)
					}
				}
			case "secret-resource", "unclassified-resource":
				for i := range request.Sources {
					if request.Sources[i].Input.Path == "captures/review/note.txt" {
						request.Sources[i].Classification = strings.TrimSuffix(variant, "-resource")
					}
				}
			case "package":
				request.Inputs["selected"] = map[string]any{"package": map[string]any{"root": "/package", "digest": strings.Repeat("c", 64), "skill": "review"}}
			case "relative-directory":
				request.Inputs["selected"] = map[string]any{"directory": "relative"}
			case "read-only":
				replacePlanSource(&request, "workflows/reviewer.yaml", func(s string) string { return s + "tool-policy: read-only\n" })
			case "repair":
				editWorkflow("prompt: Review,", "prompt: Review, output: {format: json, repair-attempts: 1},")
			case "effort":
				replacePlanSource(&request, "workflows/reviewer.yaml", func(s string) string { return s + "reasoning-effort: high\n" })
			case "bash":
				replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, "tools: [Read]", "tools: [Read, Bash]", 1) })
			case "mcp":
				replacePlanSource(&request, request.Config, func(s string) string {
					return strings.Replace(s, "tools: [Read]", "tools: [Read]\n    mcp-grants: [{server: unsafe, tool: write}]", 1)
				})
			case "bad-child":
				editWorkflow("evidence: {invocation: required}", "children: [{name: bad}], evidence: {invocation: required, children: [bad]}")
			case "unknown-argument":
				editWorkflow("inputs.subject", "inputs.unknown")
			case "state-argument":
				editWorkflow("inputs.subject", "steps.previous.outputs.result")
			case "bad-selection":
				editWorkflow("invocation: required", "invocation: optional")
			case "missing-sdk":
				replacePlanSource(&request, "bridge/node_modules/@anthropic-ai/claude-agent-sdk/package.json", func(string) string { return "{}" })
			case "dynamic-model":
				editWorkflow("prompt: Review,", "prompt: Review, model: '${{ steps.previous.outputs.model }}',")
			case "empty-model":
				editWorkflow("prompt: Review,", "prompt: Review, model: '',")
			}
			report := inspectTestPlan(t, request)
			if variant == "missing-sdk" {
				assertPlanRuntimeUnverified(t, report)
				if report.Identity == inspectTestPlan(t, selectedSkillPlanFixture()).Identity {
					t.Fatal("changed captured SDK bytes retained selected-skill plan identity", report)
				}
				return
			}
			if report.Admitted || report.Identity != "" || len(report.Diagnostics)+len(report.Occurrences) == 0 {
				t.Fatal("unsupported selected skill obtained a whole-plan binding", variant, report)
			}
			if strings.Contains(variant, "credential") || strings.Contains(variant, "classified") || variant == "secret-input" || variant == "secret-resource" {
				encoded, _ := json.Marshal(report)
				if report.ConfigDigest != "" || len(report.Sources) != 0 || strings.Contains(string(encoded), "sk-ant-api03-") {
					t.Fatal("secret/unclassified inputs reached public hashes", string(encoded))
				}
			}
		})
	}
}

func TestInspectPlanSelectedSkillChildAndEngineBoundaries(t *testing.T) {
	request := selectedSkillPlanFixture()
	replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, "model: reader-model", "model: claude-sonnet-4-6", 1) })
	replacePlanSource(&request, request.Workflow, func(s string) string {
		return strings.Replace(s, "evidence: {invocation: required}", "children: [{name: reader, prompt: 'Read ${{ inputs.subject }}', description: Review notes, tools: [Read], resources: [note.txt], model: inherit, max-turns: 2, max-calls: 1, background: false}], evidence: {invocation: required, children: [reader]}", 1)
	})
	report := inspectTestPlan(t, request)
	if !report.Admitted || report.Occurrences[0].SelectedSkill.Profile != claudeSkillChildProfile || report.Occurrences[0].SelectedSkill.ResolvedEffort != "high" || !report.Occurrences[0].SelectedSkill.ContinuationRequiresEvidence || !reflect.DeepEqual(report.Occurrences[0].SelectedSkill.EffectiveTools, []string{"Read"}) {
		t.Fatal("shared child profile not reflected", report)
	}
	for _, dirty := range []string{"true", "unknown"} {
		build := testPlanBuild()
		build["dirty"] = dirty
		unknown := inspectPlan(t.Context(), request, build)
		if unknown.Admitted || unknown.Identity != "" || unknown.Occurrences[0].RoleIdentity != "" || unknown.Occurrences[0].SelectedSkill.Identity != "" {
			t.Fatal("unknown engine retained successful bindings", unknown)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if canceled := inspectPlan(ctx, request, testPlanBuild()); canceled.Admitted || canceled.Identity != "" {
		t.Fatal("canceled selected skill admitted", canceled)
	}
}

func TestInspectPlanSelectedSkillHasNoAmbientSourceOrCommandEffects(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "started")
	command := filepath.Join(root, "agent-command")
	if err := os.WriteFile(command, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	request := selectedSkillPlanFixture()
	request.Inputs["selected"] = map[string]any{"directory": filepath.Join(root, "absent-skill-directory")}
	replacePlanSource(&request, request.Config, func(s string) string {
		return strings.Replace(s, "provider: claude-sdk", "provider: claude-sdk\n    command: "+command, 1)
	})
	for _, failure := range []bool{false, true} {
		if failure {
			request.Skills = nil
		}
		report := inspectTestPlan(t, request)
		if report.Admitted == failure {
			t.Fatal("captured skill consulted absent ambient directory", report)
		}
		if _, err := os.Lstat(marker); !os.IsNotExist(err) {
			t.Fatal("inspection executed configured command", err)
		}
		if _, err := os.Lstat(filepath.Join(root, ".agent-workflow")); !os.IsNotExist(err) {
			t.Fatal("inspection created state", err)
		}
	}
}

func TestInspectPlanSelectedSkillRetainsTurnAndLifecycleGuards(t *testing.T) {
	for _, control := range []string{"exceeds", "equal", "default", "implicit-handler", "explicit-handler"} {
		t.Run(control, func(t *testing.T) {
			request := selectedSkillPlanFixture()
			replacePlanSource(&request, request.Config, func(s string) string {
				return strings.Replace(s, "    model: reader-model", "    limits: {max-turns: 1}\n    model: reader-model", 1)
			})
			replacePlanSource(&request, request.Workflow, func(s string) string {
				switch control {
				case "exceeds":
					return strings.Replace(s, "prompt: Review", "prompt: Review, turns: 2", 1)
				case "equal":
					return strings.Replace(s, "prompt: Review", "prompt: Review, turns: 1", 1)
				case "implicit-handler", "explicit-handler":
					input := ""
					if control == "explicit-handler" {
						input = "input: {literal: true}, "
					}
					return "on: {workflow_call: {inputs: {selected: {type: skill, required: true}, subject: {type: string}}}}\njobs: {review: {steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Parent}, onError: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Review, " + input + "skill: {input: selected, arguments: Review, resources: [note.txt], evidence: {invocation: required}}}}]}]}}\n"
				}
				return s
			})
			report := inspectTestPlan(t, request)
			wantOccurrences := 1
			if strings.HasSuffix(control, "handler") {
				wantOccurrences = 2
			}
			admitted := control != "exceeds" && control != "implicit-handler"
			if len(report.Occurrences) != wantOccurrences || report.Admitted != admitted || (report.Identity != "") != admitted {
				t.Fatal("selected skill bypassed combined controls", control, report)
			}
			if !admitted {
				task := report.Occurrences[len(report.Occurrences)-1]
				reason := "unsupported_turn_controls"
				if control == "implicit-handler" {
					reason = "unresolved_lifecycle_controls"
				}
				if task.Reason != reason || task.DefinitionDigest != "" || task.OutputDigest != "" || task.SelectedSkill != nil {
					t.Fatal("rejected selected skill retained admission evidence", task)
				}
			}
		})
	}
}

func TestInspectPlanSelectedSkillKeepsEffectiveEngineScope(t *testing.T) {
	for _, control := range []string{"default-turns", "high-role-33", "scoped-default", "scoped-explicit-child", "scoped-sibling"} {
		t.Run(control, func(t *testing.T) {
			request := selectedSkillPlanFixture()
			if control == "high-role-33" {
				replacePlanSource(&request, request.Config, func(s string) string {
					return strings.Replace(s, "    model: reader-model", "    limits: {max-turns: 100}\n    model: reader-model", 1)
				})
				replacePlanSource(&request, request.Workflow, func(s string) string { return strings.Replace(s, "prompt: Review", "prompt: Review, turns: 33", 1) })
			}
			if strings.HasPrefix(control, "scoped-") {
				replacePlanSource(&request, request.Config, func(s string) string {
					return strings.Replace(s, "    model: reader-model", "    workspace: safe\n    model: reader-model", 1)
				})
				if control != "scoped-default" {
					workspace := "safe/child"
					if control == "scoped-sibling" {
						workspace = "other"
					}
					replacePlanSource(&request, request.Workflow, func(s string) string {
						return strings.Replace(s, "prompt: Review", "prompt: Review, workspace: "+workspace, 1)
					})
				}
			}
			report := inspectTestPlan(t, request)
			admitted := control == "default-turns" || control == "scoped-explicit-child"
			if len(report.Occurrences) != 1 || report.Admitted != admitted || (report.Identity != "") != admitted {
				t.Fatal("selected skill lost combined engine turn/scope admission", control, report)
			}
			task := report.Occurrences[0]
			if admitted {
				if task.SelectedSkill == nil || task.Turns != workflows.DefaultWorkerLimits().MaxTurns || task.TurnCeiling != workflows.DefaultWorkerLimits().MaxTurns || task.SelectedSkill.Identity == "" {
					t.Fatal("selected skill did not bind effective controls", task)
				}
			} else {
				reason := "unsupported_workspace_controls"
				if control == "high-role-33" {
					reason = "unsupported_turn_controls"
				}
				if task.Reason != reason || task.SelectedSkill != nil || task.DefinitionDigest != "" || task.OutputDigest != "" {
					t.Fatal("rejected selected skill retained identity", task)
				}
			}
		})
	}
}
