package clirunner

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

type selectedComponentReader interface {
	InspectNativePlanSelectedComponentControls(context.Context, *workflows.NativePlanCapture, json.RawMessage, workflows.HelperComponentSelection) (*workflows.NativeComponentControls, error)
}

func selectedComponentFixture(t *testing.T, sibling bool) (selectedComponentReader, *Runner, *workflows.NativePlanExecution, workflows.HelperComponentSelection, PlanAdmissionRequest) {
	t.Helper()
	reader, ok := any(&Runner{}).(selectedComponentReader)
	if !ok {
		t.Fatal("authenticated selected component inspector is unavailable")
	}
	_ = reader
	requireRecordedBoundEngine(t)
	request := selectedSkillPlanFixture()
	if sibling {
		replacePlanSource(&request, request.Workflow, func(s string) string {
			return strings.Replace(s, "steps: [", "steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Independent}}, ", 1)
		})
	}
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
	step := 1
	if sibling {
		step = 2
	}
	query := workflows.HelperComponentSelection{Workflow: request.Workflow, Job: "review", Step: step, Classification: "nonsecret", Inputs: request.Inputs}
	return any(runner).(selectedComponentReader), runner, bound, query, request
}

func TestRetainedSelectedComponentActualConfiguredControls(t *testing.T) {
	reader, runner, bound, query, request := selectedComponentFixture(t, false)
	got, err := reader.InspectNativePlanSelectedComponentControls(t.Context(), bound.Capture, bound.Engine, query)
	if err != nil || got == nil {
		t.Fatal(got, err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err = json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	skill, ok := result["selected_skill"].(map[string]any)
	if got.Status != "controls_admitted" || !ok || skill["identity"] == "" || skill["profile"] != claudeSkillProfile || got.Scoped == nil || got.Scoped.Status != "admitted" || got.Scoped.SkillStatus != "admitted" || got.Scoped.SkillIdentity == "" || got.EffectiveControls.Model != "reader-model" || len(got.DefinitionSHA256) != 64 || len(got.DefinitionDigest) != 64 || len(got.OutputDigest) != 64 {
		t.Fatal(string(raw))
	}
	expected := InspectComponentControls(t.Context(), request, workflows.NativeComponentSelection{Workflow: query.Workflow, Job: query.Job, Step: query.Step, Classification: query.Classification, Inputs: query.Inputs, Skills: request.Skills})
	want, _ := json.Marshal(expected.Occurrences[0].SelectedSkill)
	actual, _ := json.Marshal(skill)
	var expectedFields map[string]any
	_ = json.Unmarshal(want, &expectedFields)
	if !reflect.DeepEqual(expectedFields, skill) {
		t.Fatalf("selected controls differ from configured inspector: %s != %s", actual, want)
	}
	if strings.Contains(string(raw), "the captured proposal") || strings.Contains(string(raw), "Read note.txt") || strings.Contains(string(raw), "/captured/review") {
		t.Fatal("selected controls leaked source or task text", string(raw))
	}
	if value, err := runner.InspectNativePlanComponentControls(t.Context(), bound.Capture, bound.Engine, query); err == nil || value != nil {
		t.Fatal("baseline accepted selected skill", value, err)
	}
}

func TestRetainedSelectedComponentRejectsSourceRemapAndEngineDrift(t *testing.T) {
	for _, injury := range []string{"directory", "capture", "engine", "classification", "canceled", "missing"} {
		t.Run(injury, func(t *testing.T) {
			reader, runner, bound, query, _ := selectedComponentFixture(t, false)
			var own map[string]any
			raw, _ := json.Marshal(query.Inputs)
			_ = json.Unmarshal(raw, &own)
			query.Inputs = own
			ctx := t.Context()
			switch injury {
			case "directory":
				query.Inputs["selected"] = map[string]any{"directory": "/foreign/skill"}
			case "missing":
				delete(query.Inputs, "selected")
			case "capture":
				bound.Engine = json.RawMessage(`{}`)
			case "engine":
				runner.Workspace = "/foreign/runtime"
			case "classification":
				query.Classification = "secret"
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			got, err := reader.InspectNativePlanSelectedComponentControls(ctx, bound.Capture, bound.Engine, query)
			if err == nil && got != nil && got.Status == "controls_admitted" {
				t.Fatal("unverified selected controls admitted", got, err)
			}
		})
	}
}

func TestRetainedSelectedComponentKeepsOrdinarySiblingStrict(t *testing.T) {
	reader, runner, bound, query, _ := selectedComponentFixture(t, true)
	original, err := reader.InspectNativePlanSelectedComponentControls(t.Context(), bound.Capture, bound.Engine, query)
	if err != nil || original.Status != "controls_admitted" {
		t.Fatal(original, err)
	}
	query.Step = 1
	baseline, err := runner.InspectNativePlanComponentControls(t.Context(), bound.Capture, bound.Engine, query)
	if err != nil || baseline.Status != "controls_admitted" || baseline.Scoped.SkillStatus != "none" {
		t.Fatal(baseline, err)
	}
	got, err := reader.InspectNativePlanSelectedComponentControls(t.Context(), bound.Capture, bound.Engine, query)
	if err == nil && got != nil && got.Status == "controls_admitted" {
		t.Fatal("ordinary sibling borrowed selected controls", got)
	}
}
