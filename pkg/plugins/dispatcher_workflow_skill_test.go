package plugins

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

const workflowSelectedInput = "supplied_0123456789abcdef0123"

func workflowSelectedSkillFixture(t *testing.T) DispatchSessionIntent {
	t.Helper()
	i := componentDefaultSkillFixture(t)
	for _, root := range []string{i.Intent.Scope.OriginalRoot, i.Intent.DerivedRoot} {
		componentPath := filepath.Join(root, "workflows/component.yml")
		component, err := os.ReadFile(componentPath)
		if err != nil {
			t.Fatal(err)
		}
		put(t, root, "workflows/component.yml", strings.Replace(string(component), "    if: \"${{ inputs.mode == 'initial' and inputs.task_input.task.id == 'task-one' }}\"\n", "", 1))
		put(t, root, "workflows/main.yml", `on:
  workflow_call:
    inputs:
      supplied_0123456789abcdef0123: {type: skill, required: true}
      supplied_bindings: {type: object, required: true}
jobs:
  cycles:
    uses: workflows/cycle.yml
    with:
      supplied_0123456789abcdef0123: '${{ inputs.supplied_0123456789abcdef0123 }}'
      supplied_bindings: '${{ inputs.supplied_bindings }}'
`)
		put(t, root, "workflows/cycle.yml", `on:
  workflow_call:
    inputs:
      supplied_0123456789abcdef0123: {type: skill, required: true}
      supplied_bindings: {type: object, required: true}
jobs:
  original:
    uses: workflows/component.yml
    with:
      selected: '${{ inputs.supplied_0123456789abcdef0123 }}'
      claim: Original
      definition: reviewer
      subject: original task
      turns: 3
      task_input: {task: {id: task-one}}
`)
	}
	a, err := Capture(i.Intent.Scope.OriginalRoot)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Capture(i.Intent.DerivedRoot)
	if err != nil {
		t.Fatal(err)
	}
	i.Intent.Scope.OriginalDigest, i.Intent.DerivedDigest = a.Digest(), b.Digest()
	i.Intent.Inputs = map[string]any{
		workflowSelectedInput: map[string]any{"directory": filepath.Join(i.Intent.DerivedRoot, "component-skills/review")},
		"supplied_bindings":   map[string]any{"original": true},
	}
	return (DispatchWorkflowIntent{Intent: i.Intent}).BoundIntent()
}

func TestDispatchWorkflowCapturesDeclaredSelectedSkill(t *testing.T) {
	componentVerifiedBuild(t)
	i := workflowSelectedSkillFixture(t)
	before, _ := json.Marshal(i.Intent.Inputs)
	request, _, err := CaptureDispatchPlan(t.Context(), i)
	if err != nil {
		t.Fatal(err)
	}
	want := []workflows.NativePlanSkill{{Input: workflowSelectedInput, Prefix: "component-skills/review"}}
	if !reflect.DeepEqual(request.Skills, want) {
		t.Fatal("declared whole-workflow skill was not captured", request.Skills)
	}
	after, _ := json.Marshal(i.Intent.Inputs)
	if string(before) != string(after) {
		t.Fatal("source discovery changed caller inputs")
	}
	report := clirunner.InspectPlan(t.Context(), request)
	if !report.Bound || !report.Admitted || len(report.Occurrences) != 1 || report.Occurrences[0].SelectedSkill == nil || report.Occurrences[0].SelectedSkill.Identity == "" {
		t.Fatalf("forwarded selected task lacks captured controls: bound=%v pending=%v diagnostics=%v occurrences=%+v", report.Bound, report.Pending, report.Diagnostics, report.Occurrences)
	}
	pure, err := InspectDispatchPlanPure(t.Context(), i)
	if err != nil || !pure.Bound || !pure.Admitted || pure.Identity == "" {
		t.Fatal("public whole-workflow inspection refused captured selection", pure, err)
	}
	raw, _ := json.Marshal(pure)
	if strings.Contains(string(raw), i.Intent.DerivedRoot) || strings.Contains(string(raw), "PRIVATE_") {
		t.Fatal("public inspection exposed captured source or input")
	}
}

func TestDispatchWorkflowSelectedSkillRefusals(t *testing.T) {
	componentVerifiedBuild(t)
	for _, injury := range []string{"foreign", "missing", "noncanonical", "package-reference", "null", "source-changed", "input-changed", "canceled"} {
		t.Run(injury, func(t *testing.T) {
			i := workflowSelectedSkillFixture(t)
			original, err := InspectDispatchPlanPure(t.Context(), i)
			if err != nil || !original.Admitted {
				t.Fatal(original, err)
			}
			i.ExpectedPureIdentity = original.Identity
			ctx := t.Context()
			switch injury {
			case "foreign":
				i.Intent.Inputs[workflowSelectedInput] = map[string]any{"directory": filepath.Join(t.TempDir(), "never-open")}
			case "missing":
				i.Intent.Inputs[workflowSelectedInput] = map[string]any{"directory": filepath.Join(i.Intent.DerivedRoot, "component-skills/missing")}
			case "noncanonical":
				i.Intent.Inputs[workflowSelectedInput] = map[string]any{"directory": i.Intent.DerivedRoot + "/component-skills/../component-skills/review"}
			case "package-reference":
				i.Intent.Inputs[workflowSelectedInput] = map[string]any{"package": map[string]any{"name": "foreign", "skill": "review"}}
			case "null":
				i.Intent.Inputs[workflowSelectedInput] = nil
			case "source-changed":
				put(t, i.Intent.DerivedRoot, "component-skills/review/note.txt", "changed original resource")
			case "input-changed":
				i.Intent.Inputs["supplied_bindings"] = map[string]any{"changed": true}
			case "canceled":
				bounded, cancel := context.WithCancel(ctx)
				cancel()
				ctx = bounded
			}
			if out, err := InspectDispatchPlanPure(ctx, i); err == nil {
				t.Fatal("changed source/input obtained retained public identity", out)
			}
			// Without a prior identity, invalid selections must still fail the
			// original full evaluator; they cannot become ordinary task starts.
			if injury != "input-changed" {
				i.ExpectedPureIdentity = ""
				out, err := InspectDispatchPlanPure(ctx, i)
				if err == nil && (out.Admitted || out.Bound) {
					t.Fatal("invalid selected source became a bound workflow", out)
				}
			}
		})
	}
}

func TestDispatchWorkflowUnusedSkillCannotReadOutsideCapture(t *testing.T) {
	componentVerifiedBuild(t)
	i := workflowSelectedSkillFixture(t)
	for _, root := range []string{i.Intent.Scope.OriginalRoot, i.Intent.DerivedRoot} {
		p := filepath.Join(root, "workflows/main.yml")
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		put(t, root, "workflows/main.yml", strings.Replace(string(raw), "      supplied_bindings:", "      unused: {type: skill}\n      supplied_bindings:", 1))
	}
	a, _ := Capture(i.Intent.Scope.OriginalRoot)
	b, _ := Capture(i.Intent.DerivedRoot)
	i.Intent.Scope.OriginalDigest, i.Intent.DerivedDigest = a.Digest(), b.Digest()
	i.Intent.Inputs["unused"] = map[string]any{"directory": filepath.Join(t.TempDir(), "never-read")}
	request, _, err := CaptureDispatchPlan(t.Context(), i)
	if err != nil || len(request.Skills) != 1 || request.Skills[0].Input != workflowSelectedInput {
		t.Fatal("unused foreign sibling gained a source mapping", request.Skills, err)
	}
	report := clirunner.InspectPlan(t.Context(), request)
	if !report.Admitted || len(report.Occurrences) != 1 || report.Occurrences[0].SelectedSkill == nil {
		t.Fatal("unused foreign reference changed selected sibling", report.Diagnostics)
	}
}

func TestDispatchWorkflowUnusedInvalidSkillHasNoGlobalFailure(t *testing.T) {
	componentVerifiedBuild(t)
	i := workflowSelectedSkillFixture(t)
	for _, root := range []string{i.Intent.Scope.OriginalRoot, i.Intent.DerivedRoot} {
		p := filepath.Join(root, "workflows/main.yml")
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		put(t, root, "workflows/main.yml", strings.Replace(string(raw), "      supplied_bindings:", "      unused: {type: skill}\n      supplied_bindings:", 1))
		put(t, root, "component-skills/unused/SKILL.md", "Invalid unused metadata")
	}
	a, _ := Capture(i.Intent.Scope.OriginalRoot)
	b, _ := Capture(i.Intent.DerivedRoot)
	i.Intent.Scope.OriginalDigest, i.Intent.DerivedDigest = a.Digest(), b.Digest()
	i.Intent.Inputs["unused"] = map[string]any{"directory": filepath.Join(i.Intent.DerivedRoot, "component-skills/unused")}
	request, _, err := CaptureDispatchPlan(t.Context(), i)
	if err != nil || len(request.Skills) != 1 || request.Skills[0].Input != workflowSelectedInput {
		t.Fatal("unused invalid entry gained a source mapping", request.Skills, err)
	}
	if report := clirunner.InspectPlan(t.Context(), request); !report.Admitted {
		t.Fatal("unused invalid metadata changed selected task", report.Diagnostics)
	}
	// Selecting that same invalid capture must still be refused by the unchanged
	// evaluator; discovery never substitutes a nil-skill ordinary task.
	i.Intent.Inputs[workflowSelectedInput] = i.Intent.Inputs["unused"]
	if out, err := InspectDispatchPlanPure(t.Context(), i); err == nil && out.Bound {
		t.Fatal("selected invalid metadata became ordinary execution", out)
	}
}
