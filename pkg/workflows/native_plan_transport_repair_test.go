package workflows

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestNativePlanSelectionOwnsDecodedMapsAndSkillSlices(t *testing.T) {
	original := NativePlanSelection{Classification: "nonsecret", Workspace: "/captured", Inputs: map[string]any{"count": int64(9007199254740993), "nested": map[string]any{"items": []any{"original"}}}, Skills: []NativePlanSkill{{Input: "selected", Prefix: "capture"}}}
	owned, err := nativePlanSelection([]NativePlanSelection{original})
	if err != nil {
		t.Fatal(err)
	}
	if original.Inputs["count"] != int64(9007199254740993) || owned.Inputs["count"] != json.Number("9007199254740993") {
		t.Fatal("selection normalization mutated its input or rounded a number", original, owned)
	}
	owned.Inputs["nested"].(map[string]any)["items"].([]any)[0] = "changed"
	owned.Skills[0].Prefix = "changed"
	if original.Inputs["nested"].(map[string]any)["items"].([]any)[0] != "original" || original.Skills[0].Prefix != "capture" {
		t.Fatal("decoded selection retains caller-owned mutable controls")
	}
}

func TestNativeCaptureOmittedCallArgumentsMatchOrdinaryDefaults(t *testing.T) {
	for _, name := range []string{"omitted", "empty"} {
		t.Run(name, func(t *testing.T) {
			with := ""
			if name == "empty" {
				with = ", with: {}"
			}
			sources := []NativePlanSource{
				{Classification: "nonsecret", Input: AssetInput{Path: "workflows/main.yml", Mode: 0644, Data: []byte("jobs: {call: {uses: workflows/child.yml" + with + "}}\n")}},
				{Classification: "nonsecret", Input: AssetInput{Path: "workflows/child.yml", Mode: 0644, Data: []byte("on: {workflow_call: {inputs: {subject: {type: string, default: retained}}}}\njobs: {work: {steps: [{run: unused, shell: sh}]}}\n")}},
			}
			capture, err := CaptureNativePlan(t.Context(), sources)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := capture.Inspect(t.Context(), "workflows/main.yml")
			if err != nil || len(plan.calls) != 2 || len(plan.Tasks) != 0 {
				t.Fatal("valid zero-argument call did not reach its callee", plan, err)
			}
			runner := &planProjectionRunner{}
			origin := randomID()
			all, _, err := capture.executionProjection(t.Context(), "workflows/main.yml", origin, runner.controls())
			if err != nil {
				t.Fatal(err)
			}
			args, err := renderMap(all["workflows/main.yml"].Jobs["call"].With, expressionContext{})
			if err != nil || !reflect.DeepEqual(plan.calls[1].inputs, args) {
				t.Fatal("captured raw call identity differs from the actual producer", plan.calls, args, err)
			}
			resolved, err := resolveInputs(all["workflows/child.yml"].On.WorkflowCall, args, nil)
			if err != nil || resolved["subject"] != "retained" {
				t.Fatal("zero-argument call lost its actual default", resolved, err)
			}
			snap, err := snapshotFor(all, RunRequest{Inputs: args, Metadata: map[string]any{"origin_run_id": origin}, reusable: &reusableInvocation{ParentRunID: origin, JobID: "call", Iteration: 1}}, nil, 4)
			if err != nil {
				t.Fatal(err)
			}
			run := Run{ID: reusableChildID(origin, "call", 1), WorkflowRef: "workflows/child.yml"}
			if err := capture.VerifySnapshot(t.Context(), "workflows/main.yml", run, snap, runner.controls()); err != nil {
				t.Fatal("actual first-iteration call snapshot did not verify", err)
			}
		})
	}
}
