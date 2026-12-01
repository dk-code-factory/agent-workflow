package workflows

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func capturedNativePlan(t *testing.T, workflow string) *NativePlan {
	t.Helper()
	plan, err := InspectNativePlan(t.Context(), []NativePlanSource{
		{Classification: "nonsecret", Input: AssetInput{Path: "workflows/main.yml", Mode: 0644, Data: []byte(workflow)}},
		{Classification: "nonsecret", Input: AssetInput{Path: "workflows/reviewer.yaml", Mode: 0644, Data: []byte("name: reviewer\ndescription: Review changes\ninstructions: Review\n")}},
	}, "workflows/main.yml")
	if err != nil || len(plan.Tasks) != 1 {
		t.Fatal("fixture did not reach captured task admission", plan, err)
	}
	return plan
}

func TestNativePlanRejectsAbsoluteDefinitionAlias(t *testing.T) {
	for _, ref := range []string{"reviewer.yaml", "/reviewer.yaml"} {
		t.Run(ref, func(t *testing.T) {
			plan := capturedNativePlan(t, fmt.Sprintf("jobs: {review: {steps: [{uses: agent/run, with: {agent: %q, prompt: Review}}]}}", ref))
			task := plan.Tasks[0]
			if ref == "reviewer.yaml" {
				if task.Reason != "" || task.Definition.Source != "workflows/reviewer.yaml" {
					t.Fatal("relative definition lost its captured source", task)
				}
			} else if task.Reason != "invalid_definition_reference" || task.Definition != nil {
				t.Fatal("absolute reference aliased a relative capture", task)
			}
		})
	}
}

func TestNativePlanRejectsRetainedDynamicReuseBindings(t *testing.T) {
	for _, shape := range []string{"action", "sequence"} {
		for _, binding := range []string{"literal", "dynamic"} {
			t.Run(shape+"/"+binding, func(t *testing.T) {
				action := "{uses: agent/run, with: {agent: reviewer.yaml, prompt: Review}}"
				if shape == "sequence" {
					action = "{sequence: [" + action + "]}"
				}
				value := "'valid string'"
				if binding == "dynamic" {
					value = "'${{ inputs.choice }}'"
				}
				workflow := "on: {workflow_call: {inputs: {choice: {type: number, default: 42}}}}\nstep-definitions: {inspect: {parameters: {unused: {type: string, required: true}}, step: " + action + "}}\njobs: {review: {steps: [{id: inspect, use-definition: inspect, with: {unused: " + value + "}}]}}"
				plan := capturedNativePlan(t, workflow)
				task := plan.Tasks[0]
				if binding == "literal" {
					if task.Reason != "" || task.Definition == nil {
						t.Fatal("static retained binding was rejected", task)
					}
					return
				}
				if task.Reason != "unresolved_reuse_bindings" || task.Definition != nil {
					t.Fatal("retained dynamic binding received a definition", task)
				}
				w, err := Parse([]byte(workflow))
				if err != nil || validateReuseBindings(w.Jobs["review"].Steps[0], expressionContext{Inputs: map[string]any{"choice": 42}}) == nil {
					t.Fatal("counterexample did not fail production binding validation", err)
				}
			})
		}
	}
}

func TestNativePlanChecksStaticPromptAndEncodedInput(t *testing.T) {
	for _, tc := range []struct {
		name string
		args map[string]any
		bad  bool
	}{
		{"empty", map[string]any{"prompt": ""}, true},
		{"empty-fallback", map[string]any{"prompt": "", "message": ""}, true},
		{"message-only", map[string]any{"message": "Review"}, false},
		{"message-fallback", map[string]any{"prompt": "", "message": "Review"}, false},
		{"prompt-precedence", map[string]any{"prompt": "Review", "message": ""}, false},
		{"oversized-prompt", map[string]any{"prompt": strings.Repeat("x", (1<<20)+1)}, true},
		{"encoded-input", map[string]any{"prompt": "x", "input": strings.Repeat("&", 200000)}, true},
		{"typed-input", map[string]any{"prompt": "Review", "input": map[string]any{"count": 42}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.args["agent"] = "reviewer.yaml"
			encoded, err := json.Marshal(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			plan := capturedNativePlan(t, "jobs: {review: {steps: [{uses: agent/run, with: "+string(encoded)+"}]}}")
			task := plan.Tasks[0]
			prompt, productionErr := agentTaskMessage(tc.args)
			if productionErr == nil {
				_, productionErr = AgentTaskPrompt(prompt, tc.args["input"])
			}
			if (productionErr != nil) != tc.bad || (task.Reason == "invalid_prompt_controls") != tc.bad || tc.bad && task.Definition != nil {
				t.Fatal("captured prompt disagreed with production selection and encoding", task, productionErr)
			}
		})
	}
}

func TestNativePlanBoundsEffectiveOutputPrompt(t *testing.T) {
	for _, format := range []string{"json", "inline", "named"} {
		for _, inputName := range []string{"none", "encoded"} {
			for _, boundary := range []string{"exact", "over"} {
				t.Run(format+"/"+inputName+"/"+boundary, func(t *testing.T) {
					var input any
					if inputName == "encoded" {
						input = map[string]any{"text": "&", "count": 42}
					}
					var output any = "json"
					if format == "inline" {
						output = map[string]any{"format": "json", "schema": map[string]any{"type": "object"}}
					} else if format == "named" {
						output = map[string]any{"format": "json", "schema": "Review"}
					}
					w := &Workflow{Schemas: map[string]map[string]any{"Review": {"type": "object"}}}
					resolved, err := resolveNamedOutput(w, output)
					if err != nil {
						t.Fatal(err)
					}
					contract, err := ParseAgentOutputContract(resolved)
					if err != nil || contract == nil {
						t.Fatal("fixture contract did not parse", err)
					}
					overhead, err := AgentTaskPrompt(agentTaskOutputPrompt("", contract), input)
					if err != nil {
						t.Fatal(err)
					}
					length := (1 << 20) - len(overhead)
					if boundary == "over" {
						length++
					}
					author := strings.Repeat("x", length)
					effective := agentTaskOutputPrompt(author, contract)
					if effective != author+"\n\n"+contract.Instruction() || strings.Count(effective, "Structured output contract:") != 1 {
						t.Fatal("production prompt lost or repeated contract instructions")
					}
					encodedPrompt, productionErr := AgentTaskPrompt(effective, input)
					bad := boundary == "over"
					if (productionErr != nil) != bad || !bad && len(encodedPrompt) != 1<<20 {
						t.Fatal("fixture missed the production encoded boundary", productionErr)
					}
					args := map[string]any{"agent": "reviewer.yaml", "prompt": author, "output": output}
					if input != nil {
						args["input"] = input
					}
					files := map[string][]byte{"workflows/reviewer.yaml": []byte("name: reviewer\ndescription: Review changes\ninstructions: Review\n")}
					materialization := newNativePlanMaterialization(t.Context())
					materialization.validation = newNativePlanValidation(t.Context())
					// Exercise every exact/over boundary through the production task
					// admission path without reparsing twelve megabyte YAML fixtures.
					task := nativePlanTask(w, files, "workflows/main.yml", Step{Uses: "agent/run", With: args}, nil, materialization)
					if bad {
						if task.Reason != "invalid_prompt_controls" || task.Definition != nil || task.Output != nil {
							t.Fatal("oversized effective prompt received structural evidence", task)
						}
					} else if task.Reason != "" || task.Definition == nil || task.Output == nil || task.Output.Instruction() != contract.Instruction() {
						t.Fatal("exact effective prompt lost its parsed contract", task)
					}
					// Keep both megabyte boundaries through the complete capture and
					// YAML path with encoded input. Every other format/input shape
					// still traverses that path with a compact valid prompt.
					largeCapture := format == "json" && inputName == "encoded"
					if !largeCapture {
						args["prompt"] = "Review"
					}
					encoded, err := json.Marshal(args)
					if err != nil {
						t.Fatal(err)
					}
					captured := capturedNativePlan(t, "schemas: {Review: {type: object}}\njobs: {review: {steps: [{uses: agent/run, with: "+string(encoded)+"}]}}").Tasks[0]
					if largeCapture && bad {
						if captured.Reason != "invalid_prompt_controls" || captured.Definition != nil || captured.Output != nil {
							t.Fatal("oversized captured prompt received structural evidence", captured)
						}
					} else if captured.Reason != "" || captured.Definition == nil || captured.Output == nil || captured.Output.Instruction() != contract.Instruction() {
						t.Fatal("captured prompt lost its parsed contract", captured)
					}
				})
			}
		}
	}
}
