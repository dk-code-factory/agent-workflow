package workflows

import (
	"context"
	"strings"
	"testing"
)

func namedExpansionSource(copies int, call bool) string {
	var source strings.Builder
	if call {
		source.WriteString("on: {workflow_call: {}}\n")
	}
	source.WriteString("schemas: {Result: {type: object, description: '")
	source.WriteString(strings.Repeat("x", 256<<10))
	source.WriteString("'}}\njobs:\n  x:\n    steps:\n")
	for i := 0; i < copies; i++ {
		source.WriteString("      - argv: [echo]\n        with: {output: {schema: Result}}\n")
	}
	return source.String()
}

func TestLoadAndDiscoverBoundNamedSchemaExpansion(t *testing.T) {
	root := t.TempDir()
	writeWorkflow(t, root, "large.yml", namedExpansionSource(200, false))
	executor := &Executor{WorkspaceDir: root}
	if _, err := executor.Load("workflows/large.yml"); err == nil || !strings.Contains(err.Error(), "named schema expansion exceeds 32 MiB") {
		t.Fatalf("unbounded load: %v", err)
	}
	definitions, err := executor.Discover()
	if err != nil || len(definitions) != 1 || !strings.Contains(definitions[0].Error, "named schema expansion exceeds 32 MiB") {
		t.Fatalf("discovery: %+v, %v", definitions, err)
	}
	// Rejection does not poison a later inspection. Admitted occurrences retain
	// independent maps so mutation cannot change another step's contract.
	writeWorkflow(t, root, "large.yml", namedExpansionSource(2, false))
	all, err := executor.Load("workflows/large.yml")
	if err != nil {
		t.Fatal(err)
	}
	steps := all["workflows/large.yml"].Jobs["x"].Steps
	first := steps[0].With["output"].(map[string]any)["schema"].(map[string]any)
	second := steps[1].With["output"].(map[string]any)["schema"].(map[string]any)
	first["description"] = "changed"
	if second["description"] == "changed" {
		t.Fatal("expanded schema maps share mutations")
	}
}

func TestNamedSchemaExpansionBudgetSpansReusableClosure(t *testing.T) {
	root := t.TempDir()
	writeWorkflow(t, root, "main.yml", "jobs: {a: {uses: workflows/a.yml}, b: {uses: workflows/b.yml}}")
	for _, ref := range []string{"a.yml", "b.yml"} {
		writeWorkflow(t, root, ref, namedExpansionSource(80, true))
	}
	if _, err := (&Executor{WorkspaceDir: root}).Load("workflows/main.yml"); err == nil || !strings.Contains(err.Error(), "named schema expansion exceeds 32 MiB") {
		t.Fatalf("closure bypassed budget: %v", err)
	}
}

func TestNamedSchemaExpansionChargesEveryHandlerAndBlock(t *testing.T) {
	schema := map[string]any{"type": "object"}
	cost, err := nativePlanOutputWeightChecked(context.Background(), schema, maxNamedSchemaExpansionBytes)
	if err != nil {
		t.Fatal(err)
	}
	cost += 256
	leaf := Step{With: map[string]any{"output": map[string]any{"schema": "Result"}}}
	for name, parent := range map[string]Step{
		"onResult": {OnResult: []Step{leaf}}, "onComplete": {OnComplete: []Step{leaf}},
		"onIncomplete": {OnIncomplete: []Step{leaf}}, "onError": {OnError: []Step{leaf}},
		"onFailure": {OnFailure: []Step{leaf}}, "finally": {Finally: []Step{leaf}},
		"parallel": {Parallel: []Step{leaf}}, "sequence": {Sequence: []Step{leaf}},
	} {
		t.Run(name, func(t *testing.T) {
			workflow := &Workflow{Schemas: map[string]map[string]any{"Result": schema}, Jobs: map[string]Job{"x": {Steps: []Step{parent}}}}
			remaining := cost - 1
			if err := preflightNamedSchemaExpansion(workflow, &remaining); err == nil {
				t.Fatal("handler escaped expansion limit")
			}
			remaining = cost
			if err := preflightNamedSchemaExpansion(workflow, &remaining); err != nil || remaining != 0 {
				t.Fatal(remaining, err)
			}
		})
	}
}
