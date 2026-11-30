package plugins

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

const fixtureSkillPair = `        skill-events:
          - {key: selected-call, kind: invocation, session: current, call-id: original-call, name: probe, arguments: exact, raw: {fixture: invocation}}
          - {key: selected-result, kind: result, session: current, call-id: original-call, name: probe, arguments: exact, raw: {fixture: result}}
`

const fixtureSkillConsumption = `        skill-events:
          - {key: consumed, kind: consumption, session: current, turn-id: original-turn, name: probe, arguments: exact, body-sha256: retained-entry, raw: {fixture: consumption}}
`

func fixtureSkillProject(t *testing.T, provider, arguments, operations, expect string) string {
	t.Helper()
	directory := canonicalPluginTempDir(t)
	put(t, directory, "SKILL.md", "---\nname: probe\ndescription: Synthetic selected skill.\n---\nRetain these exact original bytes.\n")
	workflow := `on: {workflow_call: {inputs: {selected: {type: skill, required: true}}}}
jobs:
  main:
    steps:
      - id: selected
        uses: agent/run
        with:
          agent: agents/task.yaml
          prompt: Work.
          skill: {input: selected, arguments: ARGUMENTS, evidence: {invocation: required}}
`
	rawArguments, _ := json.Marshal(arguments)
	workflow = strings.Replace(workflow, "ARGUMENTS", string(rawArguments), 1)
	fixture := "schema-version: 1\ncases:\n  - name: selected\n    skill: sample\n    runtime: " + provider + "\n    skill-profile: " + fixtureSkillProfile(provider) + "\n    inputs:\n      selected: {directory: "
	rawDirectory, _ := json.Marshal(directory)
	fixture += string(rawDirectory) + "}\n" + operations + "    expect: " + expect + "\n"
	root := fixtureProject(t, workflow, fixture)
	put(t, root, "workflows/agents/task.yaml", exampleAgent+"model: fixture-model\n")
	return root
}

func fixtureSkillOperation(events string) string {
	return "    operations:\n      - uses: agent/run\n        result: {text: 'Business output is not evidence'}\n" + events
}

func TestPluginFixtureSelectedSkillDurableEvidence(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(t.TempDir(), "not-installed"))
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "not-installed"))
	t.Setenv("ANTHROPIC_API_KEY", "ambient-must-not-be-read")
	for _, provider := range []string{"claude-sdk", "codex-app-server"} {
		for _, kind := range []string{"pair", "consumption"} {
			t.Run(provider+"/"+kind, func(t *testing.T) {
				events, count := fixtureSkillPair, 2
				arguments := "exact"
				if kind == "consumption" {
					events, count = fixtureSkillConsumption, 1
				}
				if provider == "codex-app-server" {
					arguments = ""
					events = strings.ReplaceAll(events, "arguments: exact", `arguments: ""`)
				}
				root := fixtureSkillProject(t, provider, arguments, fixtureSkillOperation(events), "{state: succeeded, invocation-count: 1, sessions: 1, worker-remaining: [31]}")
				r := fixtureReport(t, root)
				result := r.Cases[0]
				if r.Evidence != "fixture-control-flow" || len(result.Skills) != 1 || len(result.Invocations) != 1 {
					t.Fatal("missing durable selected-skill report", r)
				}
				skill, call := result.Skills[0], result.Invocations[0]
				if !skill.Complete || skill.Observations != count || len(skill.Plan) != 64 || len(skill.SourceDigest) != 64 || skill.Profile != fixtureSkillProfile(provider) || skill.Worker != call.Worker || skill.Session != call.Session || call.Invocation == "" {
					t.Fatal("controller evidence did not bind original worker, plan and session", skill, call)
				}
			})
		}
	}
}

func TestPluginFixtureSelectedSkillRejectsResultOnlyAndForeignEvidence(t *testing.T) {
	for _, variant := range []string{"result-only", "invocation-only", "call", "name", "arguments", "session", "consumption-digest", "consumption-turn", "conflict"} {
		t.Run(variant, func(t *testing.T) {
			events := fixtureSkillPair
			switch variant {
			case "result-only":
				events = ""
			case "invocation-only":
				events = strings.Split(events, "          - {key: selected-result")[0]
			case "call":
				events = strings.Replace(events, "call-id: original-call", "call-id: foreign-call", 1)
			case "name":
				events = strings.Replace(events, "name: probe", "name: foreign", 1)
			case "arguments":
				events = strings.Replace(events, "arguments: exact", "arguments: foreign", 1)
			case "session":
				events = strings.Replace(events, "session: current", "session: foreign", 1)
			case "consumption-digest":
				events = strings.Replace(fixtureSkillConsumption, "body-sha256: retained-entry", "body-sha256: foreign", 1)
			case "consumption-turn":
				events = strings.Replace(fixtureSkillConsumption, "turn-id: original-turn, ", "", 1)
			case "conflict":
				events = strings.Replace(events, "key: selected-result, kind: result", "key: selected-call, kind: result", 1)
			}
			root := fixtureSkillProject(t, "claude-sdk", "exact", fixtureSkillOperation(events), "{error: skill, invocation-count: 1, sessions: 1}")
			r := fixtureReport(t, root)
			if len(r.Cases[0].Skills) != 1 || r.Cases[0].Skills[0].Complete || r.Cases[0].State == workflows.RunStatusSucceeded {
				t.Fatal("business output completed missing or foreign skill evidence", r)
			}
		})
	}
}

func TestPluginFixtureSelectedSkillAdmissionRejectsUnsupportedControls(t *testing.T) {
	for _, variant := range []string{"profile", "model", "codex-arguments", "effort", "children"} {
		t.Run(variant, func(t *testing.T) {
			provider, want := "claude-sdk", "explicit compatible synthetic skill-profile"
			if variant == "codex-arguments" {
				provider, want = "codex-app-server", "unsupported fixture skill"
			}
			if variant == "model" {
				want = "pinned model"
			}
			if variant == "effort" {
				want = "reasoning-effort"
			}
			if variant == "children" {
				want = "unsupported fixture skill"
			}
			root := fixtureSkillProject(t, provider, "exact", "", "{error: '"+want+"', invocation-count: 0, sessions: 0}")
			if variant == "profile" {
				data, err := os.ReadFile(filepath.Join(root, "fixtures/example.yaml"))
				if err != nil {
					t.Fatal(err)
				}
				put(t, root, "fixtures/example.yaml", strings.Replace(string(data), "    skill-profile: "+fixtureClaudeSkillProfile+"\n", "", 1))
			}
			if variant == "model" {
				put(t, root, "workflows/agents/task.yaml", exampleAgent)
			}
			if variant == "effort" {
				put(t, root, "workflows/agents/task.yaml", exampleAgent+"model: fixture-model\nreasoning-effort: high\n")
			}
			if variant == "children" {
				put(t, root, "workflows/agents/task.yaml", exampleAgent+"model: claude-sonnet-4-6\n")
				put(t, root, "workflows/main.yml", `on: {workflow_call: {inputs: {selected: {type: skill, required: true}}}}
jobs:
  main:
    steps:
      - uses: agent/run
        with:
          agent: agents/task.yaml
          prompt: Work.
          skill:
            input: selected
            resources: [SKILL.md]
            evidence: {invocation: required, children: [review]}
            children: [{name: review, prompt: Review., description: Review., tools: [Read], resources: [SKILL.md], model: inherit, max-turns: 2, max-calls: 1, background: false}]
`)
			}
			r := fixtureReport(t, root)
			if len(r.Cases[0].Skills) != 0 || len(r.Cases[0].Invocations) != 0 {
				t.Fatal("unsupported selected skill started a worker turn", r)
			}
		})
	}
}

func TestPluginFixtureSelectedSkillSchemaIsStrict(t *testing.T) {
	cases := []struct{ from, to string }{
		{"skill-profile: " + fixtureClaudeSkillProfile, "skill-profile: null"},
		{"skill-profile: " + fixtureClaudeSkillProfile, "skill-profile: 123"},
		{"skill-profile: " + fixtureClaudeSkillProfile, "skill-profile: unknown"},
		{"skill-profile: " + fixtureClaudeSkillProfile, "skill-profile: " + fixtureCodexSkillProfile},
		{fixtureSkillConsumption, "        skill-events: null\n"},
		{fixtureSkillConsumption, "        skill-events: {}\n"},
		{fixtureSkillConsumption, "        skill-events:\n          - null\n"},
		{"key: consumed", "key: null"},
		{"kind: consumption", "kind: child"},
		{"session: current", "session: false"},
		{"turn-id: original-turn", "turn-id: 1"},
		{"name: probe", "name: []"},
		{"arguments: exact", "arguments: {}"},
		{"body-sha256: retained-entry", "body-sha256: null"},
		{"raw: {fixture: consumption}", "raw: null"},
		{"raw: {fixture: consumption}", "raw: []"},
		{"raw: {fixture: consumption}", "raw: 42"},
		{"raw: {fixture: consumption}", "raw: {fixture: .inf}"},
		{"raw: {fixture: consumption}", "raw: {fixture: consumption}, unexpected: value"},
	}
	for _, field := range []struct{ key, value string }{{"key", "consumed"}, {"kind", "consumption"}, {"session", "current"}, {"turn-id", "original-turn"}, {"name", "probe"}, {"arguments", "exact"}, {"body-sha256", "retained-entry"}, {"skill-profile", fixtureClaudeSkillProfile}} {
		for _, invalid := range []string{"null", "true", "123", "[]", "{}"} {
			cases = append(cases, struct{ from, to string }{field.key + ": " + field.value, field.key + ": " + invalid})
		}
	}
	cases = append(cases, struct{ from, to string }{fixtureSkillConsumption, "        skill-events:\n" + strings.Repeat(strings.TrimPrefix(fixtureSkillConsumption, "        skill-events:\n"), workflows.MaxSkillObservations+1)})
	for i, variant := range cases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			root := fixtureSkillProject(t, "claude-sdk", "exact", fixtureSkillOperation(fixtureSkillConsumption), "{state: succeeded, invocation-count: 1}")
			data, err := os.ReadFile(filepath.Join(root, "fixtures/example.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			put(t, root, "fixtures/example.yaml", strings.Replace(string(data), variant.from, variant.to, 1))
			r := Test(t.Context(), root)
			if r.Passed || len(r.Cases) != 0 || len(r.Diagnostics) != 1 || r.Diagnostics[0].Code != "fixture.invalid" {
				t.Fatal("invalid skill fixture reached execution", r)
			}
		})
	}
}

func TestPluginFixtureSelectedSkillCallIdentityTypes(t *testing.T) {
	for _, invalid := range []string{"null", "true", "123", "[]", "{}"} {
		t.Run(invalid, func(t *testing.T) {
			events := strings.Replace(fixtureSkillPair, "call-id: original-call", "call-id: "+invalid, 1)
			root := fixtureSkillProject(t, "claude-sdk", "exact", fixtureSkillOperation(events), "{state: succeeded, invocation-count: 1}")
			r := Test(t.Context(), root)
			if r.Passed || len(r.Cases) != 0 || len(r.Diagnostics) != 1 || r.Diagnostics[0].Code != "fixture.invalid" {
				t.Fatal("call identity was coerced or executed", r)
			}
		})
	}
}

func TestPluginFixtureSelectedSkillRawYAMLRejectsValueChanges(t *testing.T) {
	for name, raw := range map[string]string{
		"overflow":          "{counter: 18446744073709551617}",
		"nested-overflow":   "{nested: [{counter: 18446744073709551617}]}",
		"negative-overflow": "{counter: -9223372036854775809}",
		"rounded-decimal":   "{counter: 0.123456789012345678901}",
		"tagged-integer":    "{counter: !!float 9007199254740993}",
		"tagged-decimal":    "{counter: !!float 0.123456789012345678901}",
		"boolean-key":       "{true: value}",
		"integer-key":       "{123: value}",
		"nested-key":        "{nested: {false: value}}",
		"sequence-key":      "{nested: [{1: value}]}",
		"complex-key":       "{? [a, b]: value}",
		"timestamp":         "{value: 2026-11-28}",
		"binary":            "{value: !!binary YQ==}",
	} {
		t.Run(name, func(t *testing.T) {
			events := strings.Replace(fixtureSkillPair, "{fixture: invocation}", raw, 1)
			root := fixtureSkillProject(t, "claude-sdk", "exact", fixtureSkillOperation(events), "{state: succeeded, invocation-count: 1}")
			r := Test(t.Context(), root)
			if r.Passed || len(r.Cases) != 0 || len(r.Diagnostics) != 1 || r.Diagnostics[0].Code != "fixture.invalid" || !strings.Contains(r.Diagnostics[0].Reason, "skill-events raw") {
				t.Fatal("raw YAML changed meaning or reached case execution", r)
			}
		})
	}
}

func TestPluginFixtureSelectedSkillRawYAMLIsDurable(t *testing.T) {
	const authored = `{floats: [!!float 012, !!float -012, !!float +012, !!float 0o12, !!float -0o12, !!float +0o12, !!float 0xA, !!float -0xA, !!float +0xA, !!float 0b1010, !!float -0b1010, !!float +0b1010, !!float 1_000, !!float 0_12, !!float 0o1_2, !!float 018, !!float 010000000000000000000000, !!float 0.1, !!float 1.5e2], integers: [012, -012, +012, 0o12, -0o12, 0xA, -0xA, 0b1010, -0b1010, 1_000, 0_12, 0o1_2], large: 9007199254740993, maximum: 18446744073709551615, nested: [{octals: [012, -012, !!float 012, !!float -012], "true": current, values: [true, null, 0.1, 1.5e2, -2]}]}`
	const expected = `{"floats":[10,-10,10,10,-10,10,10,-10,10,10,-10,10,1000,10,10,18,1e+22,0.1,150],"integers":[10,-10,10,10,-10,10,-10,10,-10,1000,10,10],"large":9007199254740993,"maximum":18446744073709551615,"nested":[{"octals":[10,-10,10,-10],"true":"current","values":[true,null,0.1,150,-2]}]}`
	for _, provider := range []string{"claude-sdk", "codex-app-server"} {
		t.Run(provider, func(t *testing.T) {
			events, arguments := strings.Replace(fixtureSkillPair, "{fixture: invocation}", authored, 1), "exact"
			if provider == "codex-app-server" {
				arguments, events = "", strings.ReplaceAll(events, "arguments: exact", `arguments: ""`)
			}
			root := fixtureSkillProject(t, provider, arguments, fixtureSkillOperation(events), "{state: succeeded, invocation-count: 1}")
			captured, err := Capture(root)
			if err != nil {
				t.Fatal(err)
			}
			sources, err := readFixtures(root, captured)
			if err != nil || len(sources) != 1 {
				t.Fatal("real YAML admission failed", sources, err)
			}
			test := sources[0].test
			ports := newFixturePorts(test.Operations)
			e := &workflows.Executor{WorkspaceDir: t.TempDir(), Slots: make(chan struct{}, 1), MaxParallel: 1, Agents: &fixtureNative{ports: ports, config: fixtureConfig(provider), skillProfile: test.SkillProfile}, Actions: ports, Boundary: ports}
			e.Capacity = &workflows.Capacity{Slots: e.Slots}
			engine := &fixtureEngine{dir: t.TempDir(), executor: e, ports: ports}
			e.RoleRunner = func(raw json.RawMessage) (workflows.AgentRunner, error) { return engine.restore(raw) }
			e.ActionFactory = func(json.RawMessage) (workflows.ActionRunner, error) { return ports, nil }
			if err := engine.start(t.Context()); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := engine.close(); err != nil {
					t.Error(err)
				}
				if err := removeFixtureDirectory(engine.dir); err != nil {
					t.Error(err)
				}
			}()
			admission, err := captured.Admission(test.Skill)
			if err != nil {
				t.Fatal(err)
			}
			run, err := e.Prepare(t.Context(), workflows.RunRequest{Ref: admission.Binding.Workflow, Package: admission, Inputs: test.Inputs, RequestID: "raw-yaml"})
			if err != nil {
				t.Fatal(err)
			}
			run, err = e.Resume(t.Context(), run.ID, nil, false)
			if err != nil || run.Status != workflows.RunStatusSucceeded || ports.count() != 1 || ports.finish() != nil {
				t.Fatal("valid raw YAML did not complete its original turn", run, err)
			}
			workers, err := e.Workers.List(t.Context(), run.ID)
			if err != nil || len(workers) != 1 || workers[0].SkillEvidence == nil || workers[0].SkillEvidence.Complete(workers[0].Skill) != nil || len(workers[0].SkillEvidence.Observations) != 2 {
				t.Fatal("missing original durable callback evidence", workers, err)
			}
			observation := workers[0].SkillEvidence.Observations[0]
			if string(observation.Raw) != expected || observation.Key != "selected-call" || observation.SessionID != workers[0].SessionID || observation.Name != "probe" || observation.Arguments != arguments || observation.CallID != "original-call" {
				t.Fatal("real YAML or durable callback changed raw values or identity", observation)
			}
		})
	}
}

func TestPluginFixtureSelectedSkillCallbackStopsOnCancellation(t *testing.T) {
	ports := newFixturePorts([]FixtureOperation{{Uses: "agent/run", SkillEvents: []FixtureSkillEvent{{Kind: "invocation", Key: "first", Session: "current", CallID: "call", Name: "probe", Raw: map[string]any{}}, {Kind: "result", Key: "second", Session: "current", CallID: "call", Name: "probe", Raw: map[string]any{}}}}})
	runner := &fixtureNative{ports: ports, config: fixtureConfig("claude-sdk"), skillProfile: fixtureClaudeSkillProfile}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := 0
	_, err := runner.RunTurn(ctx, workflows.SessionRequest{AgentRequest: workflows.AgentRequest{ParentWorkerID: "worker", Skill: &workflows.SkillInvocation{}}}, func(event workflows.ProviderEvent) {
		if event.Type == "skill_evidence" {
			events++
			cancel()
		}
	})
	if !errors.Is(err, workflows.ErrProviderFailure) || events != 1 {
		t.Fatal("script continued after controller cancellation", events, err)
	}
}

func TestPluginFixtureSelectedSkillSnapshotsAndRedaction(t *testing.T) {
	ports := newFixturePorts(nil)
	engine := &fixtureEngine{ports: ports}
	runner := &fixtureNative{ports: ports, config: fixtureConfig("claude-sdk"), skillProfile: fixtureClaudeSkillProfile, policyProfile: fixtureReadOnlyProfile}
	raw, err := runner.PinRoles(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	restored, err := engine.restore(raw)
	if err != nil || restored.skillProfile != runner.skillProfile || restored.policyProfile != runner.policyProfile || !reflect.DeepEqual(restored.config, runner.config) {
		t.Fatal("synthetic profiles did not survive strict restoration", restored, err)
	}
	for _, changed := range []string{strings.Replace(string(raw), fixtureClaudeSkillProfile, "provider-certified-profile", 1), strings.TrimSuffix(string(raw), "}") + `,"unknown":true}`} {
		if _, err := engine.restore([]byte(changed)); err == nil {
			t.Fatal("changed skill profile or unknown snapshot field accepted")
		}
	}
	result := FixtureResult{Skills: []FixtureSkillState{{Worker: "sensitive", Session: "sensitive", Plan: "sensitive", Profile: "sensitive", SourceDigest: "sensitive", Complete: true}}}
	safe, err := redactFixtureResult(result, errors.New("sensitive"), map[string]string{"token": "sensitive"})
	encoded, marshalErr := json.Marshal(safe)
	if err == nil || marshalErr != nil || strings.Contains(string(encoded), "sensitive") || strings.Contains(err.Error(), "sensitive") {
		t.Fatal("durable skill summary escaped redaction", string(encoded), err, marshalErr)
	}
}

func TestPluginFixtureSelectedSkillAdmissionOwnsControls(t *testing.T) {
	plan := &workflows.SkillInvocation{Version: workflows.SkillAdmissionVersion, Model: "fixture-model", Workspace: t.TempDir(), Binding: workflows.SkillBinding{Version: workflows.SkillAdmissionVersion, Assets: &workflows.AssetBundle{Entries: []workflows.AssetEntry{{Path: "SKILL.md"}}}}, Resources: []string{"reference.txt"}}
	runner := &fixtureNative{config: fixtureConfig("claude-sdk"), skillProfile: fixtureClaudeSkillProfile}
	admitted, err := runner.AdmitSkillTask(plan)
	if err != nil || admitted.Profile != fixtureClaudeSkillProfile || !admitted.ContinuationRequiresEvidence || plan.Profile != "" || plan.ContinuationRequiresEvidence {
		t.Fatal("fresh admission rewrote or omitted original controls", admitted, plan, err)
	}
	admitted.Resources[0] = "changed"
	admitted.Binding.Assets.Entries[0].Path = "changed"
	if plan.Resources[0] != "reference.txt" || plan.Binding.Assets.Entries[0].Path != "SKILL.md" {
		t.Fatal("admission borrowed mutable source slices", plan)
	}
	for _, variant := range []string{"effort", "resolved-effort", "tools", "child", "profile", "continuation", "runtime-authority"} {
		t.Run(variant, func(t *testing.T) {
			copy := *plan
			fresh := &fixtureNative{config: fixtureConfig("claude-sdk"), skillProfile: fixtureClaudeSkillProfile}
			switch variant {
			case "effort":
				copy.Effort = "high"
			case "resolved-effort":
				copy.ResolvedEffort = "high"
			case "tools":
				copy.EffectiveTools = []string{"Read"}
			case "child":
				copy.Children = []workflows.SkillChild{{Name: "review"}}
			case "profile":
				copy.Profile = "claude-sdk@0.3.322/local-skill-v1"
			case "continuation":
				copy.ContinuationRequiresEvidence = true
			case "runtime-authority":
				role := fresh.config.Agents["claude"]
				role.Tools = []string{"Read"}
				fresh.config.Agents["claude"] = role
			}
			if _, err := fresh.AdmitSkillTask(&copy); err == nil {
				t.Fatal("unsupported controls admitted", variant)
			}
		})
	}
}

func TestPluginFixtureSelectedSkillReadsRetainedBytes(t *testing.T) {
	root, body := t.TempDir(), "original retained bytes"
	put(t, root, "skills/probe/SKILL.md", body)
	sum := sha256.Sum256([]byte(body))
	digest := hex.EncodeToString(sum[:])
	q := workflows.SessionRequest{AgentRequest: workflows.AgentRequest{SkillRoot: root, Skill: &workflows.SkillInvocation{Binding: workflows.SkillBinding{Entry: "skills/probe/SKILL.md", Assets: &workflows.AssetBundle{Entries: []workflows.AssetEntry{{Path: "skills/probe/SKILL.md", Kind: "file", SHA256: digest}}}}}}}
	if got, err := retainedSkillDigest(q); err != nil || got != digest {
		t.Fatal("consumption did not read original retained entry", got, err)
	}
	put(t, root, "skills/probe/SKILL.md", "mutated bytes")
	if _, err := retainedSkillDigest(q); err == nil {
		t.Fatal("consumption trusted manifest without reading actual bytes")
	}
}

func TestPluginFixtureSelectedSkillEventsRequireBindingAndPreserveRaw(t *testing.T) {
	ports := newFixturePorts(nil)
	runner := &fixtureNative{ports: ports}
	events := []FixtureSkillEvent{{Key: "call", Kind: "invocation", Session: "current", CallID: "original", Name: "probe", Raw: map[string]any{"integer": json.Number("9007199254740993"), "literal": "current"}}}
	if err := runner.emitSkillEvents(t.Context(), workflows.SessionRequest{}, "session", events, func(workflows.ProviderEvent) { t.Fatal("unbound event emitted") }); err == nil || ports.finish() == nil {
		t.Fatal("unbound event did not fail the fixture boundary")
	}
	q := workflows.SessionRequest{AgentRequest: workflows.AgentRequest{Skill: &workflows.SkillInvocation{}}}
	if err := runner.emitSkillEvents(t.Context(), q, "session", events, func(event workflows.ProviderEvent) {
		raw, err := json.Marshal(event.Data)
		if err != nil || !strings.Contains(string(raw), "9007199254740993") || !strings.Contains(string(raw), `"literal":"current"`) || event.Data["session_id"] != "session" {
			t.Fatal("observation rounded raw data or expanded arbitrary sentinels", string(raw), err)
		}
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPluginFixtureSelectedSkillRejectsCredentialEvidence(t *testing.T) {
	events := strings.Replace(fixtureSkillPair, "raw: {fixture: invocation}", "raw: {fixture: synthetic-sensitive-value}", 1)
	root := fixtureSkillProject(t, "claude-sdk", "exact", fixtureSkillOperation(events), "{error: credential, invocation-count: 1}")
	data, err := os.ReadFile(filepath.Join(root, "fixtures/example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	put(t, root, "fixtures/example.yaml", strings.Replace(string(data), "    skill: sample", "    secrets: {token: synthetic-sensitive-value}\n    skill: sample", 1))
	r := fixtureReport(t, root)
	raw, err := json.Marshal(r)
	if err != nil || strings.Contains(string(raw), "synthetic-sensitive-value") || len(r.Cases[0].Skills) != 1 || r.Cases[0].Skills[0].Complete {
		t.Fatal("credential-bearing evidence escaped rejection/redaction", string(raw), err)
	}
}

func TestPluginFixtureSelectedSkillCannotReplaceNativePolicyReceipt(t *testing.T) {
	for _, receipt := range []bool{true, false} {
		t.Run("mixed/"+strconv.FormatBool(receipt), func(t *testing.T) {
			operations := fixtureSkillOperation(fixtureSkillPair)
			if receipt {
				operations += "        " + strings.Replace(fixturePolicyReceipt, "formatting-tool: true", "formatting-tool: false", 1) + "\n"
			}
			root := fixtureSkillProject(t, "claude-sdk", "exact", operations, "{error: 'native read-only tasks cannot invoke supplied skills', invocation-count: 0, sessions: 0}")
			put(t, root, "workflows/agents/task.yaml", exampleAgent+"model: fixture-model\ntool-policy: read-only\n")
			data, err := os.ReadFile(filepath.Join(root, "fixtures/example.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			put(t, root, "fixtures/example.yaml", strings.Replace(string(data), "    skill-profile:", "    native-policy-profile: "+fixtureReadOnlyProfile+"\n    skill-profile:", 1))
			r := Test(t.Context(), root)
			if r.Passed || len(r.Cases) != 1 || len(r.Diagnostics) != 1 || r.Diagnostics[0].Reason != "unused fixture operation 1 (agent/run)" || r.Cases[0].State != "" || r.Cases[0].InvocationCount != 0 || len(r.Cases[0].Invocations) != 0 || len(r.Cases[0].Skills) != 0 {
				t.Fatal("mixed native policy and supplied skill reached dispatch", r)
			}
		})
	}
	for _, variant := range []string{"typed-receipt", "model-only", "skill-events", "skill-events-with-receipt"} {
		t.Run("native/"+variant, func(t *testing.T) {
			operations := "    operations:\n      - uses: agent/run\n        result: {text: done, tool_policy: {grant: {mode: MODEL_FORGED}}}\n"
			expect := "{state: succeeded, invocation-count: 1, sessions: 1}"
			if variant == "typed-receipt" || variant == "skill-events-with-receipt" {
				operations += "        " + strings.Replace(fixturePolicyReceipt, "formatting-tool: true", "formatting-tool: false", 1) + "\n"
			} else {
				expect = "{error: 'native task grant', invocation-count: 1, sessions: 1}"
			}
			if strings.HasPrefix(variant, "skill-events") {
				operations += fixtureSkillPair
			}
			root := fixturePolicyProject(t, `on:
  workflow_call:
    outputs: {policy: {value: '${{ jobs.main.outputs.policy }}'}}
jobs:
  main:
    outputs: {policy: '${{ steps.native.outputs.tool_policy }}'}
    steps:
      - id: native
        uses: agent/run
        with: {agent: agents/task.yaml, prompt: Work.}
`, "schema-version: 1\ncases:\n  - name: native\n    skill: sample\n    runtime: claude-sdk\n    native-policy-profile: "+fixtureReadOnlyProfile+"\n    skill-profile: "+fixtureClaudeSkillProfile+"\n"+operations+"    expect: "+expect+"\n")
			r := Test(t.Context(), root)
			if strings.HasPrefix(variant, "skill-events") {
				if r.Passed || len(r.Diagnostics) != 1 || !strings.Contains(r.Diagnostics[0].Reason, "fixture skill events have no admitted selected skill") {
					t.Fatal("unbound skill events supplied native authority", r)
				}
			} else if !r.Passed {
				t.Fatal("native receipt control failed", r)
			}
			if len(r.Cases) != 1 || len(r.Cases[0].Skills) != 0 || len(r.Cases[0].Invocations) != 1 {
				t.Fatal("native control did not reach exactly one original turn", r)
			}
			policy := r.Cases[0].Invocations[0].NativePolicy
			if policy == nil || policy.Mode != "read-only" || policy.Provider != "claude-sdk" || policy.Profile != fixtureReadOnlyProfile || policy.NativeTools == nil || len(policy.NativeTools) != 0 {
				t.Fatal("native control changed admitted empty authority", policy)
			}
			if variant == "typed-receipt" {
				raw, err := json.Marshal(r.Cases[0].Outputs["policy"])
				var evidence workflows.NativeTaskPolicyEvidence
				if err != nil || json.Unmarshal(raw, &evidence) != nil || !reflect.DeepEqual(evidence.Grant, *policy) || evidence.Agent != r.Cases[0].Invocations[0].Worker || evidence.InvocationID != r.Cases[0].Invocations[0].Invocation || evidence.TaskAttemptID == "" || evidence.SessionFingerprint != workflows.NativeTaskSessionFingerprint(r.Cases[0].Invocations[0].Session) || evidence.FormattingTool {
					t.Fatal("typed receipt lost its exact original authority or turn", string(raw), err)
				}
			}
			encoded, err := json.Marshal(r.Cases[0].Outputs)
			if err != nil || strings.Contains(string(encoded), "MODEL_FORGED") || variant != "typed-receipt" && r.Cases[0].State == workflows.RunStatusSucceeded {
				t.Fatal("model output or skill events fabricated a policy receipt", r, err)
			}
		})
	}
}
