package workflows

import (
	"fmt"
	"reflect"
	"testing"
)

func TestWorkflowValidationSeamsKeepProductionOutputOrdering(t *testing.T) {
	w, err := Parse([]byte("jobs: {review: {steps: [{uses: agent/run, with: {agent: reviewer, prompt: Review, output: json}}]}}"))
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(w); err != nil {
		t.Fatal("production control invalid", err)
	}
	marker := fmt.Errorf("preflight marker")
	if err := validateNamedSchemasWith(&Workflow{Schemas: map[string]map[string]any{"Review": {"type": "string", "pattern": "["}}}, func(map[string]any) error { return marker }); err != marker {
		t.Fatal("named normalization/compiler ran before seam", err)
	}
	var calls []string
	err = validateWorkflow(w, func(w *Workflow) error { calls = append(calls, "schemas"); return validateNamedSchemas(w) }, func(w *Workflow, step Step) error {
		calls = append(calls, "output")
		return validateStepOutput(w, step)
	}, func(w *Workflow, id string, step Step) error {
		calls = append(calls, "protocol")
		return validateContainerProtocol(w, id, step)
	}, func(w *Workflow) error { calls = append(calls, "references"); return validateResultReferences(w) })
	if err != nil || !reflect.DeepEqual(calls, []string{"schemas", "protocol", "output", "references"}) {
		t.Fatal("production validation order changed", calls, err)
	}
	bad := Step{Uses: "agent/run", With: map[string]any{"output": "json"}, OnComplete: []Step{{Argv: []string{"true"}}}}
	if err := validateStepOutput(w, bad); err == nil {
		t.Fatal("shared completion validation lost its denial")
	}
}

func TestLifecycleDefaultControlsRetainProductionOwnership(t *testing.T) {
	parent := verdictOutput()
	for _, kind := range []string{"onError", "onIncomplete", "onResult", "onComplete", "onFailure", "finally"} {
		t.Run(kind, func(t *testing.T) {
			step := Step{Uses: "agent/run", With: map[string]any{"prompt": "Review"}}
			effective := lifecycleStepControls(step, parent, kind)
			if effective.With["input"] != "${{ event }}" || step.With["input"] != nil || step.With["output"] != nil {
				t.Fatal("event default or author ownership changed")
			}
			wantOutput := kind == "onError" || kind == "onIncomplete" || kind == "onResult"
			if (effective.With["output"] != nil) != wantOutput {
				t.Fatal("handler output default changed")
			}
			if wantOutput {
				effective.With["output"].(map[string]any)["schema"].(map[string]any)["type"] = "changed"
			}
			if parent["schema"].(map[string]any)["type"] != "object" {
				t.Fatal("child output mutation reached parent")
			}
			explicit := Step{Uses: "agent/run", With: map[string]any{"input": false, "output": "json", "prompt": "Review"}}
			actual := lifecycleStepControls(explicit, parent, kind)
			if actual.With["input"] != false || actual.With["output"] != "json" {
				t.Fatal("explicit controls were overridden")
			}
		})
	}
}
