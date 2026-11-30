package workflows

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestNativePlanRejectedDefaultsKeepLaterOccurrenceDeterministic(t *testing.T) {
	for _, tc := range []struct {
		name, first, second string
		limit               int64
	}{
		{"missing-first", "a_missing: {type: string, required: true}", "z_payload: {type: array, default: ['', '', '']}", 585},
		{"default-first", "a_payload: {type: array, default: ['', '', '']}", "z_missing: {type: string, required: true}", 1033},
		{"type-first", "a_wrong: {type: number, default: x}", "z_payload: {type: array, default: ['', '', '']}", 721},
	} {
		for _, order := range []string{"forward", "reverse"} {
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				first, second := tc.first, tc.second
				if order == "reverse" {
					first, second = second, first
				}
				const entry = "workflows/main.yml"
				work := "jobs: {work: {steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Review}}]}}"
				files := map[string][]byte{
					entry:                     []byte("jobs: {a_bad: {uses: workflows/bad.yml, with: {}}, b_good: {uses: workflows/good.yml, with: {}}}"),
					"workflows/bad.yml":       []byte("on: {workflow_call: {inputs: {" + first + ", " + second + "}}}\n" + work),
					"workflows/good.yml":      []byte("on: {workflow_call: {}}\n" + work),
					"workflows/reviewer.yaml": []byte("name: reviewer\ndescription: Review\ninstructions: Review\n"),
				}
				validation := newNativePlanValidation(t.Context())
				all, err := nativePlanClosure(t.Context(), files, entry, validation)
				if err != nil {
					t.Fatal("fixture failed before input construction", err)
				}
				owner := newNativePlanMaterialization(t.Context())
				owner.validation = validation
				owner.inputValues.remaining = tc.limit
				plan, err := nativePlanOccurrences(t.Context(), all, files, entry, nil, nil, nil, "/workspace", nil, owner)
				if err != nil || plan == nil || len(plan.Tasks) != 2 {
					t.Fatal("occurrences disappeared", plan, err)
				}
				bad, good := plan.Tasks[0], plan.Tasks[1]
				if bad.Coordinate != entry+"/jobs/a_bad" || bad.Reason != "unresolved_occurrence_inputs" || bad.Definition != nil || bad.Output != nil {
					t.Fatal("rejected callee changed fixed evidence", bad)
				}
				if !strings.Contains(good.Coordinate, "/jobs/b_good/calls/workflows/good.yml/") || good.Reason != "" || good.Definition == nil || owner.inputValues.remaining != 0 {
					t.Fatal("earlier default/error order changed later exact admission", good, owner.inputValues.remaining)
				}
			})
		}
	}
}

func TestNativePlanRootDefaultFailureOrderIsFixed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		inputs map[string]Input
		limit  int64
		want   string
	}{
		{"missing-first", map[string]Input{"a_missing": {Required: true}, "z_payload": {Type: "array", Default: []any{"", "", ""}}}, 265, "unresolved_workflow_inputs"},
		{"default-first", map[string]Input{"a_payload": {Type: "array", Default: []any{"", "", ""}}, "z_missing": {Required: true}}, 265, "input_materialization_limit"},
		{"type-first", map[string]Input{"a_wrong": {Type: "number", Default: "x"}, "z_payload": {Type: "array", Default: []any{"", "", ""}}}, 401, "unresolved_workflow_inputs"},
	} {
		for _, order := range []string{"forward", "reverse"} {
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				keys := nativePlanKeys(tc.inputs)
				if order == "reverse" {
					keys[0], keys[1] = keys[1], keys[0]
				}
				inputs := map[string]Input{}
				for _, key := range keys {
					inputs[key] = tc.inputs[key]
				}
				owner := newNativePlanInputMaterialization(t.Context())
				owner.remaining = tc.limit
				got, err := owner.resolveRootInputs(&WorkflowCall{Inputs: inputs}, nil)
				if got != nil || err == nil || err.Error() != tc.want || owner.remaining != 0 {
					t.Fatal("root reason/work depends on input insertion", got, err, owner.remaining)
				}
			})
		}
	}
}

func TestBoundedInputProducerOrdersActualFailurePoints(t *testing.T) {
	for _, name := range []string{"defaults", "unknown", "required", "type", "secrets", "render", "clone", "format"} {
		t.Run(name, func(t *testing.T) {
			check := func() error { return nil }
			var trace []string
			clone := func(value any) (any, error) { trace = append(trace, value.(string)); return value, nil }
			var err error
			switch name {
			case "defaults":
				_, err = resolveInputsWith(&WorkflowCall{Inputs: map[string]Input{"z": {Default: "z"}, "a": {Default: "a"}}}, nil, nil, clone, check)
				if err != nil || !reflect.DeepEqual(trace, []string{"a", "z"}) {
					t.Fatal("actual default producer is unordered", trace, err)
				}
			case "unknown":
				_, err = resolveInputsWith(&WorkflowCall{}, map[string]any{"z": 1, "a": 1}, nil, clone, check)
				if err == nil || err.Error() != `unknown input "a"` {
					t.Fatal("unknown-input order", err)
				}
			case "required", "type":
				call := &WorkflowCall{Inputs: map[string]Input{"z": {Required: true}, "a": {Required: true}}}
				var supplied map[string]any
				want := `required input "a" is missing`
				if name == "type" {
					supplied = map[string]any{"z": 1, "a": 1}
					want = `input "a" must have type `
				}
				_, err = resolveInputsWith(call, supplied, nil, clone, check)
				if err == nil || err.Error() != want || len(trace) != 0 {
					t.Fatal("required/type failure order", err, trace)
				}
			case "secrets":
				_, err = resolveInputsWith(&WorkflowCall{Secrets: map[string]Secret{"z": {Required: true}, "a": {Required: true}}}, nil, nil, clone, check)
				if err == nil || err.Error() != `required secret "a" is missing` {
					t.Fatal("secret failure order", err)
				}
			case "render":
				owner := newNativePlanInputMaterialization(t.Context())
				owner.remaining = 300
				_, err = renderValue(map[string]any{"z": "padding", "a": "${{ inputs.payload.field }}"}, expressionContext{Inputs: map[string]any{"payload": "scalar"}, nativePlanInputs: owner})
				if err == nil || owner.remaining != 106 {
					t.Fatal("render failure changed consumed prefix", err, owner.remaining)
				}
			case "clone":
				values := map[string]any{"z": "padding", "a": "first"}
				out, cloneErr := cloneJSONValueChecked(values, check)
				if cloneErr != nil || !JSONValuesEqual(out, values) {
					t.Fatal("ordered clone changed values", out, cloneErr)
				}
			case "format":
				remaining := 1000
				fits, plain := skillTextValueFitsChecked(map[string]any{"z": "padding", "a": []any{"first"}}, &remaining, func() bool { return true }, check)
				if !fits || !plain || remaining != 976 {
					t.Fatal("ordered formatter changed exact representation", fits, plain, remaining)
				}
			}
		})
	}
}

func TestBoundedInputKeyOrderAndCancellation(t *testing.T) {
	for _, name := range []string{"lexical", "collection-canceled", "sort-canceled", "yield-canceled", "nil-scope"} {
		t.Run(name, func(t *testing.T) {
			values := map[string]any{"d": 4, "c": 3, "b": 2, "a": 1}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			check := func() error {
				calls++
				at := map[string]int{"collection-canceled": 3, "sort-canceled": 7, "yield-canceled": 15}[name]
				if calls == at {
					cancel()
				}
				return ctx.Err()
			}
			if name == "nil-scope" {
				check = nil
			}
			var keys []string
			var gotErr error
			for key, err := range constructionKeys(values, check) {
				if err != nil {
					gotErr = err
					break
				}
				keys = append(keys, key)
			}
			if strings.HasSuffix(name, "canceled") {
				if !errors.Is(gotErr, context.Canceled) || len(keys) != 0 {
					t.Fatal("cancellation published partial order", keys, gotErr, calls)
				}
			} else if gotErr != nil || len(keys) != 4 {
				t.Fatal("key traversal lost values", keys, gotErr)
			} else if name == "lexical" && !reflect.DeepEqual(keys, []string{"a", "b", "c", "d"}) {
				t.Fatal("bounded keys are not lexical", keys)
			}
		})
	}
}
