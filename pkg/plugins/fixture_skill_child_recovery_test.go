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
        with: {prompt: Continue?, evidence-id: original-child}
      - id: continued
        uses: agent/run
        with: {agent: '${{ steps.selected.outputs.agent }}', prompt: Continue.}
`
	if third {
		workflow += `      - id: next
        uses: input/wait
        with: {prompt: Again?, evidence-id: later-child}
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
		t.Fatal("original accounting changed", usage, err)
	}
	return usage
}

func TestPluginFixtureChildContinuationRetainsOriginalReceiptAndDelta(t *testing.T) {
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
	for _, variant := range []string{"old-as-new", "reset", "cost-reset", "foreign-model", "foreign-session", "foreign-raw-session", "lifecycle-replay", "missing-terminal"} {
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
			usage, err := engine.store.Usage(t.Context(), prepared.ID)
			if err != nil || usage.Summary.Complete || usage.Summary.CostComplete || usage.Summary.InputTokens == nil || *usage.Summary.InputTokens < 96 || usage.Summary.OutputTokens == nil || *usage.Summary.OutputTokens < 18 || usage.Summary.KnownCostUSD == nil || *usage.Summary.KnownCostUSD < 0.000558-1e-12 {
				t.Fatal("later failure erased original highwater", usage, err)
			}
			if variant == "old-as-new" || variant == "reset" || variant == "cost-reset" {
				reset := false
				for _, invocation := range usage.Invocations {
					reset = reset || invocation.ID == messages[2].ID && invocation.Observations["final"].CounterReset
				}
				if !reset {
					t.Fatal("new-counter replay/reset was accepted as original receipt", usage)
				}
			}
			if _, err := engine.executor.Workers.Send(t.Context(), prepared.ID, w.ID, "replacement", "Retry"); err == nil {
				t.Fatal("later failed original admitted replacement")
			}
			reopenSkillFixture(t, engine)
			if _, err := engine.executor.Resume(t.Context(), prepared.ID, nil, true); err == nil || engine.ports.count() != 3 {
				t.Fatal("reopen retried a held later turn", err)
			}
			after, err := engine.store.ToolCalls(t.Context(), prepared.ID, false)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatal("later failure replaced original completed row", before, after, err)
			}
		})
	}
}

func TestPluginFixtureChildContinuationRequiresOriginalEvidenceAndStrictSchema(t *testing.T) {
	for _, variant := range []string{"initial-terminal", "terminal-union", "parent-replay", "two-terminals", "empty-session"} {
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
				}
			})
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
	for _, variant := range []string{"complete", "missing-stop", "missing-terminal", "api-error", "incomplete-accounting", "later-turn"} {
		t.Run(variant, func(t *testing.T) {
			root := fixtureChildProject(t, fixtureChildScript())
			calls := 1
			if variant == "later-turn" {
				root, calls = fixtureChildContinuationProject(t, false), 2
			} else {
				editFixtureChildCase(t, root, func(c *FixtureCase) {
					events := c.Operations[0].SkillChildEvents
					switch variant {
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
			originalEvidence, originalPermit := w.SkillEvidence, w.SkillChildPermits[0]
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
			if variant == "complete" {
				if resumeErr != nil || run.Status != workflows.RunStatusSucceeded || after.SkillTurnUncertain || recovered[0].Status != workflows.RunStatusSucceeded || recovered[0].Result.Outputs["text"] != "Original parent terminal." || rows[0].Status != "completed" {
					t.Fatal("original lost completion was not reconciled", run, after, recovered, rows, resumeErr)
				}
				var stored []workflows.SkillChildObservation
				if json.Unmarshal(rows[0].Result, &stored) != nil || !reflect.DeepEqual(stored, originalEvidence.Children) {
					t.Fatal("recovery lost full original child output", rows)
				}
				requireFixtureChildTotals(t, engine, prepared.ID, 80, 15, 0.000465, true)
				waited, err := engine.executor.Workers.WaitMessage(t.Context(), workflows.WorkerWaitRequest{RunID: prepared.ID, WorkerID: w.ID, MessageID: messages[0].ID, OperationID: "recovered-original", Deadline: time.Now().Add(time.Second)})
				if err != nil || waited.ID != messages[0].ID || waited.Status != workflows.RunStatusSucceeded || engine.ports.finish() != nil {
					t.Fatal("original waiter was not reattached", waited, err)
				}
			} else {
				if resumeErr == nil || !after.SkillTurnUncertain || recovered[calls-1].Status != workflows.RunStatusRunning || calls == 1 && rows[0].Status == "completed" || calls == 2 && rows[0].Status != "completed" {
					t.Fatal("incomplete/later original healed from old evidence", run, after, recovered, rows, resumeErr)
				}
				if _, err := engine.executor.Workers.Send(t.Context(), prepared.ID, after.ID, "replacement", "Retry"); err == nil {
					t.Fatal("unreconciled original permitted a replacement")
				}
			}
		})
	}
}

func TestPluginFixtureChildFailedOriginalIsNotLostCompletion(t *testing.T) {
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

func TestPluginFixtureChildReusableOccurrencesKeepSiblingAuthoritySeparate(t *testing.T) {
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
	put(t, root, "workflows/agents/alternate.yaml", exampleAgent+"model: claude-sonnet-4-6\n")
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
	second := t.TempDir()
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
	selected := map[string]workflows.Worker{}
	for _, worker := range workers {
		if worker.Skill == nil {
			if worker.SkillEvidence != nil || len(worker.SkillChildPermits) != 0 || worker.Remaining != 31 {
				t.Fatal("ordinary sibling inherited original child authority", worker)
			}
			continue
		}
		selected[worker.Skill.Arguments] = worker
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
