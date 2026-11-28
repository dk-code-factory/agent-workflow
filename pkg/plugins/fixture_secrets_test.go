package plugins

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPluginFixtureSecretsUseRealAdmissionWithoutHostLookup(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("GITHUB_TOKEN", "host-value-must-not-be-used")
	t.Setenv("GH_TOKEN", "host-value-must-not-be-used")
	t.Setenv("github_token", "host-value-must-not-be-used")
	workflow := `on:
  workflow_call:
    secrets: {github_token: {required: true}}
jobs:
  main:
    steps:
      - id: command
        run: never-execute
        shell: sh
        env: {TOKEN: '${{ secrets.github_token }}'}
`
	root := fixtureProject(t, workflow, `schema-version: 1
cases:
  - name: missing
    skill: sample
    expect: {error: 'required secret "github_token" is missing', invocation-count: 0}
  - name: explicit
    skill: sample
    secrets: {github_token: synthetic-fixture-token}
    operations:
      - {uses: command/run, result: {stdout: scripted}}
    expect: {state: succeeded, invocation-count: 1}
`)
	report := fixtureReport(t, root)
	if len(report.Cases) != 2 || report.Cases[0].InvocationCount != 0 || report.Cases[1].Invocations[0].Command.Environment[0] != "TOKEN=[REDACTED]" {
		t.Fatalf("fixture did not use only the explicit binding: %+v", report)
	}
	if report.Evidence != "fixture-control-flow" {
		t.Fatal("synthetic secrets changed the evidence boundary", report.Evidence)
	}
}

func TestPluginFixtureSecretsReachReusableHelperAndSurviveReopen(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("DOCKER_HOST", "unix:///fixture-must-not-discover.sock")
	for _, forward := range []string{"inherit", "{child_token: '${{ secrets.github_token }}'}", ""} {
		t.Run(forward, func(t *testing.T) {
			childSecret := "child_token"
			if forward == "inherit" {
				childSecret = "github_token"
			}
			parent := `on:
  workflow_call:
    secrets: {github_token: {required: true}}
    outputs: {result: {value: '${{ jobs.child.outputs.result }}'}}
jobs:
  child:
    uses: workflows/child.yml
`
			if forward != "" {
				parent += "    secrets: " + forward + "\n"
			}
			fixture := `schema-version: 1
cases:
  - name: reusable
    skill: sample
    secrets: {github_token: synthetic-reusable-token}
`
			if forward == "" {
				fixture += "    expect: {state: failed, error: required secret, invocation-count: 0}\n"
			} else {
				fixture += `    operations:
      - {uses: command/run, job: main, step: command, result: {stdout: scripted}}
      - {uses: action-v1, phase: bindings, call: 1, result: {}}
      - {uses: action-v1, phase: execute, result: {value: scripted}}
      - {uses: action-v1, phase: bindings, call: 2, result: {}}
      - {uses: action-v1, phase: validate_checkpoint}
    controls:
      - {action: reopen, invocation-count: 2}
      - {action: resume, expect-state: succeeded, invocation-count: 2}
    expect: {state: succeeded, outputs: {result: scripted}, invocation-count: 2}
`
			}
			root := fixtureProject(t, parent, fixture)
			child := fmt.Sprintf(`on:
  workflow_call:
    secrets: {%[1]s: {required: true}}
    outputs: {result: {value: '${{ jobs.main.outputs.result }}'}}
schemas:
  Input: {type: object, required: [present], properties: {present: {type: boolean}}, additionalProperties: false}
  Output: {type: object, required: [value], properties: {value: {type: string}}, additionalProperties: false}
jobs:
  main:
    container: unresolvable-fixture-image
    outputs: {result: '${{ steps.helper.outputs.value }}'}
    steps:
      - id: command
        run: never-execute
        shell: sh
        env: {TOKEN: '${{ secrets.%[1]s }}'}
      - id: helper
        argv: [never-execute-helper]
        protocol: action-v1
        effect: read_only
        input-schema: Input
        output-schema: Output
        input: {present: '${{ secrets.%[1]s != "" }}'}
`, childSecret)
			if err := os.WriteFile(filepath.Join(root, "workflows/child.yml"), []byte(child), 0600); err != nil {
				t.Fatal(err)
			}
			report := fixtureReport(t, root)
			if forward != "" {
				calls := report.Cases[0].Invocations
				if len(calls) != 5 || calls[0].Command.Environment[0] != "TOKEN=[REDACTED]" || string(calls[2].Input) != `{"present":true}` || calls[4].Phase != "validate_checkpoint" {
					t.Fatalf("secret propagation/recovery contract changed: %+v", calls)
				}
			}
		})
	}
}

func TestPluginFixtureSecretsRemainAvailableAfterWaitingStoreReopen(t *testing.T) {
	workflow := `on:
  workflow_call:
    secrets: {token: {required: true}}
jobs:
  main:
    steps:
      - id: before
        run: never-execute-before
        shell: sh
        env: {TOKEN: '${{ secrets.token }}'}
      - id: approval
        uses: input/wait
        with: {prompt: 'Approve?', evidence-id: fixture-proof}
      - id: after
        run: never-execute-after
        shell: sh
        env: {TOKEN: '${{ secrets.token }}'}
`
	root := fixtureProject(t, workflow, `schema-version: 1
cases:
  - name: waiting-recovery
    skill: sample
    secrets: {token: synthetic-recovery-token}
    operations:
      - {uses: command/run, step: before, call: 1, result: {stdout: before}}
      - {uses: command/run, step: after, call: 2, result: {stdout: after}}
    controls:
      - {action: reopen, expect-state: waiting, invocation-count: 1}
      - {action: answer, step: approval, value: {approved: true}, invocation-count: 1}
      - {action: resume, expect-state: succeeded, invocation-count: 2}
      - {action: reopen, invocation-count: 2}
      - {action: resume, expect-state: succeeded, invocation-count: 2}
    expect: {state: succeeded, invocation-count: 2}
`)
	report := fixtureReport(t, root)
	for _, call := range report.Cases[0].Invocations {
		if call.Command.Environment[0] != "TOKEN=[REDACTED]" {
			t.Fatal("recovery lost the fixture-authored binding", call)
		}
	}
}

func TestPluginFixtureSecretsRejectInvalidYAMLWithoutEcho(t *testing.T) {
	for _, value := range []string{"null", "[]", "wrong-shape", "{token: null}", "{token: 42}", "{token: true}", "{token: []}", "{token: {env: GITHUB_TOKEN}}", "{token: ''}", "{token: '  '}", "{'': fake}", "{42: fake}"} {
		t.Run(value, func(t *testing.T) {
			root := fixtureProject(t, "", fmt.Sprintf(`schema-version: 1
cases:
  - name: invalid-secret
    skill: sample
    secrets: %s
    expect: {error: unused, invocation-count: 0}
`, value))
			report := Test(t.Context(), root)
			if report.Passed || len(report.Cases) != 0 || len(report.Diagnostics) != 1 || report.Diagnostics[0].Code != "fixture.invalid" || !strings.Contains(report.Diagnostics[0].Reason, "secrets requires") {
				t.Fatalf("invalid secret reached execution: %+v", report)
			}
		})
	}
	root := fixtureProject(t, "", `schema-version: 1
cases:
  - name: private-validation-token
    skill: sample
    secrets: {token: private-validation-token}
    private-validation-token: unknown-field
    expect: {error: unused, invocation-count: 0}
`)
	report := Test(t.Context(), root)
	raw, _ := json.Marshal(report)
	if report.Passed || strings.Contains(string(raw), "private-validation-token") || !strings.Contains(report.Diagnostics[0].Reason, "unknown YAML field at line 6") {
		t.Fatalf("strict decoder diagnostic leaked a secret: %s", raw)
	}
}

func TestPluginFixtureSecretsOmitParserAndTypeErrorValues(t *testing.T) {
	for _, test := range []struct {
		name, secret, field, expected string
	}{
		{"unknown-alias", "private-validation-token", "inputs: {value: *private-validation-token}", "undefined YAML alias"},
		{"alias-not-a-location", "line123-secret-token", "inputs: {value: *line123-secret-token}", "undefined YAML alias"},
		{"typed-retry", "private-validation-token", "controls: [{action: resume, retry: %s}]", "YAML type mismatch at line 6"},
		{"typed-multiline", "private-line\nsecond-line", "controls: [{action: resume, retry: %s}]", "YAML type mismatch at line 6"},
		{"typed-quoted", "private-quote\"-slash\\-token", "controls: [{action: resume, retry: %s}]", "YAML type mismatch at line 6"},
		{"syntax-location", "private-validation-token", "inputs: [unclosed", "invalid YAML syntax at line 5"},
	} {
		t.Run(test.name, func(t *testing.T) {
			quoted, _ := json.Marshal(test.secret)
			field := test.field
			if strings.Contains(field, "%s") {
				field = fmt.Sprintf(field, quoted)
			}
			root := fixtureProject(t, "", fmt.Sprintf(`schema-version: 1
cases:
  - name: invalid-diagnostic
    skill: sample
    secrets: {token: %s}
    %s
    expect: {error: unused, invocation-count: 0}
`, quoted, field))
			report := Test(t.Context(), root)
			raw, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			if report.Passed || len(report.Cases) != 0 || len(report.Diagnostics) != 1 || report.Diagnostics[0].Code != "fixture.invalid" || report.Diagnostics[0].File != "fixtures/example.yaml" {
				t.Fatalf("invalid YAML reached execution or lost its location: %s", raw)
			}
			if report.Diagnostics[0].Reason != "fixtures/example.yaml: "+test.expected {
				t.Fatalf("lost safe YAML category/location: %s", raw)
			}
			if strings.Contains(string(raw), test.secret) || strings.Contains(string(raw), test.secret[:7]) {
				t.Fatalf("YAML diagnostic leaked the full or truncated binding: %s", raw)
			}
		})
	}
}

func TestPluginFixtureSecretsRedactReportsAndMismatchDiagnostics(t *testing.T) {
	secret := "synthetic-quote\"-slash\\-line\n<&>"
	quoted, _ := json.Marshal(secret)
	workflow := `on:
  workflow_call:
    secrets: {token: {required: true}}
    outputs: {result: {value: '${{ jobs.main.outputs.result }}'}}
jobs:
  main:
    outputs: {result: '${{ steps.command.outputs.stdout }}'}
    steps:
      - id: command
        argv: [never-execute, '${{ secrets.token }}']
        env: {TOKEN: '${{ secrets.token }}'}
        with: {input: {token: '${{ secrets.token }}'}}
`
	for _, scenario := range []struct {
		name, responseError, state, expectedError, outputs string
		passed                                             bool
	}{
		{"output", "", "succeeded", "", "{result: '[REDACTED]'}", true},
		{"output-mismatch", "", "succeeded", "", "{result: " + string(quoted) + "}", false},
		{"error", "error: " + string(quoted), "failed", "error: '[REDACTED]'", "null", true},
		{"error-mismatch", "error: " + string(quoted), "failed", "error: " + string(quoted), "null", false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			errorField := ""
			if scenario.responseError != "" {
				errorField = ", " + scenario.responseError
			}
			expectError := ""
			if scenario.expectedError != "" {
				expectError = ", " + scenario.expectedError
			}
			root := fixtureProject(t, workflow, fmt.Sprintf(`schema-version: 1
cases:
  - name: redaction
    skill: sample
    secrets: {token: %[1]s}
    operations:
      - {uses: command/run, result: {stdout: %[1]s}%[2]s}
    expect: {state: %[3]s%[4]s, outputs: %[5]s, invocation-count: 1}
`, quoted, errorField, scenario.state, expectError, scenario.outputs))
			report := Test(t.Context(), root)
			if report.Passed != scenario.passed || len(report.Cases) != 1 || len(report.Cases[0].Invocations) != 1 {
				t.Fatalf("redaction changed assertion behavior: %+v", report)
			}
			call := report.Cases[0].Invocations[0].Command
			if call.Argv[1] != "[REDACTED]" || call.Environment[0] != "TOKEN=[REDACTED]" || string(call.Input) != "{\"token\":\"[REDACTED]\"}\n" {
				t.Fatalf("command transcript was not safely redacted: %+v", call)
			}
			raw, _ := json.Marshal(report)
			if strings.Contains(string(raw), "synthetic-quote") {
				t.Fatalf("report leaked original or escaped secret: %s", raw)
			}
		})
	}
}
