package clirunner

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func addPlanSource(request *PlanAdmissionRequest, name, data string) {
	request.Sources = append(request.Sources, PlanSource{Classification: "nonsecret", Input: workflows.AssetInput{Path: name, Mode: 0644, Data: []byte(data)}})
}

func reusableCatalogPlanFixture() PlanAdmissionRequest {
	request := selectedSkillPlanFixture()
	request.Inputs["alternate"] = map[string]any{"directory": "/captured/alternate"}
	request.Skills = append(request.Skills, workflows.NativePlanSkill{Input: "alternate", Prefix: "captures/alternate"})
	addPlanSource(&request, "captures/alternate/SKILL.md", "---\nname: alternate\ndescription: A second captured skill\n---\nRead note.txt.\n")
	addPlanSource(&request, "captures/alternate/note.txt", "An independent selected resource.\n")
	replacePlanSource(&request, request.Workflow, func(string) string {
		return `on: {workflow_call: {inputs: {selected: {type: skill}, alternate: {type: skill}, subject: {type: string}}}}
jobs:
  first:
    uses: workflows/wrapper.yml
    with: {forwarded: '${{ inputs.selected }}', role: review, task: '${{ inputs.subject }}'}
  second:
    uses: ./workflows/wrapper.yml
    with: {forwarded: '${{ inputs.alternate }}', role: alternate, task: Another proposal}
`
	})
	addPlanSource(&request, "workflows/wrapper.yml", `on: {workflow_call: {inputs: {forwarded: {type: skill}, role: {type: string}, task: {type: string}}}}
jobs:
  dispatch:
    uses: workflows/sub/child.yml
    with: {chosen: '${{ inputs.forwarded }}', choice: '${{ inputs.role }}', subject: '${{ inputs.task }}'}
`)
	addPlanSource(&request, "workflows/sub/child.yml", `on: {workflow_call: {inputs: {chosen: {type: skill, required: true}, choice: {type: string, default: review}, subject: {type: string}}}}
jobs:
  work:
    steps:
      - id: selected
        uses: agent/run
        with:
          agent: {select: '${{ inputs.choice }}', definitions: {review: reviewer.yaml, alternate: alternate.yaml}}
          prompt: Work
          skill: {input: chosen, arguments: 'Review ${{ inputs.subject }}', resources: [note.txt], evidence: {invocation: required}}
      - id: sibling
        uses: agent/run
        with: {agent: reviewer.yaml, prompt: Independent}
`)
	addPlanSource(&request, "workflows/sub/reviewer.yaml", "name: reviewer\ndescription: Review\ninstructions: Review supplied material\nmodel: review-model\n")
	addPlanSource(&request, "workflows/sub/alternate.yaml", "name: alternate\ndescription: Alternate review\ninstructions: Inspect supplied material\nmodel: alternate-model\n")
	return request
}

func TestInspectPlanReusableCatalogBindsExactOccurrences(t *testing.T) {
	request := reusableCatalogPlanFixture()
	before, _ := json.Marshal(request)
	report := inspectTestPlan(t, request)
	if !report.Admitted || report.Identity == "" || len(report.Occurrences) != 4 {
		t.Fatal("captured reusable occurrences not bound", report)
	}
	for i, alias := range []string{"review", "alternate"} {
		occurrence, sibling := report.Occurrences[2*i], report.Occurrences[2*i+1]
		job := []string{"first", "second"}[i]
		prefix := request.Workflow + "/jobs/" + job + "/calls/workflows/wrapper.yml/jobs/dispatch/calls/workflows/sub/child.yml/jobs/work/steps/"
		if occurrence.Coordinate != prefix+"1" || sibling.Coordinate != prefix+"2" || occurrence.CatalogSelection != alias || occurrence.Model != alias+"-model" || occurrence.SelectedSkill == nil || occurrence.SelectedSkill.Profile != claudeSkillProfile || occurrence.Role != "reader" {
			t.Fatal("call ancestry/selected definition lost", occurrence)
		}
		if sibling.Skill != "none" || sibling.SelectedSkill != nil || sibling.CatalogSelection != "" {
			t.Fatal("called sibling borrowed selected occurrence", sibling)
		}
	}
	if report.Occurrences[0].SelectedSkill.Binding.Name != "review" || report.Occurrences[2].SelectedSkill.Binding.Name != "alternate" || report.Occurrences[0].SelectedSkill.Identity == report.Occurrences[2].SelectedSkill.Identity {
		t.Fatal("calls borrowed each other's captured skill", report.Occurrences)
	}
	if report.SkillBindings == nil || len(report.SkillBindings.Bindings) != 2 {
		t.Fatal("called projections lost their complete binding table", report)
	}
	for _, index := range []int{0, 2} {
		skill := report.Occurrences[index].SelectedSkill
		binding, err := report.SkillBindings.Binding(skill.BindingRef)
		if err != nil || binding.Name != skill.Binding.Name || len(binding.Assets.Entries) != 3 || len(skill.Binding.Assets.Entries) != 0 {
			t.Fatal("callee compact reference lost full execution controls", index, binding, err)
		}
	}
	aliasedRequest := reusableCatalogPlanFixture()
	aliasedRequest.Inputs["alternate"] = aliasedRequest.Inputs["selected"]
	aliasedRequest.Skills[1].Prefix = aliasedRequest.Skills[0].Prefix
	aliased := inspectTestPlan(t, aliasedRequest)
	if !aliased.Admitted || len(aliased.Occurrences) != 4 || aliased.SkillBindings == nil || len(aliased.SkillBindings.Bindings) != 1 || len(aliased.SkillBindings.Assets) != 3 || aliased.Occurrences[0].SelectedSkill.BindingRef != aliased.Occurrences[2].SelectedSkill.BindingRef {
		t.Fatal("callee aliases rematerialized or lost the shared captured projection", aliased)
	}
	after, _ := json.Marshal(request)
	if string(before) != string(after) {
		t.Fatal("call construction mutated captured inputs")
	}
	for left, right := 0, len(request.Sources)-1; left < right; left, right = left+1, right-1 {
		request.Sources[left], request.Sources[right] = request.Sources[right], request.Sources[left]
	}
	if reordered := inspectTestPlan(t, request); reordered.Identity != report.Identity {
		t.Fatal("source order changed occurrence binding", reordered)
	}
}

func TestInspectPlanCatalogValidatesEveryMemberAndSelection(t *testing.T) {
	for _, variant := range []string{"literal", "input", "nonstring-choice", "missing-member", "malformed-member", "unsupported-member", "unknown-choice", "state-choice", "missing-choice-input", "absolute-member", "unselected-repair-policy"} {
		t.Run(variant, func(t *testing.T) {
			request := nativePlanFixture()
			selection := "review"
			if variant == "input" {
				selection = "${{ inputs.choice }}"
				request.InputsClassification = "nonsecret"
				request.Inputs = map[string]any{"choice": "review"}
			}
			if variant == "nonstring-choice" {
				selection = "${{ inputs.choice }}"
				request.InputsClassification = "nonsecret"
				request.Inputs = map[string]any{"choice": true}
			}
			if variant == "unknown-choice" {
				selection = "${{ inputs.choice }}"
				request.InputsClassification = "nonsecret"
				request.Inputs = map[string]any{"choice": "unknown"}
			}
			if variant == "state-choice" {
				selection = "${{ steps.previous.outputs.role }}"
			}
			if variant == "missing-choice-input" {
				selection = "${{ inputs.choice }}"
			}
			replacePlanSource(&request, request.Workflow, func(string) string {
				return "jobs: {work: {steps: [{uses: agent/run, with: {agent: {select: '" + selection + "', definitions: {review: reviewer.yaml, other: other.yaml}}, prompt: Work}}]}}\n"
			})
			addPlanSource(&request, "workflows/other.yaml", "name: other\ndescription: Other\ninstructions: Review\n")
			switch variant {
			case "missing-member":
				replacePlanSource(&request, request.Workflow, func(s string) string { return strings.Replace(s, "other.yaml", "missing.yaml", 1) })
			case "malformed-member":
				replacePlanSource(&request, "workflows/other.yaml", func(string) string { return "name: incomplete\n" })
			case "unsupported-member":
				replacePlanSource(&request, "workflows/other.yaml", func(s string) string { return s + "reasoning-effort: high\n" })
			case "absolute-member":
				replacePlanSource(&request, request.Workflow, func(s string) string { return strings.Replace(s, "other.yaml", "/other.yaml", 1) })
			case "unselected-repair-policy":
				replacePlanSource(&request, "workflows/reviewer.yaml", func(s string) string { return strings.Replace(s, "tool-policy: read-only\n", "", 1) })
				replacePlanSource(&request, "workflows/other.yaml", func(s string) string { return s + "tool-policy: read-only\n" })
				replacePlanSource(&request, request.Workflow, func(s string) string { return strings.Replace(s, "prompt: Work", "prompt: Work, output: json", 1) })
			}
			report := inspectTestPlan(t, request)
			positive := variant == "literal" || variant == "input"
			if report.Admitted != positive || positive && report.Occurrences[0].CatalogSelection != "review" || !positive && report.Identity != "" {
				t.Fatal("catalog did not validate all members before binding exact selection", variant, report)
			}
			if variant == "unsupported-member" || variant == "unselected-repair-policy" {
				if report.Occurrences[0].Reason != "unsupported_catalog_member_controls" {
					t.Fatal("unselected member escaped actual role policy", report)
				}
			}
		})
	}
}

func TestInspectPlanReusableUnsupportedAndMissingInputsStayUnadmitted(t *testing.T) {
	variants := []string{"missing-workflow", "not-callable", "cycle", "malformed-workflow", "unknown-input", "missing-required", "wrong-input-type", "state-input", "secret-forwarding", "required-secret", "condition", "iteration", "step-reuse", "container", "unknown-skill", "ambiguous-skill", "dynamic-model", "malformed-unselected", "unsupported-unselected", "conversation", "unclassified-child", "secret-child", "credential-child"}
	for _, variant := range variants {
		t.Run(variant, func(t *testing.T) {
			request := reusableCatalogPlanFixture()
			edit := func(name, old, value string) {
				replacePlanSource(&request, name, func(s string) string { return strings.Replace(s, old, value, 1) })
			}
			switch variant {
			case "missing-workflow":
				edit(request.Workflow, "workflows/wrapper.yml", "workflows/missing.yml")
			case "not-callable":
				replacePlanSource(&request, "workflows/wrapper.yml", func(string) string { return "jobs: {work: {steps: [{run: echo captured}]}}\n" })
			case "cycle":
				replacePlanSource(&request, "workflows/wrapper.yml", func(string) string { return "on: {workflow_call: {}}\njobs: {again: {uses: workflows/main.yml}}\n" })
			case "malformed-workflow":
				replacePlanSource(&request, "workflows/wrapper.yml", func(string) string { return "jobs: [malformed]" })
			case "unknown-input":
				edit(request.Workflow, "role: review", "unknown: review")
			case "missing-required":
				edit("workflows/wrapper.yml", "chosen: '${{ inputs.forwarded }}', ", "")
			case "wrong-input-type":
				edit(request.Workflow, "role: review", "role: 12")
			case "state-input":
				edit(request.Workflow, "inputs.subject", "needs.previous.outputs.subject")
			case "secret-forwarding":
				edit(request.Workflow, "uses: workflows/wrapper.yml", "uses: workflows/wrapper.yml\n    secrets: inherit")
			case "required-secret":
				edit("workflows/sub/child.yml", "workflow_call: {inputs:", "workflow_call: {secrets: {TOKEN: {required: true}}, inputs:")
			case "condition":
				edit(request.Workflow, "uses: workflows/wrapper.yml", "uses: workflows/wrapper.yml\n    if: '${{ inputs.ready }}'")
			case "iteration":
				edit(request.Workflow, "uses: workflows/wrapper.yml", "uses: workflows/wrapper.yml\n    for-each: {items: [{id: captured}], key: '${{ item.id }}'}")
			case "step-reuse":
				replacePlanSource(&request, "workflows/sub/child.yml", func(string) string {
					return "on: {workflow_call: {inputs: {chosen: {type: skill}, choice: {type: string}, subject: {type: string}}}}\nstep-definitions: {work: {step: {uses: agent/run, with: {agent: reviewer.yaml, prompt: Literal}}}}\njobs: {work: {steps: [{id: use, use-definition: work}]}}\n"
				})
			case "container":
				replacePlanSource(&request, "workflows/sub/child.yml", func(string) string {
					return "on: {workflow_call: {inputs: {chosen: {type: skill}, choice: {type: string}, subject: {type: string}}}}\njobs: {work: {container: ubuntu:24.04, steps: [{run: echo captured}]}}\n"
				})
			case "unknown-skill":
				edit("workflows/wrapper.yml", "chosen: '${{ inputs.forwarded }}'", "chosen: {directory: /uncaptured/new-skill}")
			case "ambiguous-skill":
				request.Inputs["alternate"] = request.Inputs["selected"]
			case "dynamic-model":
				edit("workflows/sub/child.yml", "prompt: Work", "prompt: Work\n          model: '${{ steps.previous.outputs.model }}'")
			case "malformed-unselected":
				replacePlanSource(&request, "workflows/sub/alternate.yaml", func(string) string { return "invalid: definition" })
			case "unsupported-unselected":
				replacePlanSource(&request, "workflows/sub/alternate.yaml", func(s string) string { return s + "reasoning-effort: high\n" })
			case "conversation":
				replacePlanSource(&request, "workflows/sub/child.yml", func(string) string {
					return "on: {workflow_call: {inputs: {chosen: {type: skill}, choice: {type: string}, subject: {type: string}}}}\njobs: {work: {steps: [{conversation: [reader, writer], prompt: Discuss}]}}\n"
				})
			case "unclassified-child", "secret-child":
				for i := range request.Sources {
					if request.Sources[i].Input.Path == "workflows/sub/child.yml" {
						request.Sources[i].Classification = strings.TrimSuffix(variant, "-child")
					}
				}
			case "credential-child":
				replacePlanSource(&request, "workflows/sub/child.yml", func(s string) string { return s + "\n# sk-ant-api03-" + strings.Repeat("a", 80) })
			}
			report := inspectTestPlan(t, request)
			if report.Admitted || report.Identity != "" || len(report.Diagnostics)+len(report.Occurrences) == 0 {
				t.Fatal("unresolved called occurrence obtained whole binding", variant, report)
			}
			if variant == "condition" || variant == "iteration" || variant == "container" || variant == "step-reuse" {
				want := "unresolved_job_occurrence"
				if variant == "step-reuse" {
					want = "unresolved_step_occurrence"
				}
				if len(report.Occurrences) == 0 || report.Occurrences[0].Reason != want {
					t.Fatal("control did not reach its explicit unsupported occurrence boundary", variant, report)
				}
			}
			if strings.Contains(variant, "classified") || variant == "secret-child" || variant == "credential-child" {
				if report.ConfigDigest != "" || len(report.Sources) != 0 {
					t.Fatal("unsafe callee entered public identity", report)
				}
			}
		})
	}
}

func TestInspectPlanReusableInputsResourcesAndAncestryInvalidateBinding(t *testing.T) {
	baseline := inspectTestPlan(t, reusableCatalogPlanFixture())
	for _, variant := range []string{"wrapper", "callee", "selected-definition", "unselected-definition", "selected-resource", "forwarded-arguments", "selected-alias", "call-coordinate"} {
		t.Run(variant, func(t *testing.T) {
			request := reusableCatalogPlanFixture()
			var name string
			switch variant {
			case "wrapper":
				name = "workflows/wrapper.yml"
			case "callee":
				name = "workflows/sub/child.yml"
			case "selected-definition":
				name = "workflows/sub/reviewer.yaml"
			case "unselected-definition":
				name = "workflows/sub/alternate.yaml"
			case "selected-resource":
				name = "captures/review/note.txt"
			case "forwarded-arguments":
				request.Inputs["subject"] = "Changed subject"
			case "selected-alias":
				replacePlanSource(&request, request.Workflow, func(s string) string { return strings.Replace(s, "role: review", "role: alternate", 1) })
			case "call-coordinate":
				replacePlanSource(&request, request.Workflow, func(s string) string { return strings.Replace(s, "first:", "changed:", 1) })
			}
			if name != "" {
				replacePlanSource(&request, name, func(s string) string { return s + "\n# changed classified source\n" })
			}
			changed := inspectTestPlan(t, request)
			if !changed.Admitted || changed.Identity == baseline.Identity {
				t.Fatal("changed closure retained whole binding", variant, changed)
			}
		})
	}
	request := reusableCatalogPlanFixture()
	replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, "agent-runtime: reader", "agent-runtime: writer", 1) })
	if writer := inspectTestPlan(t, request); writer.Admitted || writer.Identity != "" {
		t.Fatal("called selected skills borrowed same-provider reader role", writer)
	}
	build := testPlanBuild()
	build["dirty"] = "true"
	unknown := inspectPlan(t.Context(), reusableCatalogPlanFixture(), build)
	if unknown.Admitted || unknown.Identity != "" {
		t.Fatal("dirty engine admitted reusable plan", unknown)
	}
	for _, occurrence := range unknown.Occurrences {
		if occurrence.RoleIdentity != "" || occurrence.SelectedSkill != nil && occurrence.SelectedSkill.Identity != "" {
			t.Fatal("dirty engine retained occurrence binding", occurrence)
		}
	}
}

func TestInspectPlanReusableInputRenderingMatchesProduction(t *testing.T) {
	request := nativePlanFixture()
	request.InputsClassification = "nonsecret"
	request.Inputs = map[string]any{"choice": "review", "payload": map[string]any{"number": json.Number("9007199254740993"), "ready": true}}
	replacePlanSource(&request, request.Workflow, func(string) string {
		return "on: {workflow_call: {inputs: {choice: {type: string}, payload: {type: object}}}}\njobs: {call: {uses: workflows/child.yml, with: {role: '${{ inputs.choice }}', payload: '${{ inputs.payload }}'}}}\n"
	})
	addPlanSource(&request, "workflows/child.yml", "on: {workflow_call: {inputs: {role: {type: string}, payload: {type: object}, enabled: {type: boolean, default: true}}}}\njobs: {work: {steps: [{uses: agent/run, with: {agent: {select: '${{ inputs.role }}', definitions: {review: reviewer.yaml}}, prompt: Literal}}]}}\n")
	if report := inspectTestPlan(t, request); !report.Admitted || report.Occurrences[0].CatalogSelection != "review" {
		t.Fatal("typed object/default input forwarding failed", report)
	}
	// A stale selector changed in a single forwarded input must bind another
	// explicitly captured member, never the previous occurrence's selection.
	request.Inputs["choice"] = "missing"
	if report := inspectTestPlan(t, request); report.Admitted || report.Identity != "" {
		t.Fatal("unknown forwarded selector reused prior admission", report)
	}
}

func TestInspectPlanReusableOccurrencesDoNotStartCommandsOrProviders(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "started")
	command := filepath.Join(root, "agent-command")
	if err := os.WriteFile(command, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	gateway := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer gateway.Close()
	t.Setenv("TOKEN_REFERENCE", "ENV_SECRET_CANARY_191_REUSABLE")
	for _, failure := range []bool{false, true} {
		request := reusableCatalogPlanFixture()
		request.Workspace = root
		replacePlanSource(&request, request.Config, func(s string) string {
			s = strings.Replace(s, "provider: claude-sdk", "provider: claude-sdk\n    command: "+command, 1)
			return strings.Replace(s, "authentication: {mode: native, credential-env: TOKEN_REFERENCE}", "authentication: {mode: gateway, endpoint: '"+gateway.URL+"', credential-env: TOKEN_REFERENCE}", 1)
		})
		if failure {
			request.Inputs["alternate"] = request.Inputs["selected"]
		}
		report := inspectTestPlan(t, request)
		if report.Admitted == failure {
			t.Fatal("unexpected captured call admission", report)
		}
		encoded, _ := json.Marshal(report)
		if calls.Load() != 0 || strings.Contains(string(encoded), "ENV_SECRET_CANARY_191_REUSABLE") {
			t.Fatal("inspection called provider or read environment secret", calls.Load(), string(encoded))
		}
		if _, err := os.Lstat(marker); !os.IsNotExist(err) {
			t.Fatal("inspection executed configured command", err)
		}
		if _, err := os.Lstat(filepath.Join(root, ".agent-workflow")); !os.IsNotExist(err) {
			t.Fatal("inspection created state", err)
		}
	}
}

func TestInspectPlanReusableNamedOutputsUseCalleeScope(t *testing.T) {
	request := reusableCatalogPlanFixture()
	replacePlanSource(&request, request.Workflow, func(s string) string { return "schemas: {Review: {type: boolean}}\n" + s })
	replacePlanSource(&request, "workflows/sub/child.yml", func(s string) string {
		s = "schemas: {Review: {type: object, properties: {approved: {type: boolean}}, additionalProperties: false}}\n" + s
		return strings.Replace(s, "prompt: Work", "prompt: Work\n          output: {format: json, schema: Review, repair-attempts: 0}", 1)
	})
	first := inspectTestPlan(t, request)
	if !first.Admitted || !first.Occurrences[0].FormattingTool {
		t.Fatal("callee output contract not admitted", first)
	}
	replacePlanSource(&request, request.Workflow, func(s string) string { return strings.Replace(s, "type: boolean", "type: string", 1) })
	parent := inspectTestPlan(t, request)
	if !parent.Admitted || parent.Occurrences[0].OutputDigest != first.Occurrences[0].OutputDigest || parent.Identity == first.Identity {
		t.Fatal("callee borrowed parent schema or lost source identity", parent)
	}
	replacePlanSource(&request, "workflows/sub/child.yml", func(s string) string {
		return strings.Replace(s, "approved: {type: boolean}", "approved: {type: string}", 1)
	})
	child := inspectTestPlan(t, request)
	if !child.Admitted || child.Occurrences[0].OutputDigest == first.Occurrences[0].OutputDigest {
		t.Fatal("changed callee contract retained old binding", child)
	}
}

func TestInspectPlanCalledSkillsRetainTurnAndLifecycleGuards(t *testing.T) {
	for _, control := range []string{"exceeds", "equal", "default", "implicit-handler", "explicit-handler"} {
		t.Run(control, func(t *testing.T) {
			request := reusableCatalogPlanFixture()
			replacePlanSource(&request, request.Config, func(s string) string {
				return strings.Replace(s, "    model: reader-model", "    limits: {max-turns: 1}\n    model: reader-model", 1)
			})
			replacePlanSource(&request, "workflows/sub/child.yml", func(s string) string {
				if control == "exceeds" {
					return strings.Replace(s, "prompt: Work", "prompt: Work\n          turns: 2", 1)
				}
				if control == "equal" {
					return strings.Replace(s, "prompt: Work", "prompt: Work\n          turns: 1", 1)
				}
				if control == "default" {
					return s
				}
				input := ""
				if control == "explicit-handler" {
					input = "input: {literal: true}, "
				}
				return "on: {workflow_call: {inputs: {chosen: {type: skill}, choice: {type: string}, subject: {type: string}}}}\njobs: {work: {steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Parent, output: {format: json, repair-attempts: 0}}, onError: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Review, " + input + "skill: {input: chosen, arguments: Review, resources: [note.txt], evidence: {invocation: required}}}}]}]}}"
			})
			report := inspectTestPlan(t, request)
			admitted := control != "exceeds" && control != "implicit-handler"
			if report.Admitted != admitted || (report.Identity != "") != admitted || len(report.Occurrences) != 4 {
				t.Fatal("called skill bypassed retained controls", control, report)
			}
			if admitted {
				if report.Occurrences[0].SelectedSkill == nil && report.Occurrences[1].SelectedSkill == nil {
					t.Fatal("positive called skill control lost its selection", report)
				}
				return
			}
			want := "unsupported_turn_controls"
			if control == "implicit-handler" {
				want = "unresolved_lifecycle_controls"
			}
			found := false
			for _, occurrence := range report.Occurrences {
				if occurrence.Reason == want {
					found = true
					if occurrence.DefinitionDigest != "" || occurrence.OutputDigest != "" || occurrence.SelectedSkill != nil {
						t.Fatal("rejected called occurrence retained admission identity", occurrence)
					}
				}
			}
			if !found {
				t.Fatal("called rejection lost its fixed reason", want, report)
			}
		})
	}
}

func TestInspectPlanCalledCatalogUsesEffectiveEngineScope(t *testing.T) {
	for _, control := range []string{"defaults", "high-role-33", "scoped-default", "scoped-child", "scoped-sibling"} {
		t.Run(control, func(t *testing.T) {
			request := reusableCatalogPlanFixture()
			if control == "high-role-33" {
				replacePlanSource(&request, request.Config, func(s string) string {
					return strings.Replace(s, "    model: reader-model", "    limits: {max-turns: 100}\n    model: reader-model", 1)
				})
				replacePlanSource(&request, "workflows/sub/child.yml", func(s string) string {
					return strings.Replace(s, "prompt: Work", "prompt: Work\n          turns: 33", 1)
				})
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
					replacePlanSource(&request, "workflows/sub/child.yml", func(s string) string {
						s = strings.Replace(s, "prompt: Work", "prompt: Work\n          workspace: "+workspace, 1)
						return strings.Replace(s, "prompt: Independent", "prompt: Independent, workspace: "+workspace, 1)
					})
				}
			}
			report := inspectTestPlan(t, request)
			admitted := control == "defaults" || control == "scoped-child"
			if report.Admitted != admitted || (report.Identity != "") != admitted || len(report.Occurrences) != 4 {
				t.Fatal("called catalog lost combined engine controls", control, report)
			}
			for i, task := range report.Occurrences {
				denied := control == "scoped-sibling" || (control == "high-role-33" || control == "scoped-default") && i%2 == 0
				if denied {
					reason := "unsupported_workspace_controls"
					if control == "high-role-33" {
						reason = "unsupported_turn_controls"
					}
					if task.Status != "unadmitted" || task.Reason != reason || task.DefinitionDigest != "" || task.OutputDigest != "" || task.SelectedSkill != nil {
						t.Fatal("called occurrence retained false control identity", task)
					}
				} else if task.Status != "admitted" || task.Turns != workflows.DefaultWorkerLimits().MaxTurns || task.TurnCeiling != workflows.DefaultWorkerLimits().MaxTurns {
					t.Fatal("called occurrence did not retain actual defaulted turns", task)
				}
			}
		})
	}
}
