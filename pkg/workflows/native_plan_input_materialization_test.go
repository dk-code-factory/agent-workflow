package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestNativePlanInputConstructionMatchesSharedProducers(t *testing.T) {
	for _, kind := range []string{"literal", "whole-string", "interpolation", "object", "array", "nested-format", "missing-nested", "number"} {
		t.Run(kind, func(t *testing.T) {
			inputs := map[string]any{"payload": map[string]any{"a": []any{"x", true, json.Number("9007199254740993")}}}
			var value any = "literal"
			switch kind {
			case "whole-string":
				inputs["payload"] = "x"
				value = "${{ inputs.payload }}"
			case "interpolation":
				inputs["payload"] = "x"
				value = "left${{ inputs.payload }}right"
			case "object":
				value = "${{ inputs.payload }}"
			case "array":
				inputs["payload"] = []any{"x", false, json.Number("1.25")}
				value = "${{ inputs.payload }}"
			case "nested-format":
				value = "value:${{ inputs.payload }}"
			case "missing-nested":
				value = "${{ inputs.payload.absent }}"
			case "number":
				inputs["payload"] = json.Number("9007199254740993")
				value = "${{ inputs.payload }}"
			}
			want, wantErr := renderValue(value, expressionContext{Inputs: inputs})
			got, gotErr := renderNativePlanValue(value, inputs, newNativePlanInputMaterialization(t.Context()))
			if (gotErr != nil) != (wantErr != nil) || !reflect.DeepEqual(got, want) {
				t.Fatal("bounded construction changed actual rendering", got, want, gotErr, wantErr)
			}
		})
	}
}

// The fixtures use at most two64-byte substitutions or three tiny graph nodes.
// Exact costs independently account for the declared slot/value/text units;
// one fewer unit must reject before the shared clone/fmt producer returns data.
func TestNativePlanInputConstructionExactBound(t *testing.T) {
	for _, kind := range []string{"string", "object", "array", "nested-format", "default"} {
		t.Run(kind, func(t *testing.T) {
			var limit int64
			construct := func(owner *nativePlanInputMaterialization) (any, error) {
				inputs := map[string]any{"payload": map[string]any{"a": "x"}}
				value := "${{ inputs.payload }}"
				switch kind {
				case "string":
					inputs["payload"] = strings.Repeat("x", 64)
					value += "${{ inputs.payload }}"
				case "array":
					inputs["payload"] = []any{"x"}
				case "nested-format":
					inputs["payload"] = map[string]any{"a": []any{"x"}}
					value = "s:" + value
				case "default":
					out, err := owner.resolveInputs(&WorkflowCall{Inputs: map[string]Input{"payload": {Type: "object", Default: inputs["payload"]}}}, nil)
					if err != nil {
						return nil, err
					}
					return out, nil
				}
				return renderNativePlanValue(value, inputs, owner)
			}
			switch kind {
			case "string":
				limit = 554
			case "object":
				limit = 279
			case "array":
				limit = 278
			case "nested-format":
				limit = 365
			case "default":
				limit = 393
			}
			exact := newNativePlanInputMaterialization(t.Context())
			exact.remaining = limit
			positive, err := construct(exact)
			if err != nil || positive == nil || exact.remaining != 0 {
				t.Fatal("exact prospective boundary rejected", kind, positive, err, exact.remaining)
			}
			short := newNativePlanInputMaterialization(t.Context())
			short.remaining = limit - 1
			if value, err := construct(short); !errors.Is(err, errNativePlanInputMaterializationLimit) || value != nil {
				t.Fatal("one-short budget constructed derived data", kind, value, err)
			}
		})
	}
}

func TestNativePlanInputConstructionSharesOwnerAcrossContexts(t *testing.T) {
	for _, kind := range []string{"string", "object", "array", "default"} {
		t.Run(kind, func(t *testing.T) {
			payload := any(map[string]any{"a": "x"})
			cost := int64(279)
			switch kind {
			case "string":
				payload = "x"
				cost = 150
			case "array":
				payload = []any{"x"}
				cost = 278
			case "default":
				cost = 393
			}
			owner := newNativePlanInputMaterialization(t.Context())
			owner.remaining = 2 * cost
			call := &WorkflowCall{Inputs: map[string]Input{"payload": {Type: "object", Default: payload}}}
			build := func(index int) (any, error) {
				if kind == "default" {
					out, err := owner.resolveInputs(call, nil)
					if err != nil {
						return nil, err
					}
					return out, nil
				}
				input := payload
				if kind == "string" && index == 1 {
					input = "y"
				}
				return renderNativePlanValue("${{ inputs.payload }}", map[string]any{"payload": input}, owner)
			}
			first, err := build(0)
			if err != nil {
				t.Fatal(err)
			}
			second, err := build(1)
			if err != nil || owner.remaining != 0 {
				t.Fatal("fresh invocation context replaced shared allowance", err, owner.remaining)
			}
			if third, err := build(2); third != nil || !errors.Is(err, errNativePlanInputMaterializationLimit) {
				t.Fatal("third invocation reset allowance", third, err)
			}
			switch kind {
			case "string":
				if first != "x" || second != "y" {
					t.Fatal("new context borrowed another input value", first, second)
				}
			case "object":
				first.(map[string]any)["a"] = "changed"
				if second.(map[string]any)["a"] != "x" || payload.(map[string]any)["a"] != "x" {
					t.Fatal("mutable whole-object clone shared")
				}
			case "array":
				first.([]any)[0] = "changed"
				if second.([]any)[0] != "x" || payload.([]any)[0] != "x" {
					t.Fatal("mutable whole-array clone shared")
				}
			case "default":
				first.(map[string]any)["payload"].(map[string]any)["a"] = "changed"
				if second.(map[string]any)["payload"].(map[string]any)["a"] != "x" || payload.(map[string]any)["a"] != "x" {
					t.Fatal("default clone shared across invocations")
				}
			}
		})
	}
}

// Err cancels an actual context at a deterministic traversal visit, without a
// goroutine, timer, sleep or a production test-only configuration surface.
type nativePlanInputCancelContext struct {
	context.Context
	cancel       context.CancelFunc
	calls, after int
}

func (c *nativePlanInputCancelContext) Err() error {
	c.calls++
	if c.calls == c.after {
		c.cancel()
	}
	return c.Context.Err()
}
func TestNativePlanInputConstructionCancellation(t *testing.T) {
	for _, kind := range []string{"render", "clone", "default", "format", "already-canceled"} {
		t.Run(kind, func(t *testing.T) {
			base, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx := &nativePlanInputCancelContext{Context: base, cancel: cancel, after: 10}
			owner := newNativePlanInputMaterialization(ctx)
			values := make([]any, 32)
			for i := range values {
				values[i] = "x"
			}
			var got any
			var err error
			switch kind {
			case "render":
				got, err = renderValue(values, expressionContext{nativePlanInputs: owner})
			case "clone":
				visits := 0
				got, err = cloneJSONValueChecked(values, func() error {
					visits++
					if visits == 3 {
						return context.Canceled
					}
					return nil
				})
				if visits != 3 {
					t.Fatal("actual clone ignored recursive cancellation", visits)
				}
			case "default":
				var out map[string]any
				out, err = owner.resolveInputs(&WorkflowCall{Inputs: map[string]Input{"payload": {Type: "array", Default: values}}}, nil)
				if err == nil {
					got = out
				}
			case "format":
				got, err = renderNativePlanValue("value:${{ inputs.payload }}", map[string]any{"payload": values}, owner)
			case "already-canceled":
				cancel()
				got, err = renderNativePlanValue("literal", nil, owner)
			}
			if !errors.Is(err, context.Canceled) || got != nil {
				t.Fatal("canceled construction returned derived data", kind, got, err)
			}
			if kind != "clone" && kind != "already-canceled" && ctx.calls < ctx.after {
				t.Fatal("cancellation did not reach a traversal visit", ctx.calls)
			}
		})
	}
}

func TestNativePlanInputDefaultsKeepProductionSemantics(t *testing.T) {
	for _, kind := range []string{"nested", "override", "required", "unknown", "wrong-type", "nil-call", "unused-declarations"} {
		t.Run(kind, func(t *testing.T) {
			call := &WorkflowCall{Inputs: map[string]Input{"payload": {Type: "object", Default: map[string]any{"items": []any{json.Number("9007199254740993"), true}}}}}
			var supplied map[string]any
			switch kind {
			case "override":
				supplied = map[string]any{"payload": map[string]any{"actual": "supplied"}}
			case "required":
				call.Inputs["payload"] = Input{Type: "object", Required: true}
			case "unknown":
				supplied = map[string]any{"absent": "value"}
			case "wrong-type":
				supplied = map[string]any{"payload": "wrong"}
			case "nil-call":
				call = nil
				supplied = map[string]any{"payload": "ordinary"}
			case "unused-declarations":
				call = &WorkflowCall{Inputs: map[string]Input{"first": {Type: "string"}, "second": {Type: "array"}}, Secrets: map[string]Secret{"optional": {}}}
			}
			want, wantErr := resolveInputs(call, supplied, nil)
			got, gotErr := newNativePlanInputMaterialization(t.Context()).resolveInputs(call, supplied)
			if (gotErr != nil) != (wantErr != nil) || !reflect.DeepEqual(got, want) {
				t.Fatal("bounded defaults changed production admission", got, want, gotErr, wantErr)
			}
			if wantErr != nil && gotErr.Error() != wantErr.Error() {
				t.Fatal("production input diagnostic changed", gotErr, wantErr)
			}
			if kind == "unused-declarations" {
				// Three absent optional declarations cost3*64, plus64 for the empty
				// result map. A second call shares the same owner rather than resetting it.
				owner := newNativePlanInputMaterialization(t.Context())
				owner.remaining = 512
				for i := 0; i < 2; i++ {
					out, err := owner.resolveInputs(call, nil)
					if err != nil || !reflect.DeepEqual(out, want) {
						t.Fatal("valid absent declarations changed admission", out, err)
					}
				}
				if owner.remaining != 0 {
					t.Fatal("unused declarations escaped prospective work charge", owner.remaining)
				}
				if out, err := owner.resolveInputs(call, nil); out != nil || !errors.Is(err, errNativePlanInputMaterializationLimit) {
					t.Fatal("unused declarations reset request allowance", out, err)
				}
			}
		})
	}
}

func TestNativePlanCapturedInputChainsStaySupported(t *testing.T) {
	for _, kind := range []string{"string", "object", "array"} {
		t.Run(kind, func(t *testing.T) {
			initial := "x"
			forward := "'${{ inputs.payload }}${{ inputs.payload }}'"
			if kind == "object" {
				initial = "{}"
				forward = "{a: '${{ inputs.payload }}', b: '${{ inputs.payload }}'}"
			}
			if kind == "array" {
				initial = "[]"
				forward = "['${{ inputs.payload }}', '${{ inputs.payload }}']"
			}
			sources := []NativePlanSource{{Classification: "nonsecret", Input: AssetInput{Path: "workflows/reviewer.yaml", Mode: 0644, Data: []byte("name: reviewer\ndescription: Review\ninstructions: Review\n")}}}
			for i := 0; i <= 8; i++ {
				declaration := "on: {workflow_call: {inputs: {payload: {type: " + kind
				if i == 0 {
					declaration += ", default: " + initial
				} else {
					declaration += ", required: true"
				}
				declaration += "}}}}\n"
				job := "jobs: {work: {steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Review}}]}}"
				if i < 8 {
					job = fmt.Sprintf("jobs: {work: {uses: workflows/call%d.yml, with: {payload: %s}}}", i+1, forward)
				}
				sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: fmt.Sprintf("workflows/call%d.yml", i), Mode: 0644, Data: []byte(declaration + job)}})
			}
			plan, err := InspectNativePlan(t.Context(), sources, "workflows/call0.yml")
			if err != nil || plan == nil || len(plan.Tasks) != 1 || plan.Tasks[0].Reason != "" || plan.Tasks[0].Definition == nil {
				t.Fatal("small valid captured chain lost typed/default support", kind, plan, err)
			}
			// The same small parsed doubling graph must stop under one shared tiny
			// allowance before another derived graph/string can be constructed.
			files := map[string][]byte{}
			for _, source := range sources {
				files[source.Input.Path] = source.Input.Data
			}
			validation := newNativePlanValidation(t.Context())
			all, err := nativePlanClosure(t.Context(), files, "workflows/call0.yml", validation)
			if err != nil {
				t.Fatal(err)
			}
			materialization := newNativePlanMaterialization(t.Context())
			materialization.validation = validation
			materialization.inputValues.remaining = 1024
			resolved, err := materialization.inputValues.resolveInputs(all["workflows/call0.yml"].On.WorkflowCall, nil)
			if err != nil {
				t.Fatal("tiny root default failed before doubling", err)
			}
			limited, err := nativePlanOccurrences(t.Context(), all, files, "workflows/call0.yml", resolved, nil, nil, "/workspace", nil, materialization)
			if err != nil || limited == nil || len(limited.Tasks) != 1 || limited.Tasks[0].Reason != "input_materialization_limit" || limited.Tasks[0].Definition != nil || limited.Tasks[0].Output != nil {
				t.Fatal("parsed doubling chain escaped shared prospective bound", kind, limited, err)
			}
		})
	}
}

func TestNativePlanInputFanoutSharesRequestAllowance(t *testing.T) {
	for _, kind := range []string{"exact", "one-short"} {
		t.Run(kind, func(t *testing.T) {
			const entry = "workflows/main.yml"
			files := map[string][]byte{
				entry:                     []byte("jobs: {a: {uses: workflows/child.yml, with: {payload: '${{ inputs.payload }}'}}, b: {uses: workflows/child.yml, with: {payload: '${{ inputs.payload }}'}}}"),
				"workflows/child.yml":     []byte("on: {workflow_call: {inputs: {payload: {type: string, required: true}}}}\njobs: {work: {steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Review}}]}}"),
				"workflows/reviewer.yaml": []byte("name: reviewer\ndescription: Review\ninstructions: Review\n"),
			}
			validation := newNativePlanValidation(t.Context())
			all, err := nativePlanClosure(t.Context(), files, entry, validation)
			if err != nil {
				t.Fatal("invalid fanout fixture", err)
			}
			materialization := newNativePlanMaterialization(t.Context())
			materialization.validation = validation
			materialization.inputValues.remaining = 1096
			if kind == "one-short" {
				materialization.inputValues.remaining--
			}
			plan, err := nativePlanOccurrences(t.Context(), all, files, entry, map[string]any{"payload": "x"}, nil, nil, "/workspace", nil, materialization)
			if err != nil || plan == nil || len(plan.Tasks) != 2 || plan.Tasks[0].Definition == nil || plan.Tasks[0].Reason != "" {
				t.Fatal("fanout failed before bounded invocation", plan, err)
			}
			second := plan.Tasks[1]
			if kind == "exact" {
				if second.Reason != "" || second.Definition == nil || materialization.inputValues.remaining != 0 {
					t.Fatal("exact two-call allowance rejected", second, materialization.inputValues.remaining)
				}
			} else if second.Reason != "input_materialization_limit" || second.Definition != nil || second.Output != nil {
				t.Fatal("callee reset aggregate input allowance", second)
			}
		})
	}
}

func TestNativePlanCatalogSelectorSharesInputAllowance(t *testing.T) {
	for _, kind := range []string{"exact", "one-short"} {
		t.Run(kind, func(t *testing.T) {
			files := map[string][]byte{"workflows/reviewer.yaml": []byte("name: reviewer\ndescription: Review\ninstructions: Review\n")}
			step := Step{Uses: "agent/run", With: map[string]any{"agent": map[string]any{"definitions": map[string]any{"review": "reviewer.yaml"}, "select": "review"}, "prompt": "Review"}}
			w := &Workflow{}
			materialization := newNativePlanMaterialization(t.Context())
			materialization.validation = newNativePlanValidation(t.Context())
			materialization.inputValues.remaining = 140
			if kind == "one-short" {
				materialization.inputValues.remaining--
			}
			task := nativePlanTask(w, files, "workflows/main.yml", step, nil, materialization)
			if kind == "exact" {
				if task.Reason != "" || task.Definition == nil || task.CatalogSelection != "review" || materialization.inputValues.remaining != 0 {
					t.Fatal("exact catalog selector allowance rejected", task, materialization.inputValues.remaining)
				}
			} else if task.Reason != "input_materialization_limit" || task.Definition != nil || task.Output != nil || task.CatalogSelection != "" {
				t.Fatal("catalog selector bypassed shared input allowance", task)
			}
		})
	}
}
