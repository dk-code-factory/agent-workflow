package clirunner

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func retainedComponentFixture(t *testing.T, edits ...func(*PlanAdmissionRequest)) (*Runner, *workflows.NativePlanExecution, workflows.HelperComponentSelection) {
	t.Helper()
	requireRecordedBoundEngine(t)
	request := nativePlanFixture()
	request.InputsClassification = "nonsecret"
	request.Envelope = &workflows.NativePlanEnvelope{Version: 1}
	request.Inputs = map[string]any{"mode": "initial", "turns": json.Number("3"), "prompt": "Original assignment", "task_input": map[string]any{"exact": json.Number("9007199254740993")}}
	replacePlanSource(&request, request.Workflow, func(string) string {
		return `
on:
  workflow_call:
    inputs:
      mode: {type: string, default: initial}
      turns: {type: number, default: 3}
      prompt: {type: string}
      task_input: {type: object}
jobs:
  review:
    if: ${{ inputs.mode == 'initial' }}
    steps:
    - id: inspect
      uses: agent/run
      with:
        agent: reviewer.yaml
        turns: ${{ inputs.turns }}
        prompt: ${{ inputs.prompt }}
        input: ${{ inputs.task_input }}
`
	})
	addPlanSource(&request, "workflows/foreign.yml", "jobs: {work: {steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Foreign}}]}}")
	for _, edit := range edits {
		edit(&request)
	}
	report := InspectPlan(t.Context(), request)
	if !report.Bound {
		t.Fatal(report)
	}
	bound, err := BindNativePlan(t.Context(), request, report.Identity)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NativePlanRunner(t.Context(), bound)
	if err != nil {
		t.Fatal(err)
	}
	return runner, bound, workflows.HelperComponentSelection{Workflow: request.Workflow, Job: "review", Step: 1, Classification: "nonsecret", Inputs: request.Inputs}
}

func TestRetainedComponentActualEngineControlsAndOriginalGuard(t *testing.T) {
	runner, bound, selected := retainedComponentFixture(t)
	got, err := runner.InspectNativePlanComponentControls(t.Context(), bound.Capture, bound.Engine, selected)
	if err != nil || got.Status != "controls_admitted" || got.SelectedRole != "reader" || got.EffectiveControls.Model != "reader-model" || got.EffectiveControls.Turns != 3 || got.Scoped == nil || got.Scoped.Status != "admitted" || got.Scoped.SkillStatus != "none" || len(got.DefinitionSHA256) != 64 || len(got.OutputDigest) != 64 {
		t.Fatalf("actual retained controls: %+v %v", got, err)
	}
	before := got.Scoped.Identity
	for _, variant := range []string{"assignment", "turns", "inactive", "invalid-input", "foreign"} {
		t.Run(variant, func(t *testing.T) {
			query := selected
			query.Inputs = map[string]any{"mode": "initial", "turns": json.Number("3"), "prompt": "Original assignment", "task_input": map[string]any{"exact": json.Number("9007199254740993")}}
			switch variant {
			case "assignment":
				query.Inputs["prompt"] = "A different complete application assignment"
			case "turns":
				query.Inputs["turns"] = json.Number("4")
			case "inactive":
				query.Inputs["mode"] = "retry"
			case "invalid-input":
				query.Inputs["mode"] = nil
			case "foreign":
				query.Workflow = "workflows/foreign.yml"
			}
			got, err := runner.InspectNativePlanComponentControls(t.Context(), bound.Capture, bound.Engine, query)
			if err != nil {
				t.Fatal(err)
			}
			switch variant {
			case "assignment":
				if got.Status != "controls_admitted" || got.Scoped.Identity != before {
					t.Fatal("assignment was incorrectly promoted into scoped runtime controls", got)
				}
			case "turns":
				if got.Status != "controls_admitted" || got.Scoped.Identity == before || got.EffectiveControls.Turns != 4 {
					t.Fatal("concrete turn control did not resolve", got)
				}
			case "inactive":
				if got.Status != "inactive" || got.Scoped != nil {
					t.Fatal("original guard was bypassed", got)
				}
			case "invalid-input":
				if got.Status != "unsupported" || got.Reason != "unresolved_workflow_inputs" || got.Scoped != nil {
					t.Fatal("invalid control input acquired evidence", got)
				}
			case "foreign":
				if got.Status != "unsupported" || got.Reason != "foreign_component" || got.Scoped != nil {
					t.Fatal("unreachable source was inspected", got)
				}
			}
		})
	}
}

func TestRetainedComponentRejectsChangedEngineRecordSources(t *testing.T) {
	for _, variant := range []string{"engine", "record", "sources", "classification"} {
		t.Run(variant, func(t *testing.T) {
			runner, bound, query := retainedComponentFixture(t)
			switch variant {
			case "engine":
				runner.Workspace = "/different-actual-engine-workspace"
			case "record":
				bound.Engine = json.RawMessage(`{}`)
			case "classification":
				query.Classification = "secret"
			case "sources":
				record := bound.Capture.Record()
				for i := range record.Sources {
					if record.Sources[i].Input.Path == query.Workflow {
						record.Sources[i].Input.Data = append(record.Sources[i].Input.Data, []byte("\n# substituted captured workflow\n")...)
					}
				}
				var err error
				bound.Capture, err = workflows.CaptureNativePlan(t.Context(), record.Sources, record.Selection)
				if err != nil {
					t.Fatal(err)
				}
			}
			got, err := runner.InspectNativePlanComponentControls(t.Context(), bound.Capture, bound.Engine, query)
			if err == nil || got != nil {
				t.Fatal("unverified component accepted", got, err)
			}
		})
	}
}

func TestRetainedComponentRejectsValidCapturedSkillSelector(t *testing.T) {
	requireRecordedBoundEngine(t)
	request := selectedSkillPlanFixture()
	report := InspectPlan(t.Context(), request)
	if !report.Admitted {
		t.Fatal(report)
	}
	bound, err := BindNativePlan(t.Context(), request, report.Identity)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NativePlanRunner(t.Context(), bound)
	if err != nil {
		t.Fatal(err)
	}
	selected := workflows.HelperComponentSelection{Workflow: request.Workflow, Job: "review", Step: 1, Classification: "nonsecret", Inputs: request.Inputs}
	got, err := runner.InspectNativePlanComponentControls(t.Context(), bound.Capture, bound.Engine, selected)
	if err == nil || !strings.Contains(err.Error(), "helper_component_skills_unsupported") || got != nil {
		t.Fatal("baseline accepted selected skill", got, err)
	}
}

func TestRetainedComponentHoldsUnresolvedOriginalGuard(t *testing.T) {
	runner, bound, query := retainedComponentFixture(t, func(request *PlanAdmissionRequest) {
		request.Inputs["mode"] = map[string]any{"enabled": true}
		replacePlanSource(request, request.Workflow, func(source string) string {
			source = strings.Replace(source, "mode: {type: string, default: initial}", "mode: {type: object}", 1)
			return strings.Replace(source, "inputs.mode == 'initial'", "inputs.mode.enabled", 1)
		})
	})
	query.Inputs = map[string]any{"mode": map[string]any{}, "turns": json.Number("3")}
	got, err := runner.InspectNativePlanComponentControls(t.Context(), bound.Capture, bound.Engine, query)
	if err != nil || got.Status != "pending" || got.Reason != "unresolved_component_guard" || got.Scoped != nil {
		t.Fatal("missing original guard field acquired controls", got, err)
	}
}
