package plugins

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestPluginFixtureNativePolicyReportRedactsAddedFields(t *testing.T) {
	policy := &workflows.NativeTaskPolicy{Mode: "sensitive", Provider: "sensitive", Profile: "sensitive", NativeTools: []string{"sensitive"}}
	result := FixtureResult{Invocations: []FixtureInvocation{{Invocation: "sensitive", NativePolicy: policy}}}
	safe, err := redactFixtureResult(result, errors.New("sensitive"), map[string]string{"token": "sensitive"})
	raw, marshalErr := json.Marshal(safe)
	if marshalErr != nil || err == nil || strings.Contains(string(raw), "sensitive") || strings.Contains(err.Error(), "sensitive") {
		t.Fatal("new native transcript fields escaped fixture redaction", string(raw), err, marshalErr)
	}
	if policy.Mode != "sensitive" || policy.Provider != "sensitive" || policy.Profile != "sensitive" || !reflect.DeepEqual(policy.NativeTools, []string{"sensitive"}) {
		t.Fatal("report redaction mutated the admitted policy", policy)
	}
}

func TestPluginFixtureNativePolicyFactoryPreservesToolCeiling(t *testing.T) {
	e, _, ports := boundaryExecutor(t, "jobs: {main: {steps: [{argv: [must-not-execute]}]}}\n")
	e.Agents = &fixtureNative{ports: ports, config: fixtureConfig("claude-sdk"), policyProfile: fixtureReadOnlyProfile}
	e.Slots = make(chan struct{}, 1)
	e.Capacity = &workflows.Capacity{Slots: e.Slots}
	engine := &fixtureEngine{dir: t.TempDir(), executor: e, ports: ports}
	if err := engine.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := engine.close(); err != nil {
			t.Fatal(err)
		}
	})
	run, err := e.Prepare(t.Context(), workflows.RunRequest{Ref: "workflows/main.yml"})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name  string
		tools []string
	}{
		{"ordinary-nil", nil},
		{"admitted-empty", []string{}},
		{"broader", []string{"Read"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			runner, tools, _, err := e.Workers.Factory(t.Context(), run.ID, "claude", test.tools)
			if len(test.tools) > 0 {
				if err == nil || !strings.Contains(err.Error(), "cannot grant tools") {
					t.Fatal("fixture factory accepted a broader ceiling", tools, err)
				}
				return
			}
			if err != nil || runner == nil || !reflect.DeepEqual(tools, test.tools) {
				t.Fatal("fixture factory changed the original tool ceiling", tools, test.tools, err)
			}
		})
	}
	if ports.count() != 0 {
		t.Fatal("factory checks dispatched workflow work", ports.count())
	}
}

const fixturePolicyReceipt = `task-policy:
          grant: {mode: read-only, provider: claude-sdk, profile: fixture-local-claude-read-only-v1, native-tools: []}
          agent: current
          invocation-id: current
          session: current
          formatting-tool: true`

const fixturePolicyOutput = `{format: json, repair-attempts: 0, schema: {type: object, properties: {verdict: {type: string}}, required: [verdict], additionalProperties: false}}`

func fixturePolicyProject(t *testing.T, workflow, fixture string) string {
	t.Helper()
	root := fixtureProject(t, workflow, fixture)
	put(t, root, "workflows/agents/task.yaml", exampleAgent+"tool-policy: read-only\n")
	return root
}

func TestPluginFixtureNativePolicyReusableRecovery(t *testing.T) {
	// Invalid ambient settings cannot replace the explicit synthetic boundary.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(t.TempDir(), "not-installed"))
	t.Setenv("ANTHROPIC_API_KEY", "ambient-credential-must-not-be-used")
	root := fixturePolicyProject(t, `on:
  workflow_call:
    outputs:
      first: {value: '${{ jobs.child.outputs.first }}'}
      second: {value: '${{ jobs.child.outputs.second }}'}
jobs:
  child:
    uses: ./workflows/child.yml
`, `schema-version: 1
cases:
  - name: recovered-policy
    skill: sample
    runtime: claude-sdk
    native-policy-profile: fixture-local-claude-read-only-v1
    operations:
      - uses: agent/run
        call: 1
        result: {text: '{"verdict":"first"}', tool_policy: {grant: {mode: MODEL_FORGED}}}
        `+fixturePolicyReceipt+`
      - uses: agent/run
        call: 2
        result: {text: '{"verdict":"second"}'}
        `+fixturePolicyReceipt+`
    controls:
      - {action: interrupt, expect-state: interrupted, invocation-count: 1}
      - {action: reopen, invocation-count: 1}
      - {action: configure-runtime, runtime: codex-app-server, invocation-count: 1}
      - {action: answer, step: approval, value: {approved: true}, invocation-count: 1}
      - {action: resume, expect-state: succeeded, invocation-count: 2}
      - {action: reopen, invocation-count: 2}
      - {action: resume, expect-state: succeeded, invocation-count: 2}
    expect: {state: succeeded, invocation-count: 2, sessions: 1, worker-remaining: [1]}
`)
	put(t, root, "workflows/child.yml", `on:
  workflow_call:
    outputs:
      first: {value: '${{ jobs.main.outputs.first }}'}
      second: {value: '${{ jobs.main.outputs.second }}'}
jobs:
  main:
    outputs:
      first: '${{ steps.before.outputs.tool_policy }}'
      second: '${{ steps.after.outputs.tool_policy }}'
    steps:
      - id: before
        uses: agent/run
        with: {agent: agents/task.yaml, prompt: before, turns: 3, output: `+fixturePolicyOutput+`}
      - id: approval
        uses: input/wait
        with: {prompt: "Approve?", evidence-id: policy-evidence}
      - id: after
        uses: agent/run
        with: {agent: '${{ steps.before.outputs.agent }}', prompt: after, output: `+fixturePolicyOutput+`}
`)
	r := fixtureReport(t, root)
	result := r.Cases[0]
	if r.Evidence != "fixture-control-flow" || len(result.Invocations) != 2 {
		t.Fatal("wrong evidence scope or duplicate execution", r)
	}
	var output map[string]any
	if err := strictYAML([]byte(fixturePolicyOutput), &output); err != nil {
		t.Fatal(err)
	}
	contract, err := workflows.ParseAgentOutputContract(output)
	if err != nil || contract == nil {
		t.Fatal("missing fixture output contract", err)
	}
	var receipts [2]workflows.NativeTaskPolicyEvidence
	for i, name := range []string{"first", "second"} {
		raw, err := json.Marshal(result.Outputs[name])
		if err != nil || json.Unmarshal(raw, &receipts[i]) != nil {
			t.Fatalf("missing controller receipt %s: %s, %v", name, raw, err)
		}
		q, receipt := result.Invocations[i], receipts[i]
		if q.Call != i+1 || q.Prompt != []string{"before", "after"}[i]+"\n\n"+contract.Instruction() {
			t.Fatal("scripted turn lost its exact prompt or schema instructions", q)
		}
		if q.Runtime != "claude-sdk" || q.NativePolicy == nil || !reflect.DeepEqual(receipt.Grant, *q.NativePolicy) || receipt.Grant.Profile != fixtureReadOnlyProfile || len(receipt.Grant.NativeTools) != 0 || receipt.Grant.NativeTools == nil {
			t.Fatal("admitted empty grant or retained runtime changed", q, receipt)
		}
		if receipt.Agent != q.Worker || receipt.InvocationID != q.Invocation || receipt.TaskAttemptID == "" || receipt.SessionFingerprint != workflows.NativeTaskSessionFingerprint(q.Session) || !receipt.FormattingTool {
			t.Fatal("receipt lost original controller identities or formatting evidence", q, receipt)
		}
	}
	first, second := result.Invocations[0], result.Invocations[1]
	if first.Worker != second.Worker || first.Session != second.Session || first.RequestedSession != "" || second.RequestedSession != first.Session || first.Invocation == second.Invocation || receipts[0].TaskAttemptID == receipts[1].TaskAttemptID {
		t.Fatal("recovery replaced original worker/session or reused turn identity", result)
	}
}

func TestPluginFixtureNativePolicyRejectsReceiptChanges(t *testing.T) {
	for _, variant := range []string{"missing", "worker", "invocation", "session", "attempt", "formatting", "tools", "profile", "provider", "mode"} {
		t.Run(variant, func(t *testing.T) {
			receipt := fixturePolicyReceipt
			switch variant {
			case "missing":
				receipt = ""
			case "worker":
				receipt = strings.Replace(receipt, "agent: current", "agent: foreign-worker", 1)
			case "invocation":
				receipt = strings.Replace(receipt, "invocation-id: current", "invocation-id: foreign-invocation", 1)
			case "session":
				receipt = strings.Replace(receipt, "session: current", "session: foreign-session", 1)
			case "attempt":
				receipt += "\n          task-attempt-id: foreign-attempt"
			case "formatting":
				receipt = strings.Replace(receipt, "formatting-tool: true", "formatting-tool: false", 1)
			case "tools":
				receipt = strings.Replace(receipt, "native-tools: []", "native-tools: [Read]", 1)
			case "profile":
				receipt = strings.Replace(receipt, fixtureReadOnlyProfile, "claude-sdk@0.3.334/native-task-read-only-v1", 1)
			case "provider":
				receipt = strings.Replace(receipt, "provider: claude-sdk", "provider: codex-app-server", 1)
			case "mode":
				receipt = strings.Replace(receipt, "mode: read-only", "mode: unrestricted", 1)
			}
			root := fixturePolicyProject(t, `jobs:
  main:
    steps:
      - uses: agent/run
        with: {agent: agents/task.yaml, prompt: verify, output: `+fixturePolicyOutput+`}
`, `schema-version: 1
cases:
  - name: invalid-receipt
    skill: sample
    runtime: claude-sdk
    native-policy-profile: fixture-local-claude-read-only-v1
    operations:
      - uses: agent/run
        result: {text: '{"verdict":"pass"}', tool_policy: {grant: {mode: read-only}}}
        `+receipt+`
    expect: {state: needs_attention, error: native task grant, invocation-count: 1}
`)
			r := fixtureReport(t, root)
			calls := r.Cases[0].Invocations
			if len(calls) != 1 || calls[0].NativePolicy == nil || calls[0].Worker == "" || calls[0].Invocation == "" || calls[0].Session == "" {
				t.Fatal("receipt rejection did not reach the original admitted turn", r)
			}
		})
	}
}

func TestPluginFixtureNativePolicyPlainReceiptAndMissingOperation(t *testing.T) {
	workflow := `jobs:
  main:
    steps:
      - uses: agent/run
        with: {agent: agents/task.yaml, prompt: verify}
`
	for _, variant := range []string{"plain", "formatting", "unconfigured"} {
		t.Run(variant, func(t *testing.T) {
			operations := "    operations:\n      - uses: agent/run\n        result: {text: done}\n        " + strings.Replace(fixturePolicyReceipt, "formatting-tool: true", "formatting-tool: false", 1) + "\n"
			expect := "{state: succeeded, invocation-count: 1}"
			if variant == "formatting" {
				operations = strings.Replace(operations, "formatting-tool: false", "formatting-tool: true", 1)
				expect = "{state: needs_attention, error: native task grant, invocation-count: 1}"
			}
			if variant == "unconfigured" {
				operations = ""
				expect = "{state: failed, error: matched 0 operations, invocation-count: 0}"
			}
			root := fixturePolicyProject(t, workflow, "schema-version: 1\ncases:\n  - name: plain-policy\n    skill: sample\n    runtime: claude-sdk\n    native-policy-profile: "+fixtureReadOnlyProfile+"\n"+operations+"    expect: "+expect+"\n")
			r := Test(t.Context(), root)
			if variant == "unconfigured" {
				if r.Passed || len(r.Cases) != 1 || r.Cases[0].InvocationCount != 0 || len(r.Diagnostics) != 1 || !strings.Contains(r.Diagnostics[0].Reason, "matched 0 operations") {
					t.Fatal("unconfigured native policy boundary accepted", r)
				}
			} else if !r.Passed {
				t.Fatal(r)
			}
		})
	}
}

func TestPluginFixtureNativePolicyAdmissionRestrictions(t *testing.T) {
	for _, variant := range []string{"provider", "opt-in", "repair", "reasoning"} {
		t.Run(variant, func(t *testing.T) {
			runtime, profile, output, expected := "claude-sdk", "    native-policy-profile: "+fixtureReadOnlyProfile+"\n", fixturePolicyOutput, "requires claude-sdk"
			if variant == "provider" {
				runtime = "codex-app-server"
			}
			if variant == "opt-in" {
				profile = ""
			}
			if variant == "repair" {
				output = strings.Replace(output, "repair-attempts: 0", "repair-attempts: 1", 1)
				expected = "repair-attempts: 0"
			}
			if variant == "reasoning" {
				expected = "reasoning-effort"
			}
			root := fixturePolicyProject(t, "jobs: {main: {steps: [{uses: agent/run, with: {agent: agents/task.yaml, prompt: verify, output: "+output+"}}]}}\n", "schema-version: 1\ncases:\n  - name: rejected-policy\n    skill: sample\n    runtime: "+runtime+"\n"+profile+"    expect: {error: '"+expected+"', invocation-count: 0, sessions: 0}\n")
			if variant == "reasoning" {
				put(t, root, "workflows/agents/task.yaml", exampleAgent+"tool-policy: read-only\nreasoning-effort: high\n")
			}
			fixtureReport(t, root)
		})
	}
}

func TestPluginFixtureNativePolicyStrictSchema(t *testing.T) {
	valid := `schema-version: 1
cases:
  - name: typed-policy
    skill: sample
    runtime: claude-sdk
    native-policy-profile: fixture-local-claude-read-only-v1
    operations:
      - uses: agent/run
        result: {text: done}
        ` + fixturePolicyReceipt + `
    expect: {state: succeeded, invocation-count: 1}
`
	for _, replacement := range [][2]string{
		{"native-policy-profile: fixture-local-claude-read-only-v1", "native-policy-profile: unverified"},
		{"native-policy-profile: fixture-local-claude-read-only-v1", "native-policy-profile: null"},
		{"native-policy-profile: fixture-local-claude-read-only-v1", ""},
		{"task-policy:", "task-policy: null\n        ignored-policy:"},
		{"formatting-tool: true", "formatting-tool: 'true'"},
		{"formatting-tool: true", "formatting-tool: null"},
		{"agent: current", "agent: 42"},
		{"agent: current", "agent: ''"},
		{"invocation-id: current", "invocation-id: null"},
		{"native-tools: []", "native-tools: null"},
		{"native-tools: []", "native-tools: [42]"},
		{"native-tools: []", "native-tools: [], unknown: true"},
		{"provider: claude-sdk", "provider: 42"},
		{"uses: agent/run", "uses: command/run"},
	} {
		t.Run(replacement[1], func(t *testing.T) {
			r := Test(t.Context(), fixtureProject(t, "", strings.Replace(valid, replacement[0], replacement[1], 1)))
			if r.Passed || len(r.Cases) != 0 || len(r.Diagnostics) != 1 || r.Diagnostics[0].Code != "fixture.invalid" {
				t.Fatal("invalid policy fixture reached execution", r)
			}
		})
	}
}

func TestPluginFixtureNativePolicyRetainedGrantAndProfile(t *testing.T) {
	runner := &fixtureNative{ports: newFixturePorts(nil), config: fixtureConfig("claude-sdk"), policyProfile: fixtureReadOnlyProfile}
	definition, err := runner.AdmitNativeTask(&workflows.AgentDefinition{ToolPolicy: "read-only"})
	if err != nil {
		t.Fatal(err)
	}
	for _, variant := range []string{"profile", "tools", "provider", "mode", "nil-tools"} {
		t.Run(variant, func(t *testing.T) {
			copy, policy := *definition, *definition.NativePolicy
			copy.NativePolicy = &policy
			switch variant {
			case "profile":
				policy.Profile = "foreign-profile"
			case "tools":
				policy.NativeTools = []string{"Read"}
			case "provider":
				policy.Provider = "codex-app-server"
			case "mode":
				policy.Mode = "unrestricted"
			case "nil-tools":
				policy.NativeTools = nil
			}
			if _, err := runner.AdmitNativeTask(&copy); err == nil {
				t.Fatal("changed retained grant admitted", copy)
			}
		})
	}
	engine := &fixtureEngine{ports: runner.ports}
	for _, profile := range []string{"", fixtureReadOnlyProfile} {
		runner.policyProfile = profile
		raw, err := runner.PinRoles(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		restored, err := engine.restore(raw)
		if err != nil || restored.policyProfile != profile || !reflect.DeepEqual(restored.config, runner.config) {
			t.Fatal("legacy or synthetic role snapshot changed", string(raw), restored, err)
		}
		if profile != "" {
			if _, err := engine.restore([]byte(strings.Replace(string(raw), profile, "foreign-profile", 1))); err == nil {
				t.Fatal("foreign profile restored")
			}
		}
	}
	role := runner.config.Agents[runner.NativeTaskRole()]
	role.Execution.Mode = "container"
	runner.config.Agents[runner.NativeTaskRole()] = role
	if _, err := runner.AdmitNativeTask(definition); err == nil {
		t.Fatal("container profile admitted by local synthetic boundary")
	}
}
