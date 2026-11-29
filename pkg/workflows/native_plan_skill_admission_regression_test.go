package workflows

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNativePlanSkillWorkspaceMatchesExecutionTextAdmission(t *testing.T) {
	for _, variant := range []string{"omitted", "null", "empty", "relative-boundary", "relative-over", "absolute-boundary", "absolute-over"} {
		t.Run(variant, func(t *testing.T) {
			with := map[string]any{"agent": "reviewer", "prompt": "Review", "skill": map[string]any{"input": "selected", "arguments": "Review", "evidence": map[string]any{"invocation": "required"}}}
			switch variant {
			case "null":
				with["workspace"] = nil
			case "empty":
				with["workspace"] = ""
			case "relative-boundary":
				with["workspace"] = strings.Repeat("x", 64<<10)
			case "relative-over":
				with["workspace"] = strings.Repeat("x", (64<<10)+1)
			case "absolute-boundary":
				with["workspace"] = "/" + strings.Repeat("x", (64<<10)-1)
			case "absolute-over":
				with["workspace"] = "/" + strings.Repeat("x", 64<<10)
			}
			workflow, err := json.Marshal(map[string]any{"on": map[string]any{"workflow_call": map[string]any{"inputs": map[string]any{"selected": map[string]any{"type": "skill"}}}}, "jobs": map[string]any{"review": map[string]any{"steps": []any{map[string]any{"uses": "agent/run", "with": with}}}}})
			if err != nil {
				t.Fatal(err)
			}
			sources := nativePlanCapturedSources(string(workflow), "name: reviewer\ndescription: Review\ninstructions: Review\n")
			sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "capture/SKILL.md", Mode: 0644, Data: []byte("---\nname: review\ndescription: Review\n---\nReview\n")}})
			selection := NativePlanSelection{Classification: "nonsecret", Workspace: "/workspace", Inputs: map[string]any{"selected": map[string]any{"directory": "/declared/review"}}, Skills: []NativePlanSkill{{Input: "selected", Prefix: "capture"}}}
			plan, err := InspectNativePlan(t.Context(), sources, "workflows/main.yml", selection)
			if err != nil || plan == nil || len(plan.Tasks) != 1 {
				t.Fatal("workspace fixture did not reach selected admission", err)
			}
			executed, executionErr := skillInvocationWorkspace(selection.Workspace, Step{With: with}, expressionContext{})
			task := plan.Tasks[0]
			if strings.HasSuffix(variant, "over") {
				if executionErr == nil || executionErr.Error() != "skill control exceeds 64 KiB" || task.Reason != "invalid_skill_controls" || task.Skill != nil {
					t.Fatal("inspection bypassed execution's authored workspace bound", task.Reason, executionErr)
				}
			} else if executionErr != nil || task.Reason != "" || task.Skill == nil || task.Skill.Workspace != executed {
				t.Fatal("supported workspace changed between adapters", task.Reason, executionErr)
			}
		})
	}
}

func TestNativePlanRejectsDecodedDefaultCredentials(t *testing.T) {
	for _, variant := range []string{"string-tab", "string-unicode-space", "nested-value", "decoded-key", "array-value", "plain-string", "plain-object", "plain-key", "supplied-override"} {
		t.Run(variant, func(t *testing.T) {
			typeName, value := "string", `"Bearer\tabcdefghijklmnop"`
			switch variant {
			case "string-unicode-space":
				value = `"Bearer\u0020abcdefghijklmnop"`
			case "nested-value":
				typeName, value = "object", `{nested: ["Bearer\tabcdefghijklmnop"]}`
			case "decoded-key":
				typeName, value = "object", `{"Bearer\tabcdefghijklmnop": ordinary}`
			case "array-value":
				typeName, value = "array", `["Bearer\tabcdefghijklmnop"]`
			case "plain-string":
				value = `"Review\tproposal"`
			case "plain-object":
				typeName, value = "object", `{name: "Review\tproposal", nested: {count: 12}}`
			case "plain-key":
				typeName, value = "object", `{"plain\tkey": Review}`
			}
			workflow := "on: {workflow_call: {inputs: {selected: {type: skill}, subject: {type: " + typeName + ", default: " + value + "}}}}\njobs: {review: {steps: [{uses: agent/run, with: {agent: reviewer, prompt: Review, skill: {input: selected, arguments: 'Review ${{ inputs.subject }}', evidence: {invocation: required}}}}]}}"
			sources := nativePlanCapturedSources(workflow, "name: reviewer\ndescription: Review\ninstructions: Review\n")
			sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "capture/SKILL.md", Mode: 0644, Data: []byte("---\nname: review\ndescription: Review\n---\nReview\n")}})
			selection := NativePlanSelection{Classification: "nonsecret", Workspace: "/workspace", Inputs: map[string]any{"selected": map[string]any{"directory": "/declared/review"}}, Skills: []NativePlanSkill{{Input: "selected", Prefix: "capture"}}}
			if variant == "supplied-override" {
				selection.Inputs["subject"] = "ordinary"
			}
			plan, err := InspectNativePlan(t.Context(), sources, "workflows/main.yml", selection)
			valid := strings.HasPrefix(variant, "plain-") || variant == "supplied-override"
			if valid {
				if err != nil || plan == nil || len(plan.Tasks) != 1 || plan.Tasks[0].Reason != "" || plan.Tasks[0].Skill == nil {
					t.Fatal("valid decoded default or override was narrowed", plan, err)
				}
			} else if plan != nil || err == nil || err.Error() != "input_identity_unverified" {
				t.Fatal("recognized decoded default gained source identities", plan, err)
			}
		})
	}
}
