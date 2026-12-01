package plugins

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"gopkg.in/yaml.v3"
)

func fixtureChildContinuation() FixtureSkillChildEvent {
	raw := fixtureChildScript()[9].Observe.Raw
	raw["usage"], raw["total_cost_usd"] = fixtureChildUsage(16, 3), 0.000558
	model := fixtureObject(fixtureObject(raw["modelUsage"])["claude-sonnet-4-6"])
	model["inputTokens"], model["outputTokens"], model["costUSD"] = 96, 18, 0.000558
	return FixtureSkillChildEvent{Terminal: &FixtureChildTerminal{Session: "current", Raw: raw}}
}

func fixtureChildContinuationProject(t *testing.T, third bool) string {
	t.Helper()
	root := fixtureChildProject(t, fixtureChildScript())
	data, err := os.ReadFile(filepath.Join(root, "workflows/main.yml"))
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(data) + `      - id: approval
        uses: input/wait
        with: {prompt: 'Continue?', evidence-id: original-child}
      - id: continued
        uses: agent/run
        with: {agent: '${{ steps.selected.outputs.agent }}', prompt: Continue.}
`
	if third {
		workflow += `      - id: next
        uses: input/wait
        with: {prompt: 'Again?', evidence-id: later-child}
      - id: later
        uses: agent/run
        with: {agent: '${{ steps.selected.outputs.agent }}', prompt: Later.}
`
	}
	put(t, root, "workflows/main.yml", workflow)
	editFixtureChildCase(t, root, func(c *FixtureCase) {
		c.Operations[0].Call = 1
		c.Operations = append(c.Operations, FixtureOperation{Uses: "agent/run", Call: 2, Result: map[string]any{"text": "Continued business output."}, SkillChildEvents: []FixtureSkillChildEvent{fixtureChildContinuation()}})
		if third {
			c.Operations = append(c.Operations, FixtureOperation{Uses: "agent/run", Call: 3, SkillChildEvents: []FixtureSkillChildEvent{fixtureChildContinuation()}})
		}
	})
	return root
}

func answerFixtureChildGate(t *testing.T, engine *fixtureEngine, run string) {
	t.Helper()
	gates, err := engine.store.Inputs(t.Context(), run)
	if err != nil {
		t.Fatal(err)
	}
	var pending []workflows.ExternalInputGate
	for _, gate := range gates {
		if gate.State == "pending" {
			pending = append(pending, gate)
		}
	}
	if len(pending) != 1 {
		t.Fatal("expected one original pending gate", gates)
	}
	gate := pending[0]
	if _, err = engine.store.AcceptInput(t.Context(), run, gate.ID, workflows.ExternalInputAnswer{AnswerID: "answer-" + gate.ID, EvidenceID: gate.EvidenceID, Value: json.RawMessage(`{"approved":true}`)}); err != nil {
		t.Fatal(err)
	}
}

func fixtureChildWorker(t *testing.T, engine *fixtureEngine, run string) (workflows.Worker, []workflows.WorkerMessage) {
	t.Helper()
	workers, err := engine.executor.Workers.List(t.Context(), run)
	if err != nil || len(workers) != 1 {
		t.Fatal(workers, err)
	}
	messages, err := engine.executor.Workers.Messages(t.Context(), run, workers[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	return workers[0], messages
}

func requireFixtureChildTotals(t *testing.T, engine *fixtureEngine, run string, input, output int64, cost float64, complete bool) workflows.UsageReport {
	t.Helper()
	usage, err := engine.store.Usage(t.Context(), run)
	s := usage.Summary
	if err != nil || s.Complete != complete || s.CostComplete != complete || s.InputTokens == nil || *s.InputTokens != input || s.OutputTokens == nil || *s.OutputTokens != output || s.KnownCostUSD == nil || math.Abs(*s.KnownCostUSD-cost) > 1e-12 {
		encoded, encodeErr := json.Marshal(usage)
		t.Fatal("original accounting changed", string(encoded), err, encodeErr)
	}
	return usage
}

func TestPluginFixtureChildContinuationRetainsOriginalReceiptAndDelta(t *testing.T) {
	t.Parallel()
	root := fixtureChildContinuationProject(t, false)
	engine, prepared, source := prepareSkillFixture(t, root)
	if run, err := engine.executor.Resume(t.Context(), prepared.ID, nil, false); err != nil || run.Status != workflows.RunStatusWaiting {
		t.Fatal(run, err)
	}
	w, messages := fixtureChildWorker(t, engine, prepared.ID)
	rows, err := engine.store.ToolCalls(t.Context(), prepared.ID, false)
	if err != nil || len(rows) != 1 || rows[0].Status != "completed" || len(messages) != 1 || w.SkillEvidence.Complete(w.Skill) != nil {
		t.Fatal(w, messages, rows, err)
	}
	originalUsage := requireFixtureChildTotals(t, engine, prepared.ID, 80, 15, 0.000465, true)
	if len(originalUsage.Invocations) != 1 {
		t.Fatal(originalUsage)
	}
	originalIdentity := originalUsage.Invocations[0].UsageIdentity
	originalEvidence, originalPermits := w.SkillEvidence, w.SkillChildPermits
	t.Run("callback-cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		calls, emitted := 0, 0
		event := fixtureChildContinuation()
		q := workflows.SessionRequest{AgentRequest: workflows.AgentRequest{Skill: w.Skill, SkillEvidence: w.SkillEvidence,
			AuthorizeSkillChild: func(context.Context, workflows.SkillChildObservation) error {
				t.Fatal("continuation reauthorized child")
				return nil
			},
			ObserveUsage: func(workflows.UsageUpdate) error { calls++; cancel(); return nil }}, SessionID: w.SessionID}
		f := &fixtureNative{ports: newFixturePorts(nil)}
		outputs, err := f.emitChildEvents(ctx, q, w.SessionID, []FixtureSkillChildEvent{event}, func(workflows.ProviderEvent) { emitted++ })
		if err == nil || ctx.Err() == nil || calls != 1 || emitted != 0 || outputs["usage_incomplete"] != true || event.Terminal.Session != "current" || event.Terminal.Raw["session_id"] != "current" {
			t.Fatal("terminal cancellation continued callbacks or mutated literals", outputs, calls, emitted, err)
		}
	})
	for _, dir := range []string{source.test.Inputs["selected"].(map[string]any)["directory"].(string), root} {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	reopenSkillFixture(t, engine)
	answerFixtureChildGate(t, engine, prepared.ID)
	if run, err := engine.executor.Resume(t.Context(), prepared.ID, nil, false); err != nil || run.Status != workflows.RunStatusSucceeded {
		t.Fatal(run, err)
	}
	after, messages := fixtureChildWorker(t, engine, prepared.ID)
	if len(messages) != 2 || messages[0].ID != originalIdentity.ID || messages[1].ID == messages[0].ID || messages[1].Status != workflows.RunStatusSucceeded || messages[1].Result.Outputs["text"] != "Continued business output." || after.ID != w.ID || after.SessionID != w.SessionID || after.Remaining != 30 || after.SkillTurnUncertain || !reflect.DeepEqual(originalEvidence, after.SkillEvidence) || !reflect.DeepEqual(originalPermits, after.SkillChildPermits) {
		t.Fatal("continuation replaced original identity, evidence or allowance", w, after, messages)
	}
	currentRows, err := engine.store.ToolCalls(t.Context(), prepared.ID, false)
	if err != nil || !reflect.DeepEqual(rows, currentRows) || engine.ports.count() != 2 || engine.ports.finish() != nil {
		t.Fatal("continuation reauthorized or rewrote original child", currentRows, err)
	}
	usage := requireFixtureChildTotals(t, engine, prepared.ID, 96, 18, 0.000558, true)
	if len(usage.Invocations) != 2 {
		t.Fatal(usage)
	}
	found := false
	for _, invocation := range usage.Invocations {
		if invocation.ID == messages[1].ID {
			final := invocation.Observations["final"]
			found = final.CounterBasis == workflows.ClaudeChildUsageBasis && final.Complete && !final.CounterReset && final.DeltaInputTokens != nil && *final.DeltaInputTokens == 16 && final.DeltaOutputTokens != nil && *final.DeltaOutputTokens == 3 && final.DeltaCostUSD != nil && math.Abs(*final.DeltaCostUSD-0.000093) < 1e-12
		}
	}
	if !found {
		t.Fatal("continuation lost exact original-session delta", usage)
	}
	_, raw, err := fixtureChildScript()[9].Observe.bound(w.SessionID)
	update, parseErr := workflows.SkillChildUsage(raw)
	if err != nil || parseErr != nil || engine.store.ObserveUsage(t.Context(), originalIdentity, update) != nil {
		t.Fatal("original durable receipt replay failed", err, parseErr)
	}
	replayed := requireFixtureChildTotals(t, engine, prepared.ID, 96, 18, 0.000558, true)
	if !reflect.DeepEqual(usage, replayed) {
		t.Fatal("old original receipt was charged again or replaced", usage, replayed)
	}
	originalRecords := skillFixtureRecords(t, engine, prepared.ID)
	reopenSkillFixture(t, engine)
	if _, err := engine.executor.Resume(t.Context(), prepared.ID, nil, false); err != nil || engine.ports.count() != 2 || !reflect.DeepEqual(originalRecords, skillFixtureRecords(t, engine, prepared.ID)) {
		t.Fatal("completed continuation replayed", err)
	}
}

func TestPluginFixtureChildContinuationConflictsKeepLaterOriginalHold(t *testing.T) {
	t.Parallel()
	for _, variant := range []string{"old-as-new", "reset", "cost-reset", "floor-only", "terminal-status", "terminal-error-flag", "foreign-model", "foreign-session", "foreign-raw-session", "lifecycle-replay", "missing-terminal"} {
		t.Run(variant, func(t *testing.T) {
			root := fixtureChildContinuationProject(t, true)
			editFixtureChildCase(t, root, func(c *FixtureCase) {
				op := &c.Operations[2]
				terminal := op.SkillChildEvents[0].Terminal
				model := fixtureObject(fixtureObject(terminal.Raw["modelUsage"])["claude-sonnet-4-6"])
				switch variant {
				case "old-as-new":
					terminal.Raw = fixtureChildScript()[9].Observe.Raw
				case "reset":
					model["inputTokens"], model["outputTokens"] = 64, 12
				case "cost-reset":
					terminal.Raw["total_cost_usd"], model["costUSD"] = 0.000465, 0.000465
				case "terminal-status":
					terminal.Raw["subtype"] = "error_max_turns"
				case "terminal-error-flag":
					terminal.Raw["is_error"] = "false"
				case "foreign-model":
					model["canonicalModel"] = "foreign-model"
				case "foreign-session":
					terminal.Session = "foreign-session"
				case "foreign-raw-session":
					terminal.Raw["session_id"] = "foreign-session"
				case "lifecycle-replay":
					op.SkillChildEvents = fixtureChildScript()
				case "missing-terminal":
					op.SkillChildEvents = nil
				}
			})
			engine, prepared, _ := prepareSkillFixture(t, root)
			for i := 0; i < 2; i++ {
				if run, err := engine.executor.Resume(t.Context(), prepared.ID, nil, false); err != nil || run.Status != workflows.RunStatusWaiting {
					t.Fatal(run, err)
				}
				answerFixtureChildGate(t, engine, prepared.ID)
			}
			diagnose := func(message string, value any, err error) {
				t.Helper()
				encoded, encodeErr := json.Marshal(value)
				t.Fatal(message, string(encoded), err, encodeErr)
			}
			originalUsage := requireFixtureChildTotals(t, engine, prepared.ID, 96, 18, 0.000558, true)
			originalWorker, originalMessages := fixtureChildWorker(t, engine, prepared.ID)
			if len(originalUsage.Invocations) != 2 || len(originalMessages) != 2 {
				diagnose("missing original invocation baseline", originalUsage, nil)
			}
			for i, want := range []struct {
				input, output, deltaInput, deltaOutput int64
				cost, deltaCost                        float64
			}{{80, 15, 80, 15, 0.000465, 0.000465}, {96, 18, 16, 3, 0.000558, 0.000093}} {
				invocation := originalUsage.Invocations[i]
				final := invocation.Observations["final"]
				if invocation.ID != originalMessages[i].ID || invocation.RunID != prepared.ID || invocation.WorkerID != originalWorker.ID || invocation.SessionID != originalWorker.SessionID {
					diagnose("original usage invocation ownership changed", invocation, nil)
				}
				if !final.Complete || final.CounterReset || final.CostIncomplete || final.CounterBasis != workflows.ClaudeChildUsageBasis || final.InputTokens == nil || *final.InputTokens != want.input || final.OutputTokens == nil || *final.OutputTokens != want.output || final.CostUSD == nil || math.Abs(*final.CostUSD-want.cost) > 1e-12 || final.DeltaInputTokens == nil || *final.DeltaInputTokens != want.deltaInput || final.DeltaOutputTokens == nil || *final.DeltaOutputTokens != want.deltaOutput || final.DeltaCostUSD == nil || math.Abs(*final.DeltaCostUSD-want.deltaCost) > 1e-12 || final.ReceiptFingerprint == "" || !reflect.DeepEqual(final, invocation.Observations["native-receipt:"+final.ReceiptFingerprint]) {
					diagnose("original receipt or exact delta missing", invocation, nil)
				}
			}
			before, err := engine.store.ToolCalls(t.Context(), prepared.ID, false)
			if err != nil || len(before) != 1 || before[0].Status != "completed" {
				t.Fatal(before, err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if _, err := engine.executor.Resume(ctx, prepared.ID, nil, false); err == nil || ctx.Err() != nil {
				t.Fatal("later original failure hung or succeeded", err)
			}
			w, messages := fixtureChildWorker(t, engine, prepared.ID)
			if len(messages) != 3 || messages[2].Status != workflows.RunStatusFailed || w.SkillActiveMessageID != messages[2].ID || !w.SkillTurnUncertain || w.Remaining != 29 || len(w.SkillChildPermits) != 1 || w.SkillChildPermits[0].InvocationID != messages[0].ID {
				t.Fatal("older successful child healed a later failed original", w, messages)
			}
			conflict := variant == "old-as-new" || variant == "reset" || variant == "cost-reset"
			inspectUsage := func() (workflows.UsageReport, string) {
				usage, err := engine.store.Usage(t.Context(), prepared.ID)
				if err != nil || usage.Summary.Overflow || usage.Summary.Complete || usage.Summary.CostComplete || usage.Summary.CostUSD != nil || usage.Summary.KnownCostUSD == nil || math.Abs(*usage.Summary.KnownCostUSD-0.000558) > 1e-12 || len(usage.Invocations) != 3 || !reflect.DeepEqual(originalUsage.Invocations, usage.Invocations[:2]) {
					diagnose("later failure changed original receipts or known charges", usage, err)
				}
				if conflict && (usage.Summary.InputTokens != nil || usage.Summary.CachedInputTokens != nil || usage.Summary.OutputTokens != nil) {
					diagnose("conflicting aggregate counters became known", usage, nil)
				}
				if !conflict && (usage.Summary.InputTokens == nil || *usage.Summary.InputTokens < 96 || usage.Summary.OutputTokens == nil || *usage.Summary.OutputTokens < 18) {
					diagnose("nonreset failure erased known aggregate floor", usage, nil)
				}
				db, err := sql.Open("sqlite", filepath.Join(engine.dir, "state/state.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				var raw []byte
				scope := "claude-sdk\x00" + w.ID + "\x00" + w.SessionID + "\x00" + workflows.ClaudeChildUsageBasis
				if err := db.QueryRow("SELECT record FROM usage_session_counters WHERE origin_id=? AND scope_key=?", prepared.ID, scope).Scan(&raw); err != nil {
					diagnose("original session highwater missing", usage, err)
				}
				var counter workflows.UsageObservation
				if err := json.Unmarshal(raw, &counter); err != nil {
					diagnose("invalid durable session highwater", string(raw), err)
				}
				if conflict {
					deltaInput, deltaOutput := int64(16), int64(3)
					if variant == "old-as-new" {
						deltaInput, deltaOutput = 48, 9
					}
					later := usage.Invocations[2]
					final := later.Observations["final"]
					if later.ID != messages[2].ID || later.WorkerID != w.ID || later.SessionID != w.SessionID || !reflect.DeepEqual(counter, final) || final.CounterBasis != workflows.ClaudeChildUsageBasis || !final.Final || !final.CounterReset || final.Complete || !final.CostIncomplete || final.InputTokens == nil || *final.InputTokens != 96+deltaInput || final.OutputTokens == nil || *final.OutputTokens != 18+deltaOutput || final.CachedInputTokens == nil || *final.CachedInputTokens != 0 || final.CostUSD == nil || math.Abs(*final.CostUSD-0.000558) > 1e-12 || final.DeltaInputTokens == nil || *final.DeltaInputTokens != deltaInput || final.DeltaOutputTokens == nil || *final.DeltaOutputTokens != deltaOutput || final.DeltaCachedInputTokens == nil || *final.DeltaCachedInputTokens != 0 || final.DeltaCostUSD == nil || *final.DeltaCostUSD != 0 || final.ReceiptFingerprint == "" || !reflect.DeepEqual(final, later.Observations["native-receipt:"+final.ReceiptFingerprint]) {
						diagnose("conflict lost exact retained highwater/delta/receipt", usage, nil)
					}
				}
				return usage, string(raw)
			}
			if w.ID != originalWorker.ID || w.SessionID != originalWorker.SessionID || !reflect.DeepEqual(w.SkillChildPermits, originalWorker.SkillChildPermits) || !reflect.DeepEqual(w.SkillEvidence, originalWorker.SkillEvidence) || !reflect.DeepEqual(messages[:2], originalMessages) {
				diagnose("later failure replaced original authority or messages", w, nil)
			}
			usage, counter := inspectUsage()
			if _, err := engine.executor.Workers.Send(t.Context(), prepared.ID, w.ID, "replacement", "Retry"); err == nil {
				t.Fatal("later failed original admitted replacement")
			}
			reopenSkillFixture(t, engine)
			if _, err := engine.executor.Resume(t.Context(), prepared.ID, nil, true); err == nil || engine.ports.count() != 3 {
				t.Fatal("reopen retried a held later turn", err)
			}
			reopenedUsage, reopenedCounter := inspectUsage()
			reopenedWorker, reopenedMessages := fixtureChildWorker(t, engine, prepared.ID)
			if !reflect.DeepEqual(usage, reopenedUsage) || counter != reopenedCounter || reopenedWorker.ID != w.ID || reopenedWorker.SessionID != w.SessionID || reopenedWorker.Remaining != w.Remaining || reopenedWorker.SkillActiveMessageID != w.SkillActiveMessageID || !reopenedWorker.SkillTurnUncertain || !reflect.DeepEqual(w.SkillChildPermits, reopenedWorker.SkillChildPermits) || !reflect.DeepEqual(w.SkillEvidence, reopenedWorker.SkillEvidence) || !reflect.DeepEqual(messages, reopenedMessages) {
				diagnose("reopen changed retained charges or original held authority", reopenedUsage, nil)
			}
			after, err := engine.store.ToolCalls(t.Context(), prepared.ID, false)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatal("later failure replaced original completed row", before, after, err)
			}
		})
	}
}

func TestPluginFixtureChildContinuationRequiresOriginalEvidenceAndStrictSchema(t *testing.T) {
	t.Parallel()
	for _, variant := range []string{"initial-terminal", "terminal-union", "parent-replay", "two-terminals", "empty-session", "null", "session-coercion", "raw-null", "raw-coercion", "unknown", "bytes"} {
		t.Run(variant, func(t *testing.T) {
			root := fixtureChildProject(t, fixtureChildScript())
			editFixtureChildCase(t, root, func(c *FixtureCase) {
				op := &c.Operations[0]
				op.SkillEvents = nil
				op.SkillChildEvents = []FixtureSkillChildEvent{fixtureChildContinuation()}
				switch variant {
				case "terminal-union":
					op.SkillChildEvents[0].Authorize = fixtureChildScript()[0].Authorize
				case "parent-replay":
					op.SkillEvents = []FixtureSkillEvent{{Kind: "consumption"}}
				case "two-terminals":
					op.SkillChildEvents = append(op.SkillChildEvents, fixtureChildContinuation())
				case "empty-session":
					op.SkillChildEvents[0].Terminal.Session = ""
				case "bytes":
					op.SkillChildEvents[0].Terminal.Raw["overflow"] = strings.Repeat("x", workflows.MaxSkillEvidenceBytes+1)
				}
			})
			if variant == "null" || variant == "session-coercion" || variant == "raw-null" || variant == "raw-coercion" || variant == "unknown" {
				data, err := os.ReadFile(filepath.Join(root, "fixtures/example.yaml"))
				if err != nil {
					t.Fatal(err)
				}
				var document yaml.Node
				if err := yaml.Unmarshal(data, &document); err != nil {
					t.Fatal(err)
				}
				var find func(*yaml.Node, string) *yaml.Node
				find = func(n *yaml.Node, key string) *yaml.Node {
					for i := 0; n.Kind == yaml.MappingNode && i+1 < len(n.Content); i += 2 {
						if n.Content[i].Value == key {
							return n.Content[i+1]
						}
					}
					for _, child := range n.Content {
						if found := find(child, key); found != nil {
							return found
						}
					}
					return nil
				}
				terminal := find(&document, "terminal")
				if terminal == nil {
					t.Fatal("missing actual terminal mapping")
				}
				switch variant {
				case "null":
					*terminal = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}
				case "session-coercion":
					*find(terminal, "session") = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: "123"}
				case "raw-null":
					*find(terminal, "raw") = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}
				case "raw-coercion":
					*find(terminal, "raw") = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "false"}
				case "unknown":
					terminal.Content[0].Value = "unknown-field"
				}
				data, err = yaml.Marshal(&document)
				if err != nil {
					t.Fatal(err)
				}
				put(t, root, "fixtures/example.yaml", string(data))
			}
			if variant != "initial-terminal" {
				r := Test(t.Context(), root)
				if r.Passed || len(r.Cases) != 0 || len(r.Diagnostics) != 1 || r.Diagnostics[0].Code != "fixture.invalid" {
					t.Fatal("invalid terminal reached execution", r)
				}
				return
			}
			engine, prepared, _ := prepareSkillFixture(t, root)
			if _, err := engine.executor.Resume(t.Context(), prepared.ID, nil, false); err == nil {
				t.Fatal("accounting terminal manufactured original child evidence")
			}
			w, messages := fixtureChildWorker(t, engine, prepared.ID)
			rows, err := engine.store.ToolCalls(t.Context(), prepared.ID, false)
			if err != nil || len(rows) != 0 || len(messages) != 1 || messages[0].Status != workflows.RunStatusFailed || !w.SkillTurnUncertain || w.Remaining != 31 || len(w.SkillChildPermits) != 0 || engine.ports.count() != 1 {
				t.Fatal(w, messages, rows, err)
			}
		})
	}
}

func TestPluginFixtureChildLostLocalCompletionReconcilesOnlyOriginal(t *testing.T) {
	t.Parallel()
	for _, variant := range []string{"complete", "missing-stop", "missing-terminal", "api-error", "incomplete-accounting", "later-turn", "missing-error", "null-error", "string-error", "number-error"} {
		t.Run(variant, func(t *testing.T) {
			if fixtureSubprocess(t, 15*time.Second) {
				return
			}
			root := fixtureChildProject(t, fixtureChildScript())
			calls := 1
			if variant == "later-turn" {
				root, calls = fixtureChildContinuationProject(t, false), 2
			} else {
				editFixtureChildCase(t, root, func(c *FixtureCase) {
					events := c.Operations[0].SkillChildEvents
					switch variant {
					case "missing-error":
						delete(events[9].Observe.Raw, "is_error")
					case "null-error", "string-error", "number-error":
						events[9].Observe.Raw["is_error"] = map[string]any{"null-error": nil, "string-error": "false", "number-error": 0}[variant]
					case "missing-stop":
						events = append(events[:6], events[7:]...)
					case "missing-terminal":
						events = events[:9]
					case "api-error":
						events[9].Observe.Raw["api_error"] = "synthetic failure"
					case "incomplete-accounting":
						delete(events[9].Observe.Raw, "total_cost_usd")
					}
					c.Operations[0].SkillChildEvents = events
				})
			}
			engine, prepared, _ := prepareSkillFixture(t, root)
			if calls == 2 {
				if run, err := engine.executor.Resume(t.Context(), prepared.ID, nil, false); err != nil || run.Status != workflows.RunStatusWaiting {
					t.Fatal(run, err)
				}
				answerFixtureChildGate(t, engine, prepared.ID)
			}
			db, err := sql.Open("sqlite", filepath.Join(engine.dir, "state/state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			// Fail the real completion statement after callbacks/usage commit. Guard
			// interrupted/failed writes too so cancellation cannot bypass the fault.
			trigger := `CREATE TRIGGER fixture_lost_completion BEFORE UPDATE OF status ON messages
WHEN OLD.status='running' AND NEW.status!='running' AND NEW.sequence=` + strconv.Itoa(calls) + `
AND NEW.worker_id IN (SELECT id FROM workers WHERE run_id='` + prepared.ID + `')
BEGIN SELECT RAISE(ABORT,'owned lost child completion'); END`
			if _, err := db.Exec(trigger); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { _, err := engine.executor.Resume(ctx, prepared.ID, nil, false); done <- err }()
			joined := false
			defer func() {
				cancel()
				if !joined {
					select {
					case <-done:
					case <-time.After(3 * time.Second):
						t.Error("original executor did not join")
						// The parent waits for process death before deleting its resources.
						os.Exit(1)
					}
				}
			}()
			deadline := time.NewTimer(3 * time.Second)
			defer deadline.Stop()
			tick := time.NewTicker(time.Millisecond)
			defer tick.Stop()
		waitOriginalProducer:
			for {
				if engine.ports.count() == calls && len(engine.executor.Slots) == 0 {
					break
				}
				select {
				case err := <-done:
					joined = true
					t.Fatal("faulted original completion unexpectedly returned", err)
				case <-deadline.C:
					t.Fatal("original producer did not reach its completion fault")
				case <-tick.C:
					continue waitOriginalProducer
				}
			}
			w, messages := fixtureChildWorker(t, engine, prepared.ID)
			if len(messages) != calls || messages[calls-1].Status != workflows.RunStatusRunning || !w.SkillTurnUncertain || w.SkillActiveMessageID != messages[calls-1].ID || len(w.SkillChildPermits) != 1 || w.SkillChildPermits[0].InvocationID != messages[0].ID || w.Remaining != 32-calls {
				t.Fatal("fault did not preserve original running message/hold", w, messages)
			}
			if variant == "complete" {
				requireFixtureChildTotals(t, engine, prepared.ID, 80, 15, 0.000465, true)
				if w.SkillEvidence.Complete(w.Skill) != nil {
					t.Fatal("completion fault preceded real original evidence", w)
				}
			}
			if strings.HasSuffix(variant, "-error") && variant != "api-error" {
				if w.SkillEvidence.Complete(w.Skill) == nil {
					t.Fatal("malformed original success flag completed the ledger")
				}
				requireFixtureChildTotals(t, engine, prepared.ID, 80, 15, 0.000465, false)
			}
			originalEvidence, originalPermit := w.SkillEvidence, w.SkillChildPermits[0]
			originalRows, rowErr := engine.store.ToolCalls(t.Context(), prepared.ID, false)
			if rowErr != nil || len(originalRows) != 1 || originalRows[0].InvocationID != originalPermit.InvocationID || originalRows[0].ArgumentFingerprint != originalPermit.Fingerprint || calls == 1 && originalRows[0].Status != "dispatched" || calls == 2 && originalRows[0].Status != "completed" {
				t.Fatal("completion fault lost actual original dispatch", originalRows, rowErr)
			}
			cancel()
			select {
			case err := <-done:
				joined = true
				if err == nil {
					t.Fatal("lost completion was reported successful")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("canceled executor did not join")
			}
			if err := engine.close(); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("DROP TRIGGER fixture_lost_completion"); err != nil {
				t.Fatal(err)
			}
			if err := engine.start(t.Context()); err != nil {
				t.Fatal(err)
			}
			run, resumeErr := engine.executor.Resume(t.Context(), prepared.ID, nil, true)
			after, recovered := fixtureChildWorker(t, engine, prepared.ID)
			rows, rowErr := engine.store.ToolCalls(t.Context(), prepared.ID, false)
			if rowErr != nil || len(rows) != 1 || after.ID != w.ID || after.SessionID != w.SessionID || len(recovered) != calls || recovered[calls-1].ID != messages[calls-1].ID || after.Remaining != w.Remaining || !reflect.DeepEqual(originalEvidence, after.SkillEvidence) || !reflect.DeepEqual([]workflows.SkillChildPermit{originalPermit}, after.SkillChildPermits) || rows[0].InvocationID != originalPermit.InvocationID || rows[0].ArgumentFingerprint != originalPermit.Fingerprint || engine.ports.count() != calls {
				t.Fatal("recovery replaced original durable identities/evidence", after, recovered, rows, rowErr)
			}
			if rows[0].CallID != originalRows[0].CallID || rows[0].Server != originalRows[0].Server || rows[0].Tool != originalRows[0].Tool || rows[0].Generation != originalRows[0].Generation || !rows[0].AdmittedAt.Equal(originalRows[0].AdmittedAt) || calls == 2 && !reflect.DeepEqual(originalRows, rows) {
				t.Fatal("recovery rewrote the original journal owner", originalRows, rows)
			}
			if variant == "complete" {
				if resumeErr != nil || run.Status != workflows.RunStatusSucceeded || after.SkillTurnUncertain || recovered[0].Status != workflows.RunStatusSucceeded || recovered[0].Result.Outputs["text"] != "Original parent terminal." || rows[0].Status != "completed" {
					t.Fatal("original lost completion was not reconciled", run, after, recovered, rows, resumeErr)
				}
				var stored []workflows.SkillChildObservation
				if json.Unmarshal(rows[0].Result, &stored) != nil || !reflect.DeepEqual(stored, originalEvidence.Children) {
					t.Fatal("recovery lost full original child output", rows)
				}
				requireFixtureChildTotals(t, engine, prepared.ID, 80, 15, 0.000465, true)
				var waitRaw []byte
				var waited struct {
					Status string                   `json:"status"`
					Result *workflows.WorkerMessage `json:"result"`
				}
				err := db.QueryRow("SELECT record FROM worker_waits WHERE run_id=? AND json_extract(CAST(record AS TEXT),'$.message_id')=?", prepared.ID, messages[0].ID).Scan(&waitRaw)
				if err != nil || json.Unmarshal(waitRaw, &waited) != nil || waited.Status != "completed" || waited.Result == nil || waited.Result.ID != messages[0].ID || waited.Result.Status != workflows.RunStatusSucceeded || engine.ports.finish() != nil {
					t.Fatal("executor did not reattach the original durable waiter", waited, err)
				}
			} else {
				if resumeErr == nil || !after.SkillTurnUncertain || recovered[calls-1].Status != workflows.RunStatusRunning || calls == 1 && rows[0].Status == "completed" || calls == 2 && rows[0].Status != "completed" {
					t.Fatal("incomplete/later original healed from old evidence", run, after, recovered, rows, resumeErr)
				}
				if _, err := engine.executor.Workers.Send(t.Context(), prepared.ID, after.ID, "replacement", "Retry"); err == nil {
					t.Fatal("unreconciled original permitted a replacement")
				}
				switch variant {
				case "missing-terminal":
					usage, err := engine.store.Usage(t.Context(), prepared.ID)
					if err != nil || usage.Summary.Complete || usage.Summary.CostComplete || usage.Summary.InputTokens == nil || *usage.Summary.InputTokens != 32 || usage.Summary.OutputTokens == nil || *usage.Summary.OutputTokens != 6 || usage.Summary.CostUSD != nil || usage.Summary.KnownCostUSD == nil || *usage.Summary.KnownCostUSD != 0 {
						encoded, encodeErr := json.Marshal(usage)
						t.Fatal("missing terminal lost known child floor or invented cost", string(encoded), err, encodeErr)
					}
				case "later-turn":
					requireFixtureChildTotals(t, engine, prepared.ID, 96, 18, 0.000558, true)
				default:
					requireFixtureChildTotals(t, engine, prepared.ID, 80, 15, 0.000465, false)
				}
			}
		})
	}
}

func TestPluginFixtureChildFailedOriginalIsNotLostCompletion(t *testing.T) {
	t.Parallel()
	events := fixtureChildScript()
	events = append(events[:6], events[7:]...)
	engine, prepared, _ := prepareSkillFixture(t, fixtureChildProject(t, events))
	if _, err := engine.executor.Resume(t.Context(), prepared.ID, nil, false); err == nil {
		t.Fatal("incomplete original succeeded")
	}
	w, messages := fixtureChildWorker(t, engine, prepared.ID)
	if len(messages) != 1 || messages[0].Status != workflows.RunStatusFailed || !w.SkillTurnUncertain {
		t.Fatal(w, messages)
	}
	reopenSkillFixture(t, engine)
	if _, err := engine.executor.Resume(t.Context(), prepared.ID, nil, true); err == nil || engine.ports.count() != 1 {
		t.Fatal("failed original was treated as lost local completion", err)
	}
	after, recovered := fixtureChildWorker(t, engine, prepared.ID)
	if !reflect.DeepEqual(messages, recovered) || !after.SkillTurnUncertain || after.Remaining != w.Remaining || !reflect.DeepEqual(w.SkillChildPermits, after.SkillChildPermits) {
		t.Fatal(w, after, messages, recovered)
	}
}

const fixtureReusableAlternateAgent = `name: "alternate"
description: "Review the second reusable task."
instructions: "Review the second task independently. Respect the target workspace permissions."
model: claude-sonnet-4-6
`

func assertFixtureReusableChildDefinition(t *testing.T, worker workflows.Worker) {
	t.Helper()
	source, data, name := "package:workflows/agents/task.yaml", exampleAgent+"model: claude-sonnet-4-6\n", "task"
	instructions := "Complete the supplied task. Respect the target workspace permissions."
	if worker.Skill.Arguments == "second" {
		source, data, name = "package:workflows/agents/alternate.yaml", fixtureReusableAlternateAgent, "alternate"
		instructions = "Review the second task independently. Respect the target workspace permissions."
	} else if worker.Skill.Arguments != "first" {
		t.Fatal("unknown reusable task", worker)
	}
	definition := worker.Definition
	if definition == nil || definition.Source != source || definition.Bytes != data || definition.Name != name || definition.DeveloperInstructions != instructions || definition.Model != "claude-sonnet-4-6" || worker.Skill.Model != definition.Model || worker.Skill.Profile != fixtureChildProfile {
		t.Fatal("reusable task lost its selected retained definition or child controls", worker)
	}
}

func fixtureReusableChildProject(t *testing.T) (string, []string, map[string]string) {
	t.Helper()
	root := fixtureChildProject(t, fixtureChildScript())
	main, err := os.ReadFile(filepath.Join(root, "workflows/main.yml"))
	if err != nil {
		t.Fatal(err)
	}
	called := strings.Replace(string(main), "selected: {type: skill, required: true}", "supplied: {type: skill, required: true}, task: {type: object, required: true}", 1)
	called = strings.Replace(called, "input: selected", "input: supplied", 1)
	called = strings.Replace(called, "arguments: exact", "arguments: '${{ inputs.task.argument }}'", 1)
	called = strings.Replace(called, "agent: agents/task.yaml", "agent: {select: '${{ inputs.task.role }}', definitions: {review: agents/task.yaml, alternate: agents/alternate.yaml}}", 1)
	called += `      - id: continued
        uses: agent/run
        with: {agent: '${{ steps.selected.outputs.agent }}', prompt: Continue.}
      - id: sibling
        uses: agent/run
        with: {agent: agents/task.yaml, prompt: Independent.}
`
	put(t, root, "workflows/native.yml", called)
	put(t, root, "workflows/agents/alternate.yaml", fixtureReusableAlternateAgent)
	put(t, root, "workflows/wrapper.yml", `on: {workflow_call: {inputs: {supplied: {type: skill}, task: {type: object}}}}
jobs: {dispatch: {uses: workflows/native.yml, with: {supplied: '${{ inputs.supplied }}', task: '${{ inputs.task }}'}}}
`)
	put(t, root, "workflows/main.yml", `on: {workflow_call: {inputs: {selected: {type: skill}, alternate: {type: skill}, tasks: {type: array}}}}
jobs:
  dispatch:
    uses: workflows/wrapper.yml
    with: {supplied: '${{ item.source }}', task: '${{ item }}'}
    for-each: {items: '${{ inputs.tasks }}', key: item.id}
`)
	second := canonicalPluginTempDir(t)
	put(t, second, "SKILL.md", "---\nname: probe\ndescription: Separate source.\n---\nSecond original entry.\n")
	put(t, second, "reference.txt", "Separate retained child reference.\n")
	original := map[string]string{}
	var sources []string
	editFixtureChildCase(t, root, func(c *FixtureCase) {
		first := c.Inputs["selected"].(map[string]any)["directory"].(string)
		sources = []string{first, second}
		c.Inputs["alternate"] = map[string]any{"directory": second}
		c.Inputs["tasks"] = []any{map[string]any{"id": "one", "role": "review", "argument": "first", "source": c.Inputs["selected"]}, map[string]any{"id": "two", "role": "alternate", "argument": "second", "source": c.Inputs["alternate"]}}
		base := c.Operations[0]
		c.Operations = nil
		for i, argument := range []string{"first", "second"} {
			data, err := os.ReadFile(filepath.Join(sources[i], "reference.txt"))
			if err != nil {
				t.Fatal(err)
			}
			original[argument] = string(data)
			op := base
			op.Call, op.SkillChildEvents = fixtureInteger(1+i*3), fixtureChildScript()
			op.SkillEvents = append([]FixtureSkillEvent(nil), base.SkillEvents...)
			op.SkillEvents[0].Arguments = argument
			c.Operations = append(c.Operations, op, FixtureOperation{Uses: "agent/run", Call: fixtureInteger(2 + i*3), SkillChildEvents: []FixtureSkillChildEvent{fixtureChildContinuation()}}, FixtureOperation{Uses: "agent/run", Call: fixtureInteger(3 + i*3), Result: map[string]any{"text": "ordinary sibling"}})
		}
	})
	return root, sources, original
}

func TestPluginFixtureChildReusableOccurrencesKeepSiblingAuthoritySeparate(t *testing.T) {
	t.Parallel()
	root, sources, original := fixtureReusableChildProject(t)
	engine, prepared, _ := prepareSkillFixture(t, root)
	for _, source := range append(sources, root) {
		if err := os.RemoveAll(source); err != nil {
			t.Fatal(err)
		}
	}
	reopenSkillFixture(t, engine)
	run, err := engine.executor.Resume(t.Context(), prepared.ID, nil, false)
	if err != nil || run.Status != workflows.RunStatusSucceeded {
		t.Fatal(run, err)
	}
	workers, err := engine.executor.Workers.List(t.Context(), prepared.ID)
	if err != nil || len(workers) != 4 || engine.ports.count() != 6 || engine.ports.finish() != nil {
		t.Fatal(workers, err)
	}
	rows, err := engine.store.ToolCalls(t.Context(), prepared.ID, false)
	if err != nil || len(rows) != 2 || rows[0].Status != "completed" || rows[1].Status != "completed" || rows[0].InvocationID == rows[1].InvocationID {
		t.Fatal("reusable child rows were duplicated or shared", rows, err)
	}
	selected := map[string]workflows.Worker{}
	for _, worker := range workers {
		if worker.Skill == nil {
			if worker.SkillEvidence != nil || len(worker.SkillChildPermits) != 0 || worker.Remaining != 31 {
				t.Fatal("ordinary sibling inherited original child authority", worker)
			}
			continue
		}
		selected[worker.Skill.Arguments] = worker
		assertFixtureReusableChildDefinition(t, worker)
		if worker.Remaining != 30 || worker.SkillTurnUncertain || worker.SkillEvidence.Complete(worker.Skill) != nil || len(worker.SkillChildPermits) != 1 {
			t.Fatal("reusable child lost original completion or allowance", worker)
		}
		read := ""
		for _, observation := range worker.SkillEvidence.Children {
			if observation.Key == "read-result" {
				var raw map[string]any
				if err := json.Unmarshal(observation.Raw, &raw); err != nil {
					t.Fatal(err)
				}
				read, _ = fixtureObject(fixtureArray(fixtureObject(raw["message"])["content"])[0])["content"].(string)
			}
		}
		if read != original[worker.Skill.Arguments] {
			t.Fatal("child consumed a sibling's bytes", worker, read, original)
		}
		messages, err := engine.executor.Workers.Messages(t.Context(), worker.RunID, worker.ID)
		rows, rowErr := engine.store.ToolCalls(t.Context(), worker.RunID, false)
		found := false
		for _, row := range rows {
			found = found || row.Status == "completed" && row.InvocationID == worker.SkillChildPermits[0].InvocationID && row.ArgumentFingerprint == worker.SkillChildPermits[0].Fingerprint
		}
		if err != nil || rowErr != nil || len(messages) != 2 || messages[0].ID != worker.SkillChildPermits[0].InvocationID || !found {
			t.Fatal("reusable child row changed owner", worker, messages, rows, err, rowErr)
		}
	}
	first, secondWorker := selected["first"], selected["second"]
	if len(selected) != 2 || first.ID == secondWorker.ID || first.SessionID == secondWorker.SessionID || first.Skill.ID == secondWorker.Skill.ID || first.Skill.Occurrence == secondWorker.Skill.Occurrence || first.Skill.Binding.SourceDigest == secondWorker.Skill.Binding.SourceDigest || first.Skill.Binding.Assets.ID == secondWorker.Skill.Binding.Assets.ID || first.SkillChildPermits[0].InvocationID == secondWorker.SkillChildPermits[0].InvocationID || first.SkillChildPermits[0].Fingerprint == secondWorker.SkillChildPermits[0].Fingerprint {
		t.Fatal("separate reusable occurrences shared authority", selected)
	}
	originalRecords := skillFixtureRecords(t, engine, prepared.ID)
	reopenSkillFixture(t, engine)
	if _, err := engine.executor.Resume(t.Context(), prepared.ID, nil, false); err != nil || engine.ports.count() != 6 || !reflect.DeepEqual(originalRecords, skillFixtureRecords(t, engine, prepared.ID)) {
		t.Fatal("completed reusable children replayed", err)
	}
}

func TestPluginFixtureChildReusableRejectsSiblingSessionAndCompletion(t *testing.T) {
	t.Parallel()
	for _, variant := range []string{"foreign-session", "foreign-completion"} {
		t.Run(variant, func(t *testing.T) {
			root, sources, _ := fixtureReusableChildProject(t)
			editFixtureChildCase(t, root, func(c *FixtureCase) {
				op := &c.Operations[3]
				if variant == "foreign-session" {
					op.SkillChildEvents[0].Authorize.Session = "fixture-session-1"
					op.SkillChildEvents[0].Authorize.Raw["session_id"] = "fixture-session-1"
					op.SkillChildEvents[0].Authorize.ParentMessage["session_id"] = "fixture-session-1"
				} else {
					op.SkillEvents = nil
					op.SkillChildEvents = []FixtureSkillChildEvent{fixtureChildContinuation()}
					op.SkillChildEvents[0].Terminal.Session = "fixture-session-1"
					op.SkillChildEvents[0].Terminal.Raw["session_id"] = "fixture-session-1"
				}
			})
			engine, prepared, _ := prepareSkillFixture(t, root)
			for _, dir := range append(sources, root) {
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if _, err := engine.executor.Resume(ctx, prepared.ID, nil, false); err == nil || ctx.Err() != nil || engine.ports.count() != 4 {
				t.Fatal("sibling authority succeeded or replaced the original", err)
			}
			workers, err := engine.executor.Workers.List(t.Context(), prepared.ID)
			rows, rowErr := engine.store.ToolCalls(t.Context(), prepared.ID, false)
			if err != nil || rowErr != nil || len(workers) != 3 || len(rows) != 1 || rows[0].Status != "completed" {
				t.Fatal(workers, rows, err, rowErr)
			}
			var first workflows.Worker
			for _, w := range workers {
				if w.Skill == nil {
					if len(w.SkillChildPermits) != 0 || w.SkillEvidence != nil {
						t.Fatal("ordinary sibling acquired a child", w)
					}
				} else {
					assertFixtureReusableChildDefinition(t, w)
					if w.Skill.Arguments == "first" {
						first = w
					} else if !w.SkillTurnUncertain || len(w.SkillChildPermits) != 0 || w.Remaining != 31 || w.SkillEvidence != nil && len(w.SkillEvidence.Children) != 0 {
						t.Fatal("foreign original acquired or cleared child authority", w)
					}
				}
			}
			if first.ID == "" || first.Remaining != 30 || first.SkillTurnUncertain || first.SkillEvidence.Complete(first.Skill) != nil || len(first.SkillChildPermits) != 1 || first.SkillChildPermits[0].InvocationID != rows[0].InvocationID {
				t.Fatal("foreign attempt altered first original child", first, rows)
			}
			originalRecords := skillFixtureRecords(t, engine, prepared.ID)
			assertRetainedAuthority := func() {
				retained := skillFixtureRecords(t, engine, prepared.ID)
				for _, table := range []string{"workers", "messages", "occurrences", "manifests"} {
					if !reflect.DeepEqual(originalRecords[table], retained[table]) {
						t.Fatal("foreign recovery changed retained authority", table, originalRecords[table], retained[table])
					}
				}
			}
			reopenSkillFixture(t, engine)
			assertRetainedAuthority()
			if _, err := engine.executor.Resume(t.Context(), prepared.ID, nil, true); err == nil || engine.ports.count() != 4 {
				t.Fatal("foreign failed original recovered using sibling completion", err)
			}
			assertRetainedAuthority()
			after, err := engine.store.ToolCalls(t.Context(), prepared.ID, false)
			if err != nil || !reflect.DeepEqual(rows, after) {
				t.Fatal("foreign recovery rewrote original child row", rows, after, err)
			}
		})
	}
}
