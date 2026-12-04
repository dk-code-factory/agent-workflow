package workflows

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestQuotedExpressionBoundaries(t *testing.T) {
	for _, tc := range []struct{ source, want string }{
		{`${{ '}' }}`, `}`},
		{`${{ "}}" }}`, `}}`},
		{`${{ '{"nested":{"value":1}}' }}`, `{"nested":{"value":1}}`},
		{`${{ 'escaped \' } brace' }}`, `escaped \' } brace`},
		{"${{ 'line one\n} line two' }}", "line one\n} line two"},
		{`before ${{ '}' }} between ${{ '}}' }} after`, `before } between }} after`},
	} {
		got, err := renderString(tc.source, expressionContext{})
		if err != nil || got != tc.want {
			t.Fatalf("render %q: %q, %v; want %q", tc.source, got, err, tc.want)
		}
	}
	ctx := expressionContext{Inputs: map[string]any{"message": "a == b", "other": "a < b"}}
	for _, expression := range []string{
		`inputs.message == 'a == b'`, `'a == b' == inputs.message`,
		`inputs.other == 'a < b'`, `'a != b' != inputs.message`,
		`'a >= b' == 'a >= b' and true`, `not false and inputs.message == 'a == b'`,
	} {
		if got, err := evalIf(expression, ctx); err != nil || !got {
			t.Fatalf("evaluate %q: %v, %v", expression, got, err)
		}
		if err := componentKnownExpression(context.Background(), expression, ctx.Inputs); err != nil {
			t.Fatalf("component %q: %v", expression, err)
		}
	}
	expression := `'steps.missing.text == }' == steps.local.text`
	rewritten, err := rewriteDefinitionExpression(expression, map[string]string{"local": "instance__local"})
	if err != nil || rewritten != `'steps.missing.text == }' == steps.instance__local.text` {
		t.Fatal(rewritten, err)
	}
	source := `step-definitions:
  literal:
    step: {argv: [echo, "${{ '}' }}"], if: "'a == b' == 'a == b'"}
jobs:
  x:
    steps: [{id: use, use-definition: literal}]
`
	workflow, err := Parse([]byte(source))
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(workflow); err != nil {
		t.Fatal(err)
	}
}

func TestLongExpressionExecutionAndDefinitionExpansion(t *testing.T) {
	const helper = "WORKFLOW_LONG_EXPRESSION_EXECUTION_TEST"
	if os.Getenv(helper) != "1" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLongExpressionExecutionAndDefinitionExpansion$")
		command.Env = append(os.Environ(), helper+"=1")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("bounded expression helper: %v: %s", err, output)
		}
		return
	}
	for _, prefix := range []string{"not ", "true == ", "true and "} {
		expression := strings.Repeat(prefix, 100_000) + "true"
		got, err := evalIf(expression, expressionContext{})
		if err != nil || !got {
			t.Fatalf("long %q evaluation: %v, %v", prefix, got, err)
		}
		// Exercise expansion through the public YAML parser before materialization
		// checks, then validate the resulting definition instance.
		source := "step-definitions: {dense: {step: {argv: [echo], if: \"" + expression + "\"}}}\njobs: {x: {steps: [{id: use, use-definition: dense}]}}"
		workflow, err := Parse([]byte(source))
		if err != nil {
			t.Fatalf("long %q expansion: %v", prefix, err)
		}
		if err := Validate(workflow); err != nil {
			t.Fatalf("long %q validation: %v", prefix, err)
		}
	}
	expression := strings.Repeat("not ", 100_001) + "false"
	if got, err := evalIf(expression, expressionContext{}); err != nil || !got {
		t.Fatal(got, err)
	}
	reference := strings.Repeat("not ", 100_000) + "steps.local.text"
	rewritten, err := rewriteDefinitionExpression(reference, map[string]string{"local": "instance__local"})
	if err != nil || rewritten != strings.Repeat("not ", 100_000)+"steps.instance__local.text" {
		t.Fatal("long reference rewrite", err)
	}
}
