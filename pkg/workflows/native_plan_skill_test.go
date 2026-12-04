package workflows

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"unsafe"
)

func TestNativePlanSkillProjectionAgreesWithProductionCapture(t *testing.T) {
	directory, inputs := suppliedSkillFixture(t)
	captured, err := CaptureSkillDirectory(t.Context(), directory)
	if err != nil {
		t.Fatal(err)
	}
	var sources []NativePlanSource
	for _, entry := range captured.Entries {
		entry.Path = "capture/" + strings.TrimPrefix(entry.Path, "skills/probe/")
		sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: entry})
	}
	w := &Workflow{On: WorkflowTriggers{WorkflowCall: &WorkflowCall{Inputs: map[string]Input{"selected": {Type: "skill"}}}}}
	selection := NativePlanSelection{Classification: "nonsecret", Inputs: inputs, Skills: []NativePlanSkill{{Input: "selected", Prefix: "capture"}}, Workspace: "/workspace"}
	resolved, err := capturedPlanSkills(t.Context(), w, inputs, sources, selection)
	if err != nil || !reflect.DeepEqual(captured, resolved["selected"]) {
		t.Fatal("memory capture changed directory source identity", captured, resolved, err)
	}
	request := &SkillSelection{Input: "selected", Resources: []string{"reference.txt"}}
	entries, err := projectSkillAssets(captured, request)
	if err != nil {
		t.Fatal(err)
	}
	bundle, _, _, err := describeAssetSource(t.Context(), entries)
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenSQLite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	executor := &Executor{Store: store, bundleOrigin: strings.Repeat("a", 32)}
	production, err := executor.captureSkillBinding(t.Context(), captured, request, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	production.Assets.OriginID = "" // Ownership is execution storage metadata.
	if !reflect.DeepEqual(production, skillBinding(resolved["selected"], bundle)) {
		t.Fatal("inspection and execution project different assets", production, bundle)
	}
	// Execution still rejects configured credentials through its own redactions.
	if _, err := executor.captureSkillBinding(t.Context(), captured, request, map[string]string{"fixture": "EXACT_RESOURCE"}, false); err == nil {
		t.Fatal("shared extraction bypassed execution's credential check")
	}
}

func TestNativePlanSkillInvocationAgreesWithExecutionWrapper(t *testing.T) {
	e, _, runner := skillExecutorFixture(t, skillWorkflow, false)
	entry := "skills/probe/SKILL.md"
	asset, err := NewSkillSource("probe", entry, strings.Repeat("a", 64), []AssetInput{{Path: entry, Mode: 0644, Data: []byte("---\nname: probe\ndescription: Review\n---\nInstructions\n")}})
	if err != nil {
		t.Fatal(err)
	}
	selection := &SkillSelection{Input: "selected", Arguments: "Review ${{ inputs.subject }}"}
	entries, err := projectSkillAssets(asset, selection)
	if err != nil {
		t.Fatal(err)
	}
	bundle, _, _, err := describeAssetSource(t.Context(), entries)
	if err != nil {
		t.Fatal(err)
	}
	binding := skillBinding(asset, bundle)
	step := Step{Definition: &AgentDefinition{Model: "fixture-model"}, With: map[string]any{"workspace": "nested"}}
	ec := expressionContext{Inputs: map[string]any{"subject": "proposal"}}
	pure, err := buildSkillInvocation(step, nil, binding, selection, ec, func() (string, error) { return skillInvocationWorkspace(e.WorkspaceDir, step, ec) })
	if err != nil {
		t.Fatal(err)
	}
	expected, err := runner.AdmitSkillTask(pure)
	if err != nil {
		t.Fatal(err)
	}
	expected.ID = skillPlanID(expected)
	admitted, err := e.admitSkillInvocation(context.Background(), step, nil, binding, selection, ec, nil)
	if err != nil {
		t.Fatal(err)
	}
	left, _ := json.Marshal(expected)
	right, _ := json.Marshal(admitted.Skill)
	if string(left) != string(right) {
		t.Fatal("execution changed pure invocation controls", string(left), string(right))
	}
	runner.preflightReject = true
	if _, err := e.admitSkillInvocation(t.Context(), step, nil, binding, selection, ec, nil); err == nil {
		t.Fatal("shared extraction bypassed execution's native preflight")
	}
}

func TestNativePlanSelectedSkillRetainsMaterializationGuards(t *testing.T) {
	for _, control := range []string{"repeated", "output-limit"} {
		t.Run(control, func(t *testing.T) {
			schema := "{type: object, properties: {label: {type: string, pattern: '^a+$'}}}"
			if control == "output-limit" {
				schema = "{type: string, pattern: '(?:" + strings.Repeat("a", 256) + "){1000}'}"
			}
			output := "{format: json, schema: " + schema + ", repair-attempts: 0}"
			step := "{uses: agent/run, with: {agent: reviewer, prompt: Review, output: " + output + ", skill: {input: selected, arguments: Review, evidence: {invocation: required}}}}"
			workflow := "on: {workflow_call: {inputs: {selected: {type: skill, required: true}}}}\njobs: {review: {steps: [" + step + "," + step + "]}}"
			sources := nativePlanCapturedSources(workflow, "name: reviewer\ndescription: Review\ninstructions: Review\nmodel: source-model\n")
			sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "capture/SKILL.md", Mode: 0644, Data: []byte("---\nname: review\ndescription: Review\n---\nReview\n")}})
			selection := NativePlanSelection{Classification: "nonsecret", Inputs: map[string]any{"selected": map[string]any{"directory": "/captured/review"}}, Skills: []NativePlanSkill{{Input: "selected", Prefix: "capture"}}, Workspace: "/workspace"}
			plan, err := InspectNativePlan(t.Context(), sources, "workflows/main.yml", selection)
			if control == "output-limit" {
				if err != nil || plan == nil || len(plan.Tasks) != 2 {
					t.Fatal("inline selected-skill occurrences disappeared before output preflight", plan, err)
				}
				for _, task := range plan.Tasks {
					if task.Reason != "output_materialization_limit" || task.Definition != nil || task.Output != nil || task.Skill != nil {
						t.Fatal("inline selected skill bypassed output preflight", task)
					}
				}
				// Named declarations reject the whole plan before occurrences;
				// inline agent outputs retain only their fixed rejection reason.
				namedWorkflow := "schemas: {Review: " + schema + "}\n" + strings.ReplaceAll(workflow, "schema: "+schema, "schema: Review")
				namedSources := append([]NativePlanSource(nil), sources...)
				namedSources[0].Input.Data = []byte(namedWorkflow)
				plan, err = InspectNativePlan(t.Context(), namedSources, "workflows/main.yml", selection)
				if plan != nil || err == nil || err.Error() != "output_materialization_limit" {
					t.Fatal("selected skill bypassed output preflight", plan, err)
				}
				return
			}
			if err != nil || plan == nil || len(plan.Tasks) != 2 {
				t.Fatal("selected-skill occurrences disappeared", err)
			}
			first, second := plan.Tasks[0], plan.Tasks[1]
			if first.Reason != "" || second.Reason != "" || first.Skill == nil || second.Skill == nil || first.Definition == second.Definition || first.Output == second.Output || unsafe.StringData(first.Definition.Bytes) != unsafe.StringData(second.Definition.Bytes) {
				t.Fatal("selected skills lost cached storage or independent controls", plan)
			}
			first.Output.Schema["properties"].(map[string]any)["label"].(map[string]any)["pattern"] = "changed"
			if second.Output.Schema["properties"].(map[string]any)["label"].(map[string]any)["pattern"] != "^a+$" {
				t.Fatal("selected skill output mutation reached sibling")
			}
			w, err := Parse([]byte(workflow))
			if err != nil {
				t.Fatal(err)
			}
			captured, err := capturedPlanSkills(t.Context(), w, selection.Inputs, sources, selection)
			if err != nil {
				t.Fatal(err)
			}
			selected := w.Jobs["review"].Steps[0]
			selected.With["output"] = nil
			first.Output.RepairAttempts = 1
			if _, err := nativePlanSkill(t.Context(), w, selected, first, captured, selection.Inputs, selection.Workspace, newNativePlanSkillProjections()); err == nil || err.Error() != "invalid_skill_controls" {
				t.Fatal("skill construction reparsed raw output instead of using the validated contract", err)
			}
		})
	}
}

func TestNativePlanDecodedSkillControlsExcludeCredentialLiterals(t *testing.T) {
	for _, sink := range []string{"arguments", "child-prompt", "child-description"} {
		for _, control := range []string{"escaped", "interpolated", "safe"} {
			t.Run(sink+"/"+control, func(t *testing.T) {
				text := `"\u0042earer abcdefghijklmnop"`
				if control == "interpolated" {
					text = `'${{ inputs.first }}${{ inputs.second }}'`
				}
				if control == "safe" {
					text = `'Review proposal'`
				}
				arguments, prompt, description := "Review", "Read notes", "Review notes"
				switch sink {
				case "arguments":
					arguments = text
				case "child-prompt":
					prompt = text
				case "child-description":
					description = text
				}
				step := "{uses: agent/run, with: {agent: reviewer, prompt: Review, skill: {input: selected, arguments: " + arguments + ", resources: [note.txt], children: [{name: reader, prompt: " + prompt + ", description: " + description + ", tools: [Read], resources: [note.txt], model: inherit, max-turns: 2, max-calls: 1, background: false}], evidence: {invocation: required, children: [reader]}}}}"
				workflow := "on: {workflow_call: {inputs: {selected: {type: skill}, first: {type: string}, second: {type: string}}}}\njobs: {review: {steps: [" + step + "]}}"
				sources := nativePlanCapturedSources(workflow, "name: reviewer\ndescription: Review\ninstructions: Review\n")
				sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "capture/SKILL.md", Mode: 0644, Data: []byte("---\nname: review\ndescription: Review\n---\nReview\n")}}, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "capture/note.txt", Mode: 0644, Data: []byte("note")}})
				selection := NativePlanSelection{Classification: "nonsecret", Workspace: "/workspace", Inputs: map[string]any{"selected": map[string]any{"directory": "/declared/review"}, "first": "Bea", "second": "rer abcdefghijklmnop"}, Skills: []NativePlanSkill{{Input: "selected", Prefix: "capture"}}}
				plan, err := InspectNativePlan(t.Context(), sources, "workflows/main.yml", selection)
				if err != nil || plan == nil || len(plan.Tasks) != 1 {
					t.Fatal(plan, err)
				}
				task := plan.Tasks[0]
				if control == "safe" {
					if task.Reason != "" || task.Skill == nil {
						t.Fatal("safe skill rejected", task)
					}
					return
				}
				raw, err := json.Marshal(plan)
				if err != nil || strings.Contains(string(raw), "Bearer abcdefghijklmnop") || task.Reason != "invalid_skill_controls" || task.Skill != nil {
					t.Fatal("decoded credential entered public plan", string(raw), err)
				}
			})
		}
	}
}
