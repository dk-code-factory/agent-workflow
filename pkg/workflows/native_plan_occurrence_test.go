package workflows

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestNativePlanOccurrenceInputRenderingAgreesWithProduction(t *testing.T) {
	inputs := map[string]any{"object": map[string]any{"integer": json.Number("9007199254740993"), "enabled": true}, "name": "review", "number": json.Number("1.25")}
	values := map[string]any{"object": "${{ inputs.object }}", "field": "${{ inputs.object.integer }}", "text": "Inspect ${{ inputs.name }}", "number": "${{ inputs.number }}", "list": []any{"${{ inputs.name }}", false}}
	expected, err := renderMap(values, expressionContext{Inputs: inputs})
	if err != nil {
		t.Fatal(err)
	}
	actual, err := renderNativePlanValue(values, inputs)
	if err != nil || !reflect.DeepEqual(expected, actual) {
		t.Fatal("restricted input boundary changed production rendering", expected, actual, err)
	}
	for _, invalid := range []any{"${{ inputs.absent }}", "${{ secrets.TOKEN }}", "${{ needs.previous.outputs.name }}", "${{ item.name }}", "${{ inputs.name == 'review' }}"} {
		if _, err := renderNativePlanValue(invalid, inputs); err == nil {
			t.Fatal("unresolved or state expression admitted", invalid)
		}
	}
}

func TestNativePlanForwardedSkillFiltersUnavailableResourcesAndAmbiguity(t *testing.T) {
	makeSource := func(name, resource string) *SkillSource {
		t.Helper()
		entry := "skills/" + name + "/SKILL.md"
		source, err := NewSkillSource(name, entry, strings.Repeat("a", 64), []AssetInput{{Path: entry, Mode: 0644, Data: []byte("---\nname: " + name + "\ndescription: Inspect\n---\nInstructions\n")}, {Path: "skills/" + name + "/" + resource, Mode: 0644, Data: []byte("Resource")}})
		if err != nil {
			t.Fatal(err)
		}
		return source
	}
	selection := map[string]any{"input": "forwarded", "resources": []any{"selected.txt"}, "evidence": map[string]any{"invocation": "required"}}
	step := Step{With: map[string]any{"skill": selection}}
	entryInputs := map[string]any{"first": map[string]any{"directory": "/first"}, "second": map[string]any{"directory": "/second"}}
	sources := map[string]*SkillSource{"first": makeSource("first", "selected.txt"), "second": makeSource("second", "other.txt")}
	forwarded := map[string]any{"forwarded": entryInputs["first"]}
	actual, err := nativePlanForwardedSkill(t.Context(), step, forwarded, entryInputs, sources)
	if err != nil || actual["forwarded"] != sources["first"] {
		t.Fatal("unused unavailable resource poisoned exact selected source", actual, err)
	}
	forwarded["forwarded"] = entryInputs["second"]
	if _, err := nativePlanForwardedSkill(t.Context(), step, forwarded, entryInputs, sources); err == nil {
		t.Fatal("source without selected resource admitted")
	}
	sources["second"] = makeSource("second", "selected.txt")
	entryInputs["second"] = entryInputs["first"]
	forwarded["forwarded"] = entryInputs["first"]
	if _, err := nativePlanForwardedSkill(t.Context(), step, forwarded, entryInputs, sources); err == nil || err.Error() != "ambiguous_skill_input" {
		t.Fatal("different captured bindings shared an entry identity", err)
	}
}

func TestNativePlanCalleeScopeAndAggregateAllowances(t *testing.T) {
	for _, control := range []string{"validation-scope", "named-weight-scope", "validation-budget", "key-budget", "canceled"} {
		t.Run(control, func(t *testing.T) {
			first := &Workflow{Schemas: map[string]map[string]any{"Review": {"type": "string", "pattern": "^a+$"}}}
			second := &Workflow{Schemas: map[string]map[string]any{"Review": {"type": "string", "pattern": "^b+$"}}}
			step := Step{Uses: "agent/run", With: map[string]any{"output": map[string]any{"format": "json", "schema": "Review", "repair-attempts": 0}}}
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			validation := newNativePlanValidation(ctx)
			cost, reason := validation.materialization.outputWeight(first, step.With["output"])
			if reason != "" || cost <= 0 {
				t.Fatal("invalid small allowance fixture", cost, reason)
			}
			if control == "validation-budget" {
				validation.remaining = cost
			}
			if control == "key-budget" {
				key, err := nativePlanOutputValidationKey(step)
				if err != nil {
					t.Fatal(err)
				}
				validation.keyRemaining = int64(len(key))
			}
			if err := validation.step(first, step); err != nil || !validation.allowed(first, step) {
				t.Fatal("first callee was not validated", err)
			}
			switch control {
			case "validation-scope":
				second.Schemas["Review"]["type"] = "invalid"
				if err := validation.step(second, step); err == nil || validation.allowed(second, step) {
					t.Fatal("callee borrowed validation of another Review schema", err)
				}
			case "named-weight-scope":
				second.Schemas["Review"]["pattern"] = "(?:" + strings.Repeat("a", 256) + "){1000}"
				if _, reason := validation.materialization.outputWeight(second, step.With["output"]); reason != "output_materialization_limit" {
					t.Fatal("callee borrowed another named schema's small weight", reason)
				}
			case "validation-budget", "key-budget":
				if err := validation.step(second, step); err != nil || validation.allowed(second, step) {
					t.Fatal("new callee reset the aggregate allowance", err)
				}
				if err := validation.step(second, Step{}); err != nil || !validation.allowed(second, Step{}) {
					t.Fatal("independent no-output control was rejected", err)
				}
			case "canceled":
				if err := validation.step(second, step); err != nil {
					t.Fatal(err)
				}
				cancel()
				if err := validation.step(second, step); err != context.Canceled {
					t.Fatal("cached callee ignored cancellation", err)
				}
			}
		})
	}
}
