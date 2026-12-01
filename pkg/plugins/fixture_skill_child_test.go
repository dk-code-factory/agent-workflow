package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"gopkg.in/yaml.v3"
)

const fixtureChildOutput = "Full original child output.\nSecond exact output line: 42."
const fixtureChildResourceText = "Original retained reference.\nSecond retained resource line.\n"
const fixtureChildPrompt = "Read reference.txt and return the full result."

func fixtureChildObservation(kind string, raw map[string]any) *FixtureChildObservation {
	raw["session_id"] = "current"
	o := &FixtureChildObservation{Key: kind, Kind: kind, Session: "current", ParentCallID: "agent-call", ChildID: "child-1", Name: "review", Type: "aw-child-review", Raw: raw}
	if kind == "task" {
		o.Key = fmt.Sprint(raw["subtype"])
	}
	if kind == "permit" || kind == "parent_terminal" {
		o.ChildID = ""
	}
	return o
}

func fixtureChildUsage(input, output int) map[string]any {
	return map[string]any{"input_tokens": input, "output_tokens": output, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}
}

func fixtureChildScript() []FixtureSkillChildEvent {
	args := map[string]any{"subagent_type": "aw-child-review", "prompt": fixtureChildPrompt, "description": "Read the original reference.", "run_in_background": false}
	permit := fixtureChildObservation("permit", map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Agent", "tool_use_id": "agent-call", "tool_input": args, "effort": map[string]any{"level": "high"}})
	permit.ParentMessage = map[string]any{"type": "assistant", "session_id": "current", "parent_tool_use_id": nil, "message": map[string]any{"id": "parent-message", "role": "assistant", "model": "claude-sonnet-4-6", "content": []any{map[string]any{"type": "tool_use", "id": "agent-call", "name": "Agent", "input": args}}}}
	observe := func(o *FixtureChildObservation) FixtureSkillChildEvent { return FixtureSkillChildEvent{Observe: o} }
	message := func(id string, content []any, usage map[string]any) *FixtureChildObservation {
		o := fixtureChildObservation("message", map[string]any{"type": "assistant", "agent_id": "child-1", "subagent_type": "aw-child-review", "parent_tool_use_id": "agent-call", "message": map[string]any{"id": id, "role": "assistant", "model": "claude-sonnet-4-6", "content": content, "usage": usage}})
		o.Key = id
		return o
	}
	readResult := fixtureChildObservation("message", map[string]any{"type": "user", "agent_id": "child-1", "subagent_type": "aw-child-review", "parent_tool_use_id": "agent-call", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "read-call"}}}})
	readResult.Key = "read-result"
	terminal := fixtureChildObservation("parent_terminal", map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": "Original parent terminal.", "usage": fixtureChildUsage(48, 9), "total_cost_usd": 0.000465, "modelUsage": map[string]any{"claude-sonnet-4-6": map[string]any{"inputTokens": 80, "outputTokens": 15, "cacheReadInputTokens": 0, "cacheCreationInputTokens": 0, "costUSD": 0.000465, "canonicalModel": "claude-sonnet-4-6", "provider": "firstParty", "costBasis": "list"}}})
	return []FixtureSkillChildEvent{
		{Authorize: permit},
		observe(fixtureChildObservation("start", map[string]any{"hook_event_name": "SubagentStart", "agent_id": "child-1", "agent_type": "aw-child-review"})),
		observe(fixtureChildObservation("task", map[string]any{"type": "system", "subtype": "task_started", "task_id": "child-1", "run_id": "task-run", "tool_use_id": "agent-call", "subagent_type": "aw-child-review", "is_backgrounded": false, "spawn_depth": 1, "task_type": "local_agent", "prompt": fixtureChildPrompt, "description": "Read the original reference."})),
		observe(message("child-message-1", []any{map[string]any{"type": "tool_use", "id": "read-call", "name": "Read", "input": map[string]any{"file_path": "reference.txt"}}}, fixtureChildUsage(16, 0))),
		{RetainedRead: &FixtureChildRead{Resource: "reference.txt", Observation: *readResult}},
		observe(message("child-message-2", []any{map[string]any{"type": "text", "text": fixtureChildOutput}}, fixtureChildUsage(16, 6))),
		observe(fixtureChildObservation("stop", map[string]any{"hook_event_name": "SubagentStop", "agent_id": "child-1", "agent_type": "aw-child-review", "effort": map[string]any{"level": "high"}, "last_assistant_message": fixtureChildOutput})),
		observe(fixtureChildObservation("task", map[string]any{"type": "system", "subtype": "task_notification", "task_id": "child-1", "run_id": "task-run", "tool_use_id": "agent-call", "status": "completed"})),
		observe(fixtureChildObservation("result", map[string]any{"type": "user", "parent_tool_use_id": nil, "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "agent-call"}}}, "tool_use_result": map[string]any{"agentId": "child-1", "agentType": "aw-child-review", "status": "completed", "resolvedModel": "claude-sonnet-4-6", "prompt": fixtureChildPrompt, "content": []any{map[string]any{"type": "text", "text": fixtureChildOutput}}, "usage": fixtureChildUsage(32, 6)}})),
		observe(terminal),
	}
}

func fixtureChildProject(t *testing.T, events []FixtureSkillChildEvent) string {
	t.Helper()
	root := fixtureSkillProject(t, "claude-sdk", "exact", "", "{state: succeeded, invocation-count: 1, sessions: 1, worker-remaining: [31]}")
	data, err := os.ReadFile(filepath.Join(root, "fixtures/example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var suite FixtureSuite
	if err := yaml.Unmarshal(data, &suite); err != nil {
		t.Fatal(err)
	}
	c := &suite.Cases[0]
	c.SkillProfile = fixtureChildProfile
	directory := c.Inputs["selected"].(map[string]any)["directory"].(string)
	put(t, directory, "reference.txt", fixtureChildResourceText)
	c.Operations = []FixtureOperation{{Uses: "agent/run", Result: map[string]any{"text": "Business text is not child evidence"}, SkillEvents: []FixtureSkillEvent{{Key: "parent-consumption", Kind: "consumption", Session: "current", TurnID: "parent-turn", Name: "probe", Arguments: "exact", BodySHA256: "retained-entry", Raw: map[string]any{"fixture": "original"}}}, SkillChildEvents: events}}
	data, err = yaml.Marshal(suite)
	if err != nil {
		t.Fatal(err)
	}
	put(t, root, "fixtures/example.yaml", string(data))
	put(t, root, "workflows/agents/task.yaml", exampleAgent+"model: claude-sonnet-4-6\n")
	put(t, root, "workflows/main.yml", `on: {workflow_call: {inputs: {selected: {type: skill, required: true}}}}
jobs:
  main:
    steps:
      - id: selected
        uses: agent/run
        with:
          agent: agents/task.yaml
          prompt: Work.
          skill:
            input: selected
            arguments: exact
            resources: [reference.txt]
            evidence: {invocation: required, children: [review]}
            children: [{name: review, prompt: "`+fixtureChildPrompt+`", description: Read the original reference., tools: [Read], resources: [reference.txt], model: inherit, max-turns: 2, max-calls: 1, background: false}]
`)
	return root
}

func TestPluginFixtureChildOriginalDurableCompletion(t *testing.T) {
	t.Parallel()
	root := fixtureChildProject(t, fixtureChildScript())
	r := fixtureReport(t, root)
	if len(r.Cases[0].Skills) != 1 || !r.Cases[0].Skills[0].Complete || r.Cases[0].Skills[0].Profile != fixtureChildProfile {
		t.Fatal(r)
	}
	engine, prepared, source := prepareSkillFixture(t, root)
	directory := source.test.Inputs["selected"].(map[string]any)["directory"].(string)
	if err := os.RemoveAll(directory); err != nil {
		t.Fatal(err)
	}
	reopenSkillFixture(t, engine)
	run, err := engine.executor.Resume(t.Context(), prepared.ID, nil, false)
	if err != nil || run.Status != workflows.RunStatusSucceeded {
		t.Fatal(run, err)
	}
	workers, err := engine.executor.Workers.List(t.Context(), run.ID)
	if err != nil || len(workers) != 1 {
		t.Fatal(workers, err)
	}
	w := workers[0]
	messages, err := engine.executor.Workers.Messages(t.Context(), run.ID, w.ID)
	if err != nil || len(messages) != 1 || messages[0].Status != workflows.RunStatusSucceeded || messages[0].Result.Outputs["text"] != "Business text is not child evidence" {
		t.Fatal(messages, err)
	}
	rows, err := engine.store.ToolCalls(t.Context(), run.ID, false)
	if err != nil || len(rows) != 1 || rows[0].Status != "completed" || rows[0].Server != "native-skill-child" || rows[0].Tool != "aw-child-review" || rows[0].RunID != run.ID || len(w.SkillChildPermits) != 1 || w.SkillTurnUncertain || w.Remaining != 31 || rows[0].CallID != "agent-call" || rows[0].InvocationID != messages[0].ID || w.SkillChildPermits[0].InvocationID != messages[0].ID || rows[0].ArgumentFingerprint != w.SkillChildPermits[0].Fingerprint {
		t.Fatal(w, rows, err)
	}
	var completed []workflows.SkillChildObservation
	if err := json.Unmarshal(rows[0].Result, &completed); err != nil || !reflect.DeepEqual(completed, w.SkillEvidence.Children) {
		t.Fatal("tool row lost full original child output evidence", completed, err)
	}
	full, read := false, false
	for _, observation := range w.SkillEvidence.Children {
		var raw map[string]any
		if err := json.Unmarshal(observation.Raw, &raw); err != nil {
			t.Fatal(err)
		}
		if observation.Kind == "result" {
			full = fixtureObject(fixtureArray(fixtureObject(raw["tool_use_result"])["content"])[0])["text"] == fixtureChildOutput
		}
		if observation.Key == "read-result" {
			read = fixtureObject(fixtureArray(fixtureObject(raw["message"])["content"])[0])["content"] == fixtureChildResourceText
		}
	}
	usage, err := engine.store.Usage(t.Context(), run.ID)
	if !full || !read || err != nil || !usage.Summary.Complete || usage.Summary.InputTokens == nil || *usage.Summary.InputTokens != 80 || usage.Summary.OutputTokens == nil || *usage.Summary.OutputTokens != 15 || usage.Summary.CostUSD == nil || *usage.Summary.CostUSD != 0.000465 {
		t.Fatal(full, read, usage, err)
	}
	original := skillFixtureRecords(t, engine, run.ID)
	reopenSkillFixture(t, engine)
	if _, err := engine.executor.Resume(t.Context(), run.ID, nil, false); err != nil || engine.ports.count() != 1 || !reflect.DeepEqual(original, skillFixtureRecords(t, engine, run.ID)) || engine.ports.finish() != nil {
		t.Fatal("completed reopen replaced original execution", err)
	}
	after, err := engine.store.ToolCalls(t.Context(), run.ID, false)
	if err != nil || !reflect.DeepEqual(rows, after) {
		t.Fatal("completed reopen changed original child row", rows, after, err)
	}
}

func TestPluginFixtureChildMissingOrChangedEvidenceRetainsOriginalHold(t *testing.T) {
	t.Parallel()
	variants := []string{"permit", "start", "task-start", "read-call", "read-output", "trailing-read", "final-message", "stop", "task-end", "result", "parent_terminal", "summary", "model", "effort", "parent", "session", "child", "task-run", "background", "extra-turn", "extra-tool", "read-resource", "read-call-id", "second-permit", "second-call", "second-options", "permit-parent", "permit-model", "permit-options", "permit-session", "authorization-before-skill", "credential"}
	for _, variant := range variants {
		t.Run(variant, func(t *testing.T) {
			events := fixtureChildScript()
			drop := map[string]int{"permit": 0, "start": 1, "task-start": 2, "read-call": 3, "read-output": 4, "final-message": 5, "stop": 6, "task-end": 7, "result": 8, "parent_terminal": 9}
			if index, exists := drop[variant]; exists {
				events = append(events[:index], events[index+1:]...)
			}
			switch variant {
			case "summary":
				fixtureObject(events[8].Observe.Raw["tool_use_result"])["content"] = []any{map[string]any{"type": "text", "text": "summary-only"}}
			case "model":
				fixtureObject(events[5].Observe.Raw["message"])["model"] = "foreign-model"
			case "effort":
				fixtureObject(events[6].Observe.Raw["effort"])["level"] = "low"
			case "parent":
				events[1].Observe.ParentCallID = "foreign-parent"
			case "session":
				events[1].Observe.Raw["session_id"] = "foreign-session"
			case "child":
				events[1].Observe.ChildID = "foreign-child"
			case "task-run":
				events[7].Observe.Raw["run_id"] = "foreign-run"
			case "background":
				events[2].Observe.Raw["is_backgrounded"] = true
			case "extra-turn":
				copy := *events[5].Observe
				copy.Key = "extra-message"
				raw, _ := json.Marshal(copy.Raw)
				_ = json.Unmarshal(raw, &copy.Raw)
				fixtureObject(copy.Raw["message"])["id"] = "extra-message"
				events = append(events[:6], append([]FixtureSkillChildEvent{{Observe: &copy}}, events[6:]...)...)
			case "extra-tool":
				fixtureObject(fixtureArray(fixtureObject(events[3].Observe.Raw["message"])["content"])[0])["name"] = "Bash"
			case "read-resource":
				events[4].RetainedRead.Resource = "../outside.txt"
			case "read-call-id":
				fixtureObject(fixtureArray(fixtureObject(events[4].RetainedRead.Observation.Raw["message"])["content"])[0])["tool_use_id"] = "foreign-read"
			case "trailing-read":
				duplicate := fixtureChildScript()[4]
				duplicate.RetainedRead.Observation.Key = "read-result-2"
				events = append(events, duplicate)
			case "second-permit", "second-call", "second-options":
				duplicate := fixtureChildScript()[0]
				if variant == "second-call" {
					duplicate.Authorize.ParentCallID = "replacement-call"
				}
				if variant == "second-options" {
					fixtureObject(duplicate.Authorize.Raw["tool_input"])["prompt"] = "replacement prompt"
				}
				events = append(events[:1], append([]FixtureSkillChildEvent{duplicate}, events[1:]...)...)
			case "permit-parent":
				events[0].Authorize.ParentMessage = nil
			case "permit-model":
				fixtureObject(events[0].Authorize.ParentMessage["message"])["model"] = "foreign-model"
			case "permit-options":
				fixtureObject(events[0].Authorize.Raw["tool_input"])["model"] = "foreign-model"
			case "permit-session":
				events[0].Authorize.Raw["session_id"] = "foreign-session"
			case "credential":
				events[5].Observe.Raw["synthetic"] = "sensitive-child-value"
			}
			root := fixtureChildProject(t, events)
			if variant == "authorization-before-skill" {
				editFixtureChildCase(t, root, func(c *FixtureCase) { c.Operations[0].SkillEvents = nil })
			}
			if variant == "credential" {
				editFixtureChildCase(t, root, func(c *FixtureCase) { c.Secrets = map[string]string{"token": "sensitive-child-value"} })
			}
			engine, prepared, source := prepareSkillFixture(t, root)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			run, err := engine.executor.Resume(ctx, prepared.ID, source.test.Secrets, false)
			if err == nil || ctx.Err() != nil || run != nil && run.Status == workflows.RunStatusSucceeded || engine.ports.count() != 1 {
				t.Fatal("incomplete child succeeded or did not reach original turn", run, err)
			}
			workers, err := engine.executor.Workers.List(t.Context(), prepared.ID)
			if err != nil || len(workers) != 1 {
				t.Fatal(workers, err)
			}
			w := workers[0]
			messages, err := engine.executor.Workers.Messages(t.Context(), prepared.ID, w.ID)
			if err != nil || len(messages) != 1 || messages[0].Status != workflows.RunStatusFailed || w.Remaining != 31 || !w.SkillTurnUncertain {
				t.Fatal("original failed waiter/allowance/hold lost", w, messages, err)
			}
			want := 1
			if variant == "permit" || strings.HasPrefix(variant, "permit-") || variant == "authorization-before-skill" {
				want = 0
			}
			rows, err := engine.store.ToolCalls(t.Context(), prepared.ID, true)
			if err != nil || len(w.SkillChildPermits) != want || len(rows) != want || want == 1 && (rows[0].Status == "completed" || rows[0].InvocationID != messages[0].ID || rows[0].CallID != "agent-call") {
				t.Fatal("original authorization replaced or falsely completed", w, rows, err)
			}
			if variant == "read-output" || variant == "trailing-read" {
				usage, err := engine.store.Usage(t.Context(), prepared.ID)
				if err != nil || usage.Summary.Complete || usage.Summary.CostComplete || usage.Summary.InputTokens == nil || *usage.Summary.InputTokens != 80 || usage.Summary.OutputTokens == nil || *usage.Summary.OutputTokens != 15 || usage.Summary.KnownCostUSD == nil || *usage.Summary.KnownCostUSD != 0.000465 {
					t.Fatal("invalid retained Read script lost known terminal charges or cleared incomplete hold", usage, err)
				}
			}
			if variant == "credential" {
				report, marshalErr := json.Marshal(Test(t.Context(), root))
				if marshalErr != nil || strings.Contains(string(report), "sensitive-child-value") {
					t.Fatal("child evidence escaped report redaction", string(report), marshalErr)
				}
			}
			if _, err := engine.executor.Workers.Send(t.Context(), prepared.ID, w.ID, "replacement", "Retry"); err == nil {
				t.Fatal("failed original child allowed replacement")
			}
			reopenSkillFixture(t, engine)
			if _, err := engine.executor.Resume(t.Context(), prepared.ID, source.test.Secrets, true); err == nil || engine.ports.count() != 1 {
				t.Fatal("reopen reset original permit or dispatched replacement", err)
			}
		})
	}
}

func editFixtureChildCase(t *testing.T, root string, edit func(*FixtureCase)) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "fixtures/example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var suite FixtureSuite
	if err := yaml.Unmarshal(data, &suite); err != nil {
		t.Fatal(err)
	}
	edit(&suite.Cases[0])
	data, err = yaml.Marshal(suite)
	if err != nil {
		t.Fatal(err)
	}
	put(t, root, "fixtures/example.yaml", string(data))
}

func TestPluginFixtureChildAccountingPreservesKnownCharges(t *testing.T) {
	t.Parallel()
	for _, variant := range []string{"cost", "model", "count", "floor", "conflict", "api-error"} {
		t.Run(variant, func(t *testing.T) {
			events := fixtureChildScript()
			terminal := events[9].Observe.Raw
			model := fixtureObject(fixtureObject(terminal["modelUsage"])["claude-sonnet-4-6"])
			switch variant {
			case "cost":
				delete(terminal, "total_cost_usd")
			case "model":
				model["canonicalModel"] = "foreign-model"
			case "count":
				delete(model, "outputTokens")
			case "floor":
				model["inputTokens"] = 64
			case "conflict":
				terminal["total_cost_usd"] = 0.0001
			case "api-error":
				terminal["api_error"] = "synthetic failure"
			}
			engine, prepared, _ := prepareSkillFixture(t, fixtureChildProject(t, events))
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if _, err := engine.executor.Resume(ctx, prepared.ID, nil, false); err == nil || ctx.Err() != nil {
				t.Fatal("incomplete accounting completed")
			}
			usage, err := engine.store.Usage(t.Context(), prepared.ID)
			if err != nil || usage.Summary.Complete || usage.Summary.CostComplete || usage.Summary.InputTokens == nil || *usage.Summary.InputTokens < 80 || usage.Summary.OutputTokens == nil || *usage.Summary.OutputTokens < 15 || usage.Summary.KnownCostUSD == nil || *usage.Summary.KnownCostUSD < 0.000465 {
				t.Fatal("original known charges were lost or certified complete", usage, err)
			}
			workers, err := engine.executor.Workers.List(t.Context(), prepared.ID)
			if err != nil || len(workers) != 1 || !workers[0].SkillTurnUncertain || len(workers[0].SkillChildPermits) != 1 || workers[0].Remaining != 31 {
				t.Fatal(workers, err)
			}
			rows, err := engine.store.ToolCalls(t.Context(), prepared.ID, true)
			if err != nil || len(rows) != 1 || rows[0].Status == "completed" {
				t.Fatal("accounting failure cleared original child hold", rows, err)
			}
		})
	}
}

func TestPluginFixtureChildAdmissionAndSchemaRestrictions(t *testing.T) {
	t.Parallel()
	for _, variant := range []string{"codex", "model", "effort", "policy", "background", "turns", "calls", "tool", "resource", "profile"} {
		t.Run("admission/"+variant, func(t *testing.T) {
			root := fixtureChildProject(t, nil)
			if variant == "codex" || variant == "profile" {
				editFixtureChildCase(t, root, func(c *FixtureCase) {
					if variant == "codex" {
						c.Runtime = "codex-app-server"
					} else {
						c.SkillProfile = fixtureClaudeSkillProfile
					}
					c.Operations = nil
				})
			} else {
				file, from, to := "workflows/main.yml", "background: false", "background: true"
				switch variant {
				case "model":
					file, from, to = "workflows/agents/task.yaml", "claude-sonnet-4-6", "foreign-model"
				case "effort":
					file, from, to = "workflows/agents/task.yaml", "model:", "reasoning-effort: high\nmodel:"
				case "policy":
					file, from, to = "workflows/agents/task.yaml", "model:", "tool-policy: read-only\nmodel:"
				case "turns":
					from, to = "max-turns: 2", "max-turns: 3"
				case "calls":
					from, to = "max-calls: 1", "max-calls: 2"
				case "tool":
					from, to = "tools: [Read]", "tools: [Bash]"
				case "resource":
					from, to = "resources: [reference.txt], model:", "resources: [../outside], model:"
				}
				data, err := os.ReadFile(filepath.Join(root, file))
				if err != nil {
					t.Fatal(err)
				}
				put(t, root, file, strings.Replace(string(data), from, to, 1))
			}
			r := Test(t.Context(), root)
			if r.Passed || len(r.Diagnostics) == 0 || len(r.Cases) != 0 && (r.Cases[0].InvocationCount != 0 || len(r.Cases[0].Skills) != 0) {
				t.Fatal("unsupported child controls reached dispatch", r)
			}
		})
	}
	for _, variant := range []string{"union", "null", "identity", "raw", "parent", "observe-permit", "forged-read", "metadata", "overflow", "unknown", "raw-fraction", "parent-fraction", "raw-tagged-integer", "parent-tagged-integer", "raw-overflow", "parent-overflow", "raw-timestamp", "parent-timestamp", "raw-key", "parent-key"} {
		t.Run("schema/"+variant, func(t *testing.T) {
			root := fixtureChildProject(t, fixtureChildScript())
			editFixtureChildCase(t, root, func(c *FixtureCase) {
				op := &c.Operations[0]
				switch variant {
				case "union":
					op.SkillChildEvents[0].Observe = op.SkillChildEvents[0].Authorize
				case "observe-permit":
					op.SkillChildEvents[0].Observe, op.SkillChildEvents[0].Authorize = op.SkillChildEvents[0].Authorize, nil
				case "forged-read":
					read := op.SkillChildEvents[4].RetainedRead
					op.SkillChildEvents[4] = FixtureSkillChildEvent{Observe: &read.Observation}
				case "metadata":
					op.Result["usage_counter_basis"] = workflows.ClaudeChildUsageBasis
				case "overflow":
					op.SkillChildEvents = make([]FixtureSkillChildEvent, workflows.MaxSkillObservations+1)
				}
			})
			data, err := os.ReadFile(filepath.Join(root, "fixtures/example.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			text := string(data)
			targets := map[string][2]string{"null": {"authorize", "null"}, "identity": {"parent-call-id", "123"}, "raw": {"raw", "null"}, "parent": {"parent-message", "false"}, "raw-fraction": {"raw", "{nested: [{counter: 80.000000000000000001}]}"}, "parent-fraction": {"parent-message", "{nested: [{counter: 80.000000000000000001}]}"}, "raw-tagged-integer": {"raw", "{nested: [{counter: !!float 9007199254740993}]}"}, "parent-tagged-integer": {"parent-message", "{nested: [{counter: !!float 9007199254740993}]}"}, "raw-overflow": {"raw", "{nested: [{counter: 18446744073709551617}]}"}, "parent-overflow": {"parent-message", "{nested: [{counter: 18446744073709551617}]}"}, "raw-timestamp": {"raw", "{nested: [{counter: 2026-11-28}]}"}, "parent-timestamp": {"parent-message", "{nested: [{counter: 2026-11-28}]}"}, "raw-key": {"raw", "{nested: [{counter: {true: value}}]}"}, "parent-key": {"parent-message", "{nested: [{counter: {true: value}}]}"}}
			if target, exists := targets[variant]; exists {
				var document yaml.Node
				if err := yaml.Unmarshal(data, &document); err != nil {
					t.Fatal(err)
				}
				var find func(*yaml.Node, string) *yaml.Node
				find = func(n *yaml.Node, key string) *yaml.Node {
					if n.Kind == yaml.MappingNode {
						for i := 0; i+1 < len(n.Content); i += 2 {
							if n.Content[i].Value == key {
								return n.Content[i+1]
							}
						}
					}
					for _, child := range n.Content {
						if found := find(child, key); found != nil {
							return found
						}
					}
					return nil
				}
				child := find(&document, "skill-child-events")
				field := find(child, target[0])
				if field == nil {
					t.Fatal("missing authored child schema field", target[0])
				}
				if err := yaml.Unmarshal([]byte(target[1]), field); err != nil {
					t.Fatal(err)
				}
				*field = *field.Content[0]
				encoded, err := yaml.Marshal(&document)
				if err != nil {
					t.Fatal(err)
				}
				text = string(encoded)
			} else if variant == "unknown" {
				text = strings.Replace(text, "authorize:", "unknown:", 1)
			}
			put(t, root, "fixtures/example.yaml", text)
			r := Test(t.Context(), root)
			if r.Passed || len(r.Cases) != 0 || len(r.Diagnostics) != 1 || r.Diagnostics[0].Code != "fixture.invalid" {
				t.Fatal("invalid child script reached execution", r)
			}
		})
	}
}

func TestPluginFixtureChildCallbackCancellationAndRetainedReadIntegrity(t *testing.T) {
	t.Parallel()
	events := fixtureChildScript()
	ports := newFixturePorts([]FixtureOperation{{Uses: "agent/run", SkillChildEvents: events}})
	runner := &fixtureNative{ports: ports, config: fixtureSkillConfig("claude-sdk", fixtureChildProfile), skillProfile: fixtureChildProfile}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	authorized, observed := 0, 0
	_, err := runner.RunTurn(ctx, workflows.SessionRequest{AgentRequest: workflows.AgentRequest{ParentWorkerID: "original-worker", Skill: &workflows.SkillInvocation{Profile: fixtureChildProfile, Children: []workflows.SkillChild{{Name: "review"}}}, AuthorizeSkillChild: func(context.Context, workflows.SkillChildObservation) error { authorized++; return nil }, ObserveUsage: func(workflows.UsageUpdate) error { t.Fatal("usage after cancellation"); return nil }}}, func(event workflows.ProviderEvent) {
		if event.Type == "skill_child_evidence" {
			observed++
			cancel()
		}
	})
	if !errors.Is(err, workflows.ErrProviderFailure) || authorized != 1 || observed != 1 || events[0].Authorize.Raw["session_id"] != "current" || events[0].Authorize.ParentMessage["session_id"] != "current" {
		t.Fatal("child script continued or mutated authored identities", authorized, observed, err)
	}
	root := fixtureChildProject(t, fixtureChildScript())
	engine, prepared, _ := prepareSkillFixture(t, root)
	_, snap, err := engine.store.Load(t.Context(), prepared.ID)
	if err != nil {
		t.Fatal(err)
	}
	plan := snap.Definitions[prepared.WorkflowRef].Jobs["main"].Steps[0].Skill
	assetRoot, err := engine.store.AssetBundlePath(plan.Binding.Assets)
	if err != nil {
		t.Fatal(err)
	}
	q := workflows.SessionRequest{AgentRequest: workflows.AgentRequest{Skill: plan, SkillRoot: assetRoot}}
	if data, err := fixtureRetainedRead(q, "reference.txt"); err != nil || string(data) != fixtureChildResourceText {
		t.Fatal("Read omitted actual original bytes", string(data), err)
	}
	file := filepath.Join(assetRoot, filepath.Dir(plan.Binding.Entry), "reference.txt")
	if err := os.Chmod(file, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("tampered"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0444); err != nil {
		t.Fatal(err)
	}
	if _, err := fixtureRetainedRead(q, "reference.txt"); err == nil {
		t.Fatal("Read trusted manifest without checking actual bytes")
	}
}

func TestPluginFixtureChildAdmissionOwnsAndPinsOriginalControls(t *testing.T) {
	t.Parallel()
	engine, prepared, _ := prepareSkillFixture(t, fixtureChildProject(t, fixtureChildScript()))
	_, snap, err := engine.store.Load(t.Context(), prepared.ID)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := copyFixtureSkill(snap.Definitions[prepared.WorkflowRef].Jobs["main"].Steps[0].Skill)
	if err != nil {
		t.Fatal(err)
	}
	plan.Profile, plan.ContinuationRequiresEvidence, plan.ResolvedEffort, plan.EffectiveTools, plan.Children[0].Effort = "", false, "", nil, ""
	admitted, err := admitFixtureChild(plan)
	if err != nil || plan.Profile != "" || plan.Children[0].Effort != "" || admitted.Profile != fixtureChildProfile || admitted.ResolvedEffort != "high" || !reflect.DeepEqual(admitted.EffectiveTools, []string{"Read"}) {
		t.Fatal("fresh child admission changed its caller or lost controls", plan, admitted, err)
	}
	if retained, err := admitFixtureChild(admitted); err != nil || !reflect.DeepEqual(retained, admitted) {
		t.Fatal("retained child controls drifted", retained, err)
	}
	admitted.Children[0].Resources[0] = "changed"
	admitted.Binding.Assets.Entries[0].Path = "changed"
	if plan.Children[0].Resources[0] != "reference.txt" || plan.Binding.Assets.Entries[0].Path == "changed" {
		t.Fatal("child admission borrowed caller assets or child slices", plan)
	}
}
