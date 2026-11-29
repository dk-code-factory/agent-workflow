package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestNativePlanPreflightsEveryValidationOutput(t *testing.T) {
	pattern := "(?:" + strings.Repeat("a", 256) + "){1000}"
	output := map[string]any{"format": "json", "schema": map[string]any{"type": "string", "pattern": pattern}}
	agent := func() map[string]any {
		return map[string]any{"uses": "agent/run", "with": map[string]any{"agent": "reviewer", "prompt": "Review", "output": output}}
	}
	for _, name := range []string{"inline", "parallel", "sequence", "handler", "completion", "command"} {
		t.Run(name, func(t *testing.T) {
			step := agent()
			switch name {
			case "parallel", "sequence":
				step = map[string]any{name: []any{step}}
			case "handler":
				step = map[string]any{"uses": "agent/run", "with": map[string]any{"agent": "reviewer", "prompt": "Parent"}, "onError": []any{step}}
			case "completion":
				// This string schema is also invalid for completion: reaching the
				// completion parser would fail before the occurrence rejection.
				step["onComplete"] = []any{map[string]any{"argv": []any{"true"}}}
			case "command":
				step = map[string]any{"argv": []any{"true"}, "with": map[string]any{"output": output}}
			}
			workflow, err := json.Marshal(map[string]any{"jobs": map[string]any{"review": map[string]any{"steps": []any{step}}}})
			if err != nil {
				t.Fatal(err)
			}
			plan, err := InspectNativePlan(t.Context(), nativePlanCapturedSources(string(workflow), "name: reviewer\ndescription: Review\ninstructions: Review\n"), "workflows/main.yml")
			if name == "command" {
				if plan != nil || err == nil || err.Error() != "output_materialization_limit" {
					t.Fatal("uninspected command output bypassed validation", err)
				}
				return
			}
			if err != nil || plan == nil {
				t.Fatal("preflight did not precede validation expansion", err)
			}
			index := 0
			if name == "handler" {
				index = 1
			}
			task := plan.Tasks[index]
			want := "output_materialization_limit"
			if name == "handler" {
				want = "unresolved_lifecycle_controls"
			}
			if task.Reason != want || task.Definition != nil || task.Output != nil {
				t.Fatal("unbounded output acquired structural evidence", task)
			}
		})
	}
}

func TestNativePlanValidationBudgetAndCancellation(t *testing.T) {
	step := Step{Uses: "agent/run", With: map[string]any{"output": map[string]any{"format": "json", "schema": map[string]any{"type": "string", "pattern": "^a+$"}}}}
	w := &Workflow{}
	validation := newNativePlanValidation(t.Context())
	cost, reason := validation.materialization.outputWeight(w, step.With["output"])
	if reason != "" || cost <= 0 {
		t.Fatal("invalid small fixture", cost, reason)
	}
	validation.remaining = cost
	if err := validation.step(w, step); err != nil || !validation.allowed(w, step) || validation.remaining != 0 {
		t.Fatal("exact validation allowance failed", err)
	}
	for i := 0; i < 64; i++ {
		if err := validation.step(w, step); err != nil || !validation.allowed(w, step) || validation.remaining != 0 {
			t.Fatal("cached validation spent expansion allowance", err)
		}
	}
	other := Step{Uses: "agent/run", With: map[string]any{"output": map[string]any{"format": "json", "schema": map[string]any{"type": "string", "pattern": "^b+$"}}}}
	if err := validation.step(w, other); err != nil || validation.allowed(w, other) {
		t.Fatal("distinct output escaped request-wide validation allowance", err)
	}
	if err := validation.step(w, Step{}); err != nil || !validation.allowed(w, Step{}) {
		t.Fatal("independent no-output control rejected", err)
	}
	ordered := newNativePlanValidation(t.Context())
	ordered.remaining = cost
	orderedWorkflow := &Workflow{Jobs: map[string]Job{
		"a": {Steps: []Step{{Uses: "agent/run", With: map[string]any{"agent": "reviewer", "prompt": "Review", "output": step.With["output"]}}}},
		"b": {Steps: []Step{{Uses: "agent/run", With: map[string]any{"agent": "reviewer", "prompt": "Review", "output": other.With["output"]}}}},
	}}
	if err := validateWorkflow(orderedWorkflow, ordered.schemas, ordered.step, ordered.protocol, ordered.references, []string{"a", "b"}); err != nil || !ordered.allowed(orderedWorkflow, step) || ordered.allowed(orderedWorkflow, other) {
		t.Fatal("explicit job order did not determine bounded validation selection", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	canceled := newNativePlanValidation(ctx)
	if err := canceled.step(w, step); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := canceled.step(w, step); err != context.Canceled {
		t.Fatal("cached validation ignored cancellation", err)
	}
	if err := canceled.schemas(&Workflow{Schemas: map[string]map[string]any{"Review": {"type": "string"}}}); err == nil {
		t.Fatal("declaration preflight ignored cancellation")
	}
}

func TestNativePlanLifecycleEffectiveControls(t *testing.T) {
	for _, kind := range []string{"onError", "onIncomplete", "onResult", "onComplete", "onFailure", "finally"} {
		for _, control := range []string{"implicit", "explicit", "inherited-output"} {
			t.Run(kind+"/"+control, func(t *testing.T) {
				parentOutput := any("json")
				if kind == "onIncomplete" || kind == "onResult" || kind == "onComplete" {
					parentOutput = verdictOutput()
				}
				child := Step{Uses: "agent/run", With: map[string]any{"agent": "reviewer", "prompt": "Handler", "model": "child-model", "workspace": "child-work", "turns": 3}}
				if control != "implicit" {
					child.With["input"] = map[string]any{"literal": true}
				}
				if control == "explicit" {
					child.With["output"] = "json"
				}
				if control == "implicit" && kind == "onError" {
					child.With["prompt"] = strings.Repeat("p", 1<<20)
				}
				wire := map[string]any{"uses": "agent/run", "with": map[string]any{"agent": "reviewer", "prompt": "Parent", "output": parentOutput}, kind: []any{child}}
				workflow, err := json.Marshal(map[string]any{"jobs": map[string]any{"review": map[string]any{"steps": []any{wire}}}})
				if err != nil {
					t.Fatal(err)
				}
				plan, err := InspectNativePlan(t.Context(), nativePlanCapturedSources(string(workflow), "name: reviewer\ndescription: Review\ninstructions: Review\n"), "workflows/main.yml")
				if err != nil || len(plan.Tasks) != 2 {
					t.Fatal("handler occurrence disappeared", err)
				}
				task := plan.Tasks[1]
				childIndex := map[string]int{"onResult": 3, "onComplete": 4, "onIncomplete": 5, "onError": 6, "onFailure": 7, "finally": 8}[kind]
				if task.Coordinate != fmt.Sprintf("workflows/main.yml/jobs/review/steps/1/children/%d/1", childIndex) {
					t.Fatal("handler coordinate changed", task.Coordinate)
				}
				if control == "implicit" {
					if task.Reason != "unresolved_lifecycle_controls" || task.Definition != nil || task.Output != nil {
						t.Fatal("runtime event input acquired structural evidence", task)
					}
					return
				}
				production := lifecycleStepControls(child, parentOutput, kind)
				resolved, err := resolveNamedOutput(&Workflow{}, production.With["output"])
				if err != nil {
					t.Fatal(err)
				}
				expected, err := ParseAgentOutputContract(resolved)
				if err != nil {
					t.Fatal(err)
				}
				if task.Reason != "" || task.Definition == nil || task.Model != "child-model" || task.Workspace != "child-work" || task.Turns != 3 || (task.Output == nil) != (expected == nil) {
					t.Fatal("explicit handler controls changed", task)
				}
				if expected != nil && task.Output.Instruction() != expected.Instruction() {
					t.Fatal("effective production output differs")
				}
				if _, err := AgentTaskPrompt(agentTaskOutputPrompt("Handler", expected), production.With["input"]); err != nil {
					t.Fatal("explicit fixture not executable under shared prompt bound", err)
				}
				if control == "inherited-output" && child.With["output"] != nil {
					t.Fatal("inspection mutated authored output")
				}
			})
		}
	}
}

func TestNativePlanPreflightsStructuredAndReferenceValidation(t *testing.T) {
	pattern := "(?:" + strings.Repeat("a", 256) + "){1000}"
	workflow := fmt.Sprintf("jobs: {review: {steps: [{uses: 'docker://alpine', protocol: action-v1, effect: read_only, input-schema: {type: object}, output-schema: {type: object, properties: {label: {type: string, pattern: %q}}}}]}}", pattern)
	if plan, err := InspectNativePlan(t.Context(), nativePlanCapturedSources(workflow, "name: reviewer\ndescription: Review\ninstructions: Review\n"), "workflows/main.yml"); plan != nil || err == nil || err.Error() != "output_materialization_limit" {
		t.Fatal("structured schema expanded before guard", err)
	}
	w, err := Parse([]byte("schemas: {Review: {type: object, properties: {label: {type: string}}}}\njobs: {review: {steps: [{id: source, uses: agent/run, with: {agent: reviewer, prompt: Review, output: {format: json, schema: Review}}}, {id: next, uses: agent/run, with: {agent: reviewer, prompt: '${{ steps.source.structured.label }}'}}]}}"))
	if err != nil {
		t.Fatal(err)
	}
	validation := newNativePlanValidation(t.Context())
	if err := validation.references(w); err != nil {
		t.Fatal("borrowed schema changed valid reference checking", err)
	}
	if err := validateResultReferences(w); err != nil {
		t.Fatal("production reference fixture invalid", err)
	}
	before, _ := json.Marshal(w)
	w.Jobs["review"].Steps[1].With["prompt"] = "${{ steps.missing.structured.label }}"
	if err := validation.references(w); err == nil {
		t.Fatal("borrowed schema weakened missing-reference denial")
	}
	w.Jobs["review"].Steps[1].With["prompt"] = "${{ steps.source.structured.label }}"
	after, _ := json.Marshal(w)
	if string(before) != string(after) {
		t.Fatal("reference inspection mutated author graphs")
	}
}
