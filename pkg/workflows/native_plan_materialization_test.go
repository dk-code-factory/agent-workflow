package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unsafe"
)

func nativePlanCapturedSources(workflow, definition string) []NativePlanSource {
	return []NativePlanSource{
		{Classification: "nonsecret", Input: AssetInput{Path: "workflows/main.yml", Mode: 0644, Data: []byte(workflow)}},
		{Classification: "nonsecret", Input: AssetInput{Path: "workflows/reviewer/agent.yaml", Mode: 0644, Data: []byte(definition)}},
	}
}

func TestNativePlanReusesDefinitionStorageAndOwnsOccurrences(t *testing.T) {
	definition := "name: reviewer\ndescription: Review changes\nmodel: source-model\ntool-policy: read-only\ninstructions: " + strings.Repeat("x", 64<<10) + "\n"
	var steps []string
	for i := 0; i < 16; i++ {
		ref := "reviewer"
		if i%2 != 0 {
			ref = "reviewer/agent.yaml"
		}
		steps = append(steps, fmt.Sprintf("{uses: agent/run, with: {agent: %s, prompt: Review-%d, model: model-%d, workspace: work-%d, turns: %d, output: {format: json, schema: Review, repair-attempts: %d}}}", ref, i, i, i, i+1, i%2))
	}
	workflow := "schemas: {Review: {type: object, properties: {label: {type: string, pattern: '^a+$'}}}}\njobs: {review: {steps: [" + strings.Join(steps, ",") + "]}}"
	plan, err := InspectNativePlan(t.Context(), nativePlanCapturedSources(workflow, definition), "workflows/main.yml")
	if err != nil || len(plan.Tasks) != len(steps) {
		t.Fatal("repeated parsed definitions were not retained", err)
	}
	first := plan.Tasks[0]
	coordinates := map[string]bool{}
	for i, task := range plan.Tasks {
		if task.Reason != "" || task.Definition == nil || task.Output == nil || coordinates[task.Coordinate] || task.Model != fmt.Sprintf("model-%d", i) || task.Workspace != fmt.Sprintf("work-%d", i) || task.Turns != i+1 || task.Output.RepairAttempts != i%2 {
			t.Fatal("occurrence-specific controls changed", i, task)
		}
		coordinates[task.Coordinate] = true
		if task.Definition.Bytes != definition || task.Definition.Source != "workflows/reviewer/agent.yaml" || task.Definition.NativePolicy != nil || unsafe.StringData(task.Definition.Bytes) != unsafe.StringData(first.Definition.Bytes) || unsafe.StringData(task.Definition.DeveloperInstructions) != unsafe.StringData(first.Definition.DeveloperInstructions) {
			t.Fatal("definition source or parsed instruction storage was rematerialized", i)
		}
		if i > 0 && (task.Definition == first.Definition || task.Output == first.Output) {
			t.Fatal("mutable occurrence structs were shared")
		}
	}
	first.Definition.Model = "changed"
	first.Definition.Bytes = "changed"
	first.Definition.NativePolicy = &NativeTaskPolicy{NativeTools: []string{"changed"}}
	first.Output.Schema["properties"].(map[string]any)["label"].(map[string]any)["pattern"] = "changed"
	delete(first.Output.patterns, "^a+$")
	second := plan.Tasks[1]
	if second.Definition.Model != "source-model" || second.Definition.Bytes != definition || second.Definition.NativePolicy != nil || second.Output.Schema["properties"].(map[string]any)["label"].(map[string]any)["pattern"] != "^a+$" || second.Output.patterns["^a+$"] == nil {
		t.Fatal("occurrence mutation reached another definition, schema or pattern cache")
	}
	freshDefinition := strings.Replace(definition, "source-model", "fresh-model", 1)
	fresh, err := InspectNativePlan(t.Context(), nativePlanCapturedSources(workflow, freshDefinition), "workflows/main.yml")
	if err != nil || fresh.Tasks[0].Definition.Model != "fresh-model" || fresh.Tasks[0].Definition.Bytes != freshDefinition {
		t.Fatal("definition cache escaped one inspection", err)
	}
}

func TestNativePlanPreflightsMutableOutputMaterialization(t *testing.T) {
	t.Run("graph-boundary", func(t *testing.T) {
		numberCost, _ := nativePlanOutputWeight(t.Context(), json.Number("1234"), MaxHelperBytes)
		if numberCost != 68 {
			t.Fatal("numeric source bytes were omitted", numberCost)
		}
		value := map[string]any{"key": []any{"abc", 42, json.Number("1234")}}
		cost, ok := nativePlanOutputWeight(t.Context(), value, MaxHelperBytes)
		if !ok || cost == 0 {
			t.Fatal("graph fixture was not measured")
		}
		if exact, ok := nativePlanOutputWeight(t.Context(), value, cost); !ok || exact != cost {
			t.Fatal("exact graph allowance rejected")
		}
		if _, ok := nativePlanOutputWeight(t.Context(), value, cost-1); ok {
			t.Fatal("expanded graph escaped its preflight allowance")
		}
	})
	t.Run("pattern-repetition", func(t *testing.T) {
		if _, ok := nativePlanPatternWeight("a{1000}", 4096); ok {
			t.Fatal("regexp repetition escaped pre-compilation accounting")
		}
		if _, ok := nativePlanPatternWeight("^a+$", 4096); !ok {
			t.Fatal("small ordinary pattern rejected")
		}
	})
	t.Run("declared-pattern-preflight", func(t *testing.T) {
		pattern := "(?:" + strings.Repeat("a", 256) + "){1000}"
		workflow := fmt.Sprintf("schemas: {Review: {type: string, pattern: %q}}\njobs: {review: {steps: [{uses: agent/run, with: {agent: reviewer, prompt: Review}}]}}", pattern)
		if plan, err := InspectNativePlan(t.Context(), nativePlanCapturedSources(workflow, "name: reviewer\ndescription: Review\ninstructions: Review\n"), "workflows/main.yml"); plan != nil || err == nil || err.Error() != "output_materialization_limit" {
			t.Fatal("declared pattern reached validation before materialization preflight", err)
		}
	})
	t.Run("named-occurrences", func(t *testing.T) {
		properties := map[string]any{}
		for i := 0; i < 128; i++ {
			properties[fmt.Sprintf("f%d", i)] = map[string]any{"type": "string", "pattern": "^a+$"}
		}
		schema := map[string]any{"type": "object", "properties": properties}
		output := map[string]any{"format": "json", "schema": "Review", "repair-attempts": 0}
		cost, reason := newNativePlanMaterialization(t.Context()).outputWeight(&Workflow{Schemas: map[string]map[string]any{"Review": schema}}, output)
		if reason != "" || cost <= 0 || MaxHelperBytes/cost > 1024 {
			t.Fatal("fixture would exceed its small deterministic occurrence bound", cost, reason)
		}
		admitted := int(MaxHelperBytes / cost)
		steps := make([]any, 0, admitted+2)
		for i := 0; i <= admitted; i++ {
			steps = append(steps, map[string]any{"uses": "agent/run", "with": map[string]any{"agent": "reviewer", "prompt": "Review", "output": output}})
		}
		steps = append(steps, map[string]any{"uses": "agent/run", "with": map[string]any{"agent": "reviewer", "prompt": "Independent", "model": "tail-model", "turns": 7}})
		workflow, err := json.Marshal(map[string]any{"schemas": map[string]any{"Review": schema}, "jobs": map[string]any{"review": map[string]any{"steps": steps}}})
		if err != nil {
			t.Fatal(err)
		}
		plan, err := InspectNativePlan(t.Context(), nativePlanCapturedSources(string(workflow), "name: reviewer\ndescription: Review\ninstructions: Review\n"), "workflows/main.yml")
		if err != nil || len(plan.Tasks) != admitted+2 {
			t.Fatal("bounded named occurrences disappeared", err)
		}
		for i, task := range plan.Tasks {
			if i == admitted {
				if task.Reason != "output_materialization_limit" || task.Definition != nil || task.Output != nil {
					t.Fatal("over-allowance output retained mutable materialization", task)
				}
			} else if task.Reason != "" || task.Definition == nil || i < admitted && task.Output == nil || i > admitted && (task.Model != "tail-model" || task.Turns != 7) {
				t.Fatal("independent occurrence controls were lost", i, task)
			}
		}
	})
}

type nativePlanCancelContext struct {
	context.Context
	cancel context.CancelFunc
	checks int
}

func (c *nativePlanCancelContext) Err() error {
	c.checks++
	if c.checks == 16 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestNativePlanCacheHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	materialization := newNativePlanMaterialization(ctx)
	definition := "name: reviewer\ndescription: Review\ninstructions: Review\n"
	if _, err := materialization.definition("reviewer.yaml", []byte(definition)); err != nil {
		t.Fatal(err)
	}
	cancel()
	if definition, err := materialization.definition("reviewer.yaml", nil); err != context.Canceled || definition != nil {
		t.Fatal("cached definition bypassed cancellation", err)
	}
	ctx, cancel = context.WithCancel(t.Context())
	t.Cleanup(cancel)
	counted := &nativePlanCancelContext{Context: ctx, cancel: cancel}
	step := "{uses: agent/run, with: {agent: reviewer, prompt: Review}}"
	workflow := "jobs: {review: {steps: [" + strings.TrimSuffix(strings.Repeat(step+",", 64), ",") + "]}}"
	if plan, err := InspectNativePlan(counted, nativePlanCapturedSources(workflow, definition), "workflows/main.yml"); plan != nil || !errors.Is(err, context.Canceled) {
		t.Fatal("same-job repeated inspection ignored cancellation", err)
	}
}

func TestNativePlanOutputWeightPreservesInterruptionDuringTraversal(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	counted := &nativePlanCancelContext{Context: ctx, cancel: cancel}
	values := make([]any, 64)
	for i := range values {
		values[i] = "ordinary schema value"
	}
	_, err := nativePlanOutputWeightChecked(counted, values, MaxHelperBytes)
	if !errors.Is(err, context.Canceled) || counted.checks != 16 {
		t.Fatal("interrupted schema became a materialization limit", counted.checks, err)
	}
	// A real budget failure stays a budget failure even when the context then ends.
	budgetCtx, budgetCancel := context.WithCancel(t.Context())
	defer budgetCancel()
	// The check sees a live context, then cancellation races the budget check.
	// Any post-failure ctx.Err substitution would incorrectly change the denial.
	budgetCheck := &nativePlanBudgetEndingContext{Context: budgetCtx, cancel: budgetCancel}
	if _, err := nativePlanOutputWeightChecked(budgetCheck, values, 1); err != errNativePlanMaterializationLimit || budgetCtx.Err() != context.Canceled || budgetCheck.checks != 1 {
		t.Fatal("budget denial changed despite actual cancellation", budgetCheck.checks, budgetCtx.Err(), err)
	}
}

// Return the state observed before cancellation, as a racing real check may do.
type nativePlanBudgetEndingContext struct {
	context.Context
	cancel context.CancelFunc
	checks int
}

func (c *nativePlanBudgetEndingContext) Err() error {
	c.checks++
	err := c.Context.Err()
	c.cancel()
	return err
}
