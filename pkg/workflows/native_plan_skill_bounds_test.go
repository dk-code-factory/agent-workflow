package workflows

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestNativePlanSelectionBoundsAllHeaderText(t *testing.T) {
	for _, variant := range []string{"default", "empty-inputs", "unused-classification", "classification-size", "classification-escaping", "combined-header-size"} {
		t.Run(variant, func(t *testing.T) {
			selection := NativePlanSelection{Workspace: "/workspace"}
			switch variant {
			case "empty-inputs":
				selection.Classification = "nonsecret"
				selection.Inputs = map[string]any{}
			case "unused-classification":
				selection.Classification = "caller annotation"
			case "classification-size":
				selection.Classification = strings.Repeat("<", (1<<20)+1)
			case "classification-escaping":
				selection.Classification = strings.Repeat("<", (1<<20)/6+1)
			case "combined-header-size":
				selection.Classification = strings.Repeat("c", 1<<19)
				selection.Workspace = strings.Repeat("w", 1<<19)
			}
			got, err := nativePlanSelection([]NativePlanSelection{selection})
			if strings.HasSuffix(variant, "size") || variant == "classification-escaping" {
				if err == nil || err.Error() != "invalid_input_selection" {
					t.Fatal("oversized header was not rejected", err)
				}
			} else if err != nil || got.Classification != selection.Classification || got.Workspace != selection.Workspace {
				t.Fatal("supported no-capture selection changed", got, err)
			}
		})
	}
}

type skillTextFormatObserver struct{ calls *int }

func (observer skillTextFormatObserver) String() string {
	(*observer.calls)++
	return "observed"
}

func TestSkillTextPreflightsExpansionBeforeRendering(t *testing.T) {
	calls := 0
	ec := expressionContext{Inputs: map[string]any{
		"subject": strings.Repeat("x", 33<<10),
		"later":   skillTextFormatObserver{calls: &calls},
	}}
	// The old code renders 66 KiB of subject text plus the small observer.
	// The observer distinguishes rejection before rendering from discarding it.
	value := "${{ inputs.subject }}${{ inputs.subject }}${{ inputs.later }}"
	if _, err := admitSkillText(value, ec); err == nil || err.Error() != "skill control exceeds 64 KiB" || calls != 0 {
		t.Fatal("expansion reached rendering before its bound", calls, err)
	}
}

func TestSkillTextPreservesRendererSemantics(t *testing.T) {
	boundary := strings.Repeat("x", 64<<10)
	inputs := map[string]any{
		"subject":    boundary,
		"short":      "value",
		"inner":      boundary[:len(boundary)-2],
		"object":     map[string]any{"name": "nested", "items": []any{json.Number("12"), true, nil}},
		"array":      []any{"a", false, nil},
		"number":     json.Number("9007199254740993"),
		"unresolved": "${{ inputs.short }}",
	}
	for _, tc := range []struct {
		name      string
		value     string
		literal   bool
		want      string
		wantError string
	}{
		{"ordinary-boundary", boundary, false, boundary, ""},
		{"ordinary-over", boundary + "x", false, "", "skill control exceeds 64 KiB"},
		{"whole-boundary", " \t${{ inputs.subject }}\n", false, boundary, ""},
		{"embedded-boundary", "[${{ inputs.inner }}]", false, "[" + boundary[:len(boundary)-2] + "]", ""},
		{"embedded-over", "x${{ inputs.subject }}", false, "", "skill control exceeds 64 KiB"},
		{"property", "${{ inputs.object.name }}", false, "nested", ""},
		{"embedded-object", "before ${{ inputs.object }} after", false, "before map[items:[12 true <nil>] name:nested] after", ""},
		{"embedded-array", "a ${{ inputs.array }} z", false, "a [a false <nil>] z", ""},
		{"embedded-number", "n=${{ inputs.number }}", false, "n=9007199254740993", ""},
		{"missing-property", "p=${{ inputs.object.absent }}", false, "p=<nil>", ""},
		{"whole-object", "${{ inputs.object }}", false, "", "skill control must resolve to a string"},
		{"whole-missing-property", "${{ inputs.object.absent }}", false, "", "skill control must resolve to a string"},
		{"missing-input", "${{ inputs.absent }}", false, "", "skill control references missing admitted input absent"},
		{"non-object-property", "${{ inputs.short.name }}", false, "", "cannot access \"name\" on non-object"},
		{"unresolved-result", "${{ inputs.unresolved }}", false, "", "unresolved skill control expression"},
		{"literal", "${{ inputs.short }}", true, "", "unresolved skill control expression"},
		{"literal-ordinary", "ordinary", true, "ordinary", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := admitSkillText(tc.value, expressionContext{Inputs: inputs, Literal: tc.literal})
			if tc.wantError != "" {
				if err == nil || err.Error() != tc.wantError {
					t.Fatal("changed rejection semantics", err)
				}
			} else if err != nil || got != tc.want {
				t.Fatal("changed rendering semantics", len(got), err)
			}
		})
	}
}

func TestSkillTextValuePreflightCountsExactFormatting(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
	}{
		{"string", "a < b"},
		{"number", json.Number("1e100")},
		{"nil", nil},
		{"boolean", true},
		{"float", 1.25},
		{"integer", int64(-42)},
		{"empty-map", map[string]any{}},
		{"empty-array", []any{}},
		{"nested", map[string]any{"z": []any{"", nil, false}, "a": map[string]any{"key": "value"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := fmt.Sprint(tc.value)
			remaining := len(want)
			if fits, plain := skillTextValueFits(tc.value, &remaining); !fits || !plain || remaining != 0 {
				t.Fatal("formatting boundary was not counted exactly", want, remaining, fits, plain)
			}
			remaining = len(want) - 1
			if fits, plain := skillTextValueFits(tc.value, &remaining); fits || !plain || remaining < 0 {
				t.Fatal("formatting overflow was not bounded", remaining, fits, plain)
			}
		})
	}
}

func TestSkillTextOpaqueValuesFormatOnce(t *testing.T) {
	calls := 0
	ec := expressionContext{Inputs: map[string]any{"value": skillTextFormatObserver{calls: &calls}}}
	got, err := admitSkillText("before ${{ inputs.value }} after", ec)
	if err != nil || got != "before observed after" || calls != 1 {
		t.Fatal("preflight changed opaque runtime formatting", got, calls, err)
	}
}

func TestSkillTextBoundsSharedInvocationControls(t *testing.T) {
	for _, control := range []string{"arguments", "model", "workspace", "child-prompt", "child-description"} {
		t.Run(control, func(t *testing.T) {
			text := "${{ inputs.subject }}${{ inputs.subject }}"
			ec := expressionContext{Inputs: map[string]any{"subject": strings.Repeat("x", 33<<10)}}
			step := Step{Definition: &AgentDefinition{Model: "fixture"}, With: map[string]any{}}
			selection := &SkillSelection{}
			switch control {
			case "arguments":
				selection.Arguments = text
			case "model":
				step.With["model"] = text
			case "workspace":
				step.With["workspace"] = text
			case "child-prompt", "child-description":
				foreground := false
				selection.Children = []SkillChildSelection{{Name: "reader", Prompt: "Read", Description: "Review", Model: "inherit", Tools: []string{"Read"}, Resources: []string{"note.txt"}, MaxTurns: 2, MaxCalls: 1, Background: &foreground}}
				selection.Evidence.Children = []string{"reader"}
				if control == "child-prompt" {
					selection.Children[0].Prompt = text
				} else {
					selection.Children[0].Description = text
				}
			}
			contractCalls, workspaceCalls := 0, 0
			plan, err := buildSkillInvocationWithContract(step, &SkillBinding{}, selection, ec, func() (string, error) {
				workspaceCalls++
				return skillInvocationWorkspace("/workspace", step, ec)
			}, func() (*AgentOutputContract, error) { contractCalls++; return nil, nil })
			wantCalls := 1
			if control == "arguments" || control == "model" {
				wantCalls = 0
			}
			if plan != nil || err == nil || err.Error() != "skill control exceeds 64 KiB" || contractCalls != wantCalls || workspaceCalls != wantCalls {
				t.Fatal("shared text sink bypassed bound or changed construction order", plan, err, contractCalls, workspaceCalls)
			}
		})
	}
}

func TestSkillTextSharedControlsStayIndependent(t *testing.T) {
	foreground := false
	ec := expressionContext{Inputs: map[string]any{"controls": map[string]any{
		"arguments": "review proposal", "model": "selected-model", "workspace": "nested", "prompt": "read note", "description": "inspect resource",
	}}}
	step := Step{Definition: &AgentDefinition{Model: "default-model"}, With: map[string]any{"model": "${{ inputs.controls.model }}", "workspace": "${{ inputs.controls.workspace }}"}}
	selection := &SkillSelection{Arguments: "${{ inputs.controls.arguments }}", Resources: []string{"note.txt"}, Children: []SkillChildSelection{{Name: "reader", Prompt: "${{ inputs.controls.prompt }}", Description: "${{ inputs.controls.description }}", Model: "inherit", Tools: []string{"Read"}, Resources: []string{"note.txt"}, MaxTurns: 2, MaxCalls: 1, Background: &foreground}}}
	selection.Evidence.Children = []string{"reader"}
	binding := &SkillBinding{Entry: "skills/probe/SKILL.md", Assets: &AssetBundle{Entries: []AssetEntry{{Path: "skills/probe/note.txt", Kind: "file"}}}}
	plan, err := buildSkillInvocationWithContract(step, binding, selection, ec, func() (string, error) { return skillInvocationWorkspace("/workspace", step, ec) }, func() (*AgentOutputContract, error) { return nil, nil })
	if err != nil || plan.Arguments != "review proposal" || plan.Model != "selected-model" || plan.Workspace != "/workspace/nested" || len(plan.Children) != 1 || plan.Children[0].Prompt != "read note" || plan.Children[0].Description != "inspect resource" || plan.Children[0].Model != "selected-model" {
		t.Fatal("shared controls lost independent input/property rendering", plan, err)
	}
	if selection.Arguments != "${{ inputs.controls.arguments }}" || selection.Children[0].Prompt != "${{ inputs.controls.prompt }}" {
		t.Fatal("rendering mutated authored controls", selection)
	}
}
