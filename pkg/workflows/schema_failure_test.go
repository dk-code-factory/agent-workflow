package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/operational"
	"github.com/dk-code-factory/agent-workflow/pkg/process"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

var schemaDiagnosticNames = []string{"name", "disk", "storage", "credential", "401", "uncertain", "403 forbidden", "authorization", "permission denied"}

func TestStructuredOutputFailureIdentity(t *testing.T) {
	for _, name := range schemaDiagnosticNames {
		t.Run(name, func(t *testing.T) {
			step := Step{With: map[string]any{"output": map[string]any{"format": "json", "schema": map[string]any{"type": "object", "required": []any{name}, "properties": map[string]any{name: map[string]any{"type": "string"}}}}}}
			_, failure := validateCommandOutput(map[string]any{"stdout": "{}"}, step, expressionContext{})
			if failure == nil || !strings.Contains(failure.Error(), name) {
				t.Fatalf("missing validation diagnostic: %v", failure)
			}
			retained := lifecycleError(StepExecution{Status: RunStatusFailed, Error: failure.Error(), FailureClass: FailureClass(failure)})
			for _, err := range []error{failure, fmt.Errorf("step: %w", failure), errors.Join(errors.New("ordinary failure"), failure), retained, fmt.Errorf("step: %w", retained)} {
				if got := FailureClass(err); got != "schema" {
					t.Fatalf("schema diagnostic changed class to %s: %v", got, err)
				}
				if got := unsafeWorkerFailureClass(err); got != "" {
					t.Fatalf("schema diagnostic became unsafe %s: %v", got, err)
				}
				if hardExecutionFailure(err) {
					t.Fatalf("schema diagnostic blocked continuation: %v", err)
				}
			}
		})
	}
	if FailureClass(structuredOutputFailure("disk")) != "schema" {
		t.Fatal("typed identity depends on message")
	}
}

func TestStructuredOutputFailurePreservesIndependentSafety(t *testing.T) {
	schema := structuredOutputFailure("invalid structured output: credential disk uncertain")
	for _, tc := range []struct {
		name          string
		err           error
		class, unsafe string
	}{
		{"storage", &runtimeexec.StorageError{Err: errors.New("write: no space left on device")}, "storage", "storage"},
		{"persistence", errStepPersistence, "storage", "storage"},
		{"cleanup", process.ErrCleanup, "needs_attention", "needs_attention"},
		{"integrity", ErrActionIntegrity, "action_integrity", "action_integrity"},
		{"prerequisite", operational.ErrUnavailable, "prerequisite", "prerequisite"},
		{"cancellation", context.Canceled, "schema", "canceled"},
		{"authorization", errors.New("403 forbidden"), "schema", "authentication"},
		{"authentication", errors.New("401 invalid credential"), "authentication", "authentication"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "storage" && (FailureClass(tc.err) != "storage" || unsafeWorkerFailureClass(tc.err) != "storage") {
				t.Fatal("explicit storage classifications disagree")
			}
			for _, err := range []error{errors.Join(schema, tc.err), errors.Join(tc.err, schema), fmt.Errorf("outer: %w", errors.Join(schema, fmt.Errorf("independent: %w", tc.err)))} {
				if got := FailureClass(err); got != tc.class {
					t.Fatalf("class %s want %s: %v", got, tc.class, err)
				}
				if got := unsafeWorkerFailureClass(err); got != tc.unsafe {
					t.Fatalf("unsafe %s want %s: %v", got, tc.unsafe, err)
				}
			}
		})
	}
}

func TestCommandSchemaNamesPreserveContinuationAndLifecycleAdmission(t *testing.T) {
	for _, name := range schemaDiagnosticNames {
		for _, lifecycle := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/lifecycle=%v", name, lifecycle), func(t *testing.T) {
				hooks := ""
				if lifecycle {
					hooks = "        onFailure:\n          - id: report\n            argv: [printf, reported]\n        finally:\n          - id: cleanup\n            argv: [printf, cleaned]\n"
				}
				source := fmt.Sprintf(`jobs:
  task:
    steps:
      - id: invalid
        argv: [printf, '{}']
        continue-on-error: true
%s        with:
          output:
            format: json
            schema:
              type: object
              required: [%q]
              properties:
                %q: {type: string}
      - id: after
        argv: [printf, continued]
`, hooks, name, name)
				e, store := durableExecutor(t, source, nil)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				run, err := e.Run(ctx, RunRequest{Ref: "workflows/main.yml"})
				if err != nil || run == nil || run.Status != RunStatusSucceeded {
					t.Fatalf("schema diagnostic blocked run: %+v %v", run, err)
				}
				job := run.Jobs["task"]
				invalid := job.Steps["invalid"]
				if invalid.FailureClass != "schema" || job.Steps["after"].Outputs["stdout"] != "continued" {
					t.Fatalf("schema continuation changed: %+v", job)
				}
				if lifecycle {
					if invalid.Lifecycle == nil || invalid.Lifecycle.OriginalClass != "schema" {
						t.Fatalf("lost lifecycle schema identity: %+v", invalid)
					}
					for _, hook := range []string{"onFailure", "finally"} {
						results := invalid.Lifecycle.Handlers[hook]
						if len(results) != 1 || results[0].Status != RunStatusSucceeded {
							t.Fatalf("%s not admitted: %+v", hook, invalid.Lifecycle)
						}
					}
				}
				attempts, err := store.Attempts(ctx, run.ID)
				if err != nil {
					t.Fatal(err)
				}
				expected := 2
				if lifecycle {
					expected = 4
				}
				if len(attempts) != expected {
					t.Fatalf("attempts %d want %d", len(attempts), expected)
				}
				before := append([]Attempt(nil), attempts...)
				resumed, _ := e.Resume(ctx, run.ID, nil, false)
				if resumed == nil {
					t.Fatal("completed run unavailable on resume")
				}
				after, err := store.Attempts(ctx, run.ID)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(before, after) {
					t.Fatal("resume replayed completed schema failure or following effects")
				}
			})
		}
	}
}

func TestAgentAndFallbackSchemaNamesPreserveLifecycleAdmission(t *testing.T) {
	for _, name := range schemaDiagnosticNames {
		t.Run(name, func(t *testing.T) {
			source := editNativeWorkflow(t, lifecycleWorkflow, func(w *Workflow) {
				job := w.Jobs["task"]
				job.Steps[0].With["output"] = map[string]any{"format": "json", "repair-attempts": 0, "schema": map[string]any{"type": "object", "required": []any{name}, "properties": map[string]any{name: map[string]any{"type": "string"}}}}
				w.Jobs["task"] = job
			})
			var calls []string
			e, _ := durableExecutor(t, source, agentFunc(func(_ context.Context, req AgentRequest) (map[string]any, error) {
				calls = append(calls, req.AgentID)
				if req.AgentID == "primary" {
					return map[string]any{"text": "{}"}, nil
				}
				return map[string]any{"text": "done", "structured": map[string]any{name: "valid"}}, nil
			}))
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			run, err := e.Run(ctx, RunRequest{Ref: "workflows/main.yml"})
			if err != nil || run == nil || run.Status != RunStatusSucceeded || !reflect.DeepEqual(calls, []string{"primary", "backup", "cleanup"}) {
				t.Fatalf("schema rejected recovery: calls=%v run=%+v err=%v", calls, run, err)
			}
			result := run.Jobs["task"].Steps["work"]
			if result.Lifecycle == nil || result.Lifecycle.OriginalClass != "schema" {
				t.Fatalf("agent validation changed class: %+v", result)
			}
			workflow, err := Parse([]byte(source))
			if err != nil {
				t.Fatal(err)
			}
			invalid := validateLifecycleReplacement(workflow.Jobs["task"].Steps[0], map[string]any{"structured": map[string]any{}}, expressionContext{})
			if invalid == nil || FailureClass(invalid) != "schema" || unsafeWorkerFailureClass(invalid) != "" {
				t.Fatalf("fallback diagnostic changed identity: %v", invalid)
			}
		})
	}
}

func TestSchemaAggregateAuthorizationRetainsWorkerBarrier(t *testing.T) {
	for _, denial := range []string{"403 Forbidden", "authorization failed", "permission denied", "access denied", "unauthorized"} {
		t.Run(denial, func(t *testing.T) {
			failure := errors.Join(structuredOutputFailure("invalid structured output: disk credential uncertain"), errors.New("provider failed: "+denial))
			manager, req, msg := failureFixtureWithSession(t, &failedNativeSession{failure: failure})
			ctx := failureTestContext(t)
			if msg.UnsafeFailureClass != "authentication" {
				t.Fatalf("independent authorization lost barrier: %+v", msg)
			}
			if _, err := manager.AcknowledgeFailure(ctx, req); err == nil {
				t.Fatal("independent authorization was acknowledged")
			}
			messages, err := manager.Messages(ctx, req.RunID, req.WorkerID)
			if err != nil || len(messages) != 1 || !reflect.DeepEqual(messages[0], msg) {
				t.Fatalf("durable authorization identity changed: %+v %v", messages, err)
			}
			if err := manager.StopRun(ctx, req.RunID); !errors.Is(err, process.ErrCleanup) {
				t.Fatalf("authorization lost cleanup barrier: %v", err)
			}
		})
	}
}

func TestConversationSchemaNamesRemainSchemaFailures(t *testing.T) {
	for _, name := range schemaDiagnosticNames {
		t.Run(name, func(t *testing.T) {
			runner := newConversationSession(func(ctx context.Context, req SessionRequest, emit func(ProviderEvent)) (SessionResult, error) {
				result := conversationEvent(req, emit)
				if req.AgentID == "builder" {
					return result, conversationCall(ctx, req, "next", "send", `{"to":"reviewer","message":"review"}`)
				}
				if err := conversationCall(ctx, req, "invalid", "finish", `{}`); err == nil {
					return result, errors.New("invalid completion accepted")
				}
				return result, nil
			})
			source := strings.ReplaceAll(conversationYAML, "answer:", fmt.Sprintf("%q:", name))
			source = strings.Replace(source, "required: [answer]", fmt.Sprintf("required: [%q]", name), 1)
			e, store := durableExecutor(t, source, runner)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			run, err := e.Run(ctx, RunRequest{Ref: "workflows/main.yml", Inputs: map[string]any{"task": "task"}})
			if err == nil || run == nil || run.Status != RunStatusFailed || runner.calls.Load() != 2 {
				t.Fatalf("invalid completion: run=%+v calls=%d err=%v", run, runner.calls.Load(), err)
			}
			if result := run.Jobs["solve"].Steps["solution"]; result.FailureClass != "schema" || run.FailureClass != "schema" || FailureClass(err) != "schema" {
				t.Fatalf("conversation diagnostic changed class: %+v", result)
			}
			attempts, err := store.Attempts(ctx, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, attempt := range attempts {
				if attempt.Conversation == nil || attempt.Conversation.Failure == "" {
					continue
				}
				found = true
				restored := (&conversationExecution{state: attempt.Conversation}).failure()
				if FailureClass(restored) != "schema" || unsafeWorkerFailureClass(restored) != "" {
					t.Fatalf("conversation checkpoint lost schema identity: %v", restored)
				}
			}
			if !found {
				t.Fatal("missing durable conversation failure")
			}
		})
	}
}

func TestCommandSchemaFailureRunAndReusableOutcome(t *testing.T) {
	for _, name := range schemaDiagnosticNames {
		for _, reusable := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reusable=%v", name, reusable), func(t *testing.T) {
				source := fmt.Sprintf(`jobs:
  task:
    steps:
      - id: invalid
        argv: [printf, '{}']
        with:
          output:
            format: json
            schema:
              type: object
              required: [%q]
              properties:
                %q: {type: string}
`, name, name)
				e, store := durableExecutor(t, source, nil)
				jobID := "task"
				if reusable {
					writeWorkflow(t, e.WorkspaceDir, "child.yml", "on: {workflow_call: {}}\n"+source)
					writeWorkflow(t, e.WorkspaceDir, "main.yml", "jobs: {call: {uses: workflows/child.yml}}\n")
					jobID = "call"
				}
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				run, err := e.Run(ctx, RunRequest{Ref: "workflows/main.yml"})
				if err == nil || run == nil || run.Status != RunStatusFailed || run.FailureClass != "schema" || FailureClass(err) != "schema" || run.Jobs[jobID].FailureClass != "schema" {
					t.Fatalf("run aggregation lost schema identity: %+v %v", run, err)
				}
				saved, _, loadErr := store.Load(ctx, run.ID)
				if loadErr != nil || saved.FailureClass != "schema" || saved.Jobs[jobID].FailureClass != "schema" {
					t.Fatalf("durable outcome lost schema identity: %+v %v", saved, loadErr)
				}
			})
		}
	}
}

func TestRedactedStructuredOutputFailureIdentity(t *testing.T) {
	for _, tc := range []struct{ name, message, secret string }{
		{"prefix", "invalid command structured output: $.disk is required", "invalid command"},
		{"property", "invalid command structured output: $.disk-private-token is not allowed", "private-token"},
	} {
		for _, retained := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/retained=%v", tc.name, retained), func(t *testing.T) {
				var schema error = structuredOutputFailure(tc.message)
				if retained {
					schema = lifecycleError(StepExecution{Status: RunStatusFailed, Error: tc.message, FailureClass: "schema"})
				}
				secrets := map[string]string{"secret": tc.secret}
				for _, err := range []error{
					RedactError(schema, secrets),
					RedactError(fmt.Errorf("step failed: %w", schema), secrets),
					fmt.Errorf("step failed: %w", RedactError(schema, secrets)),
					errors.Join(errors.New("ordinary failure"), RedactError(schema, secrets)),
				} {
					if strings.Contains(err.Error(), tc.secret) {
						t.Fatal("secret was not redacted")
					}
					if class := FailureClass(err); class != "schema" {
						t.Fatalf("redacted schema became %s: %v", class, err)
					}
					if unsafe := unsafeWorkerFailureClass(err); unsafe != "" {
						t.Fatalf("redacted schema became unsafe %s: %v", unsafe, err)
					}
					for _, independent := range []struct {
						err    error
						unsafe string
					}{
						{errors.New("403 Forbidden"), "authentication"},
						{&runtimeexec.StorageError{Err: errors.New("write: no space left on device")}, "storage"},
						{context.Canceled, "canceled"},
					} {
						mixed := RedactError(errors.Join(err, independent.err), secrets)
						if got := unsafeWorkerFailureClass(mixed); got != independent.unsafe {
							t.Fatalf("redaction lost independent safety %s: got %s", independent.unsafe, got)
						}
					}
				}
			})
		}
	}
}

func TestRedactedSchemaRunOutcome(t *testing.T) {
	for _, tc := range []struct{ name, output, schema, secret string }{
		{"prefix", "{}", "type: object, required: [disk], properties: {disk: {type: string}}", "invalid command"},
		{"property", `{"disk-private-token":true}`, "type: object, additionalProperties: false", "private-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := fmt.Sprintf("jobs: {task: {steps: [{id: invalid, argv: [fake-output], with: {output: {format: json, schema: {%s}}}}]}}\n", tc.schema)
			e, store := durableExecutor(t, source, nil)
			e.Boundary = &failureCommandBoundary{output: map[string]any{"stdout": tc.output}}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			run, err := e.Run(ctx, RunRequest{Ref: "workflows/main.yml", Secrets: map[string]string{"secret": tc.secret}})
			if err == nil || run == nil || run.FailureClass != "schema" || FailureClass(err) != "schema" || unsafeWorkerFailureClass(err) != "" {
				t.Fatalf("redaction changed schema outcome: %+v %v", run, err)
			}
			if strings.Contains(run.Error, tc.secret) || strings.Contains(err.Error(), tc.secret) {
				t.Fatal("run exposed secret")
			}
			saved, _, loadErr := store.Load(ctx, run.ID)
			if loadErr != nil || saved.FailureClass != "schema" {
				t.Fatalf("saved redacted schema outcome changed: %+v %v", saved, loadErr)
			}
		})
	}
}

type failureCommandBoundary struct {
	boundCommandBoundary
	failure error
	output  map[string]any
}

func (b *failureCommandBoundary) RunCommand(context.Context, CommandRequest) (map[string]any, error) {
	b.calls++
	return b.output, b.failure
}

func TestTypedSafetyRunAndReusableOutcome(t *testing.T) {
	for _, tc := range []struct {
		name          string
		failure       error
		class, status string
		identity      error
	}{
		{"storage", &runtimeexec.StorageError{Err: errors.New("write: no space left on device")}, "storage", RunStatusFailed, nil},
		{"cleanup", fmt.Errorf("%w: teardown rejected", process.ErrCleanup), "needs_attention", RunStatusNeedsAttention, process.ErrCleanup},
		{"prerequisite", fmt.Errorf("%w: unavailable", operational.ErrUnavailable), "prerequisite", RunStatusNeedsAttention, operational.ErrUnavailable},
		{"integrity", ErrActionIntegrity, "action_integrity", RunStatusNeedsAttention, ErrActionIntegrity},
		{"cancellation", context.Canceled, "canceled", RunStatusFailed, context.Canceled},
	} {
		for _, reusable := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reusable=%v", tc.name, reusable), func(t *testing.T) {
				source := "jobs: {task: {steps: [{id: fail, argv: [blocked-fake], continue-on-error: true, finally: [{id: cleanup, argv: [must-not-run]}]}, {id: after, argv: [must-not-run]}]}}\n"
				e, store := durableExecutor(t, source, nil)
				boundary := &failureCommandBoundary{failure: tc.failure}
				e.Boundary = boundary
				jobID := "task"
				if reusable {
					writeWorkflow(t, e.WorkspaceDir, "child.yml", "on: {workflow_call: {}}\n"+source)
					writeWorkflow(t, e.WorkspaceDir, "main.yml", "jobs: {call: {uses: workflows/child.yml}}\n")
					jobID = "call"
				}
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				run, err := e.Run(ctx, RunRequest{Ref: "workflows/main.yml"})
				if err == nil || run == nil || run.Status != tc.status || run.FailureClass != tc.class || FailureClass(err) != tc.class || run.Jobs[jobID].FailureClass != tc.class || boundary.calls != 1 {
					t.Fatalf("typed safety lost outcome or barrier: calls=%d run=%+v err=%v", boundary.calls, run, err)
				}
				if !hardExecutionFailure(err) || tc.identity != nil && !errors.Is(err, tc.identity) {
					t.Fatalf("typed safety lost returned identity: %v", err)
				}
				saved, _, loadErr := store.Load(ctx, run.ID)
				if loadErr != nil || saved.FailureClass != tc.class || saved.Jobs[jobID].FailureClass != tc.class {
					t.Fatalf("durable safety outcome changed: %+v %v", saved, loadErr)
				}
				if tc.name == "storage" {
					if err := store.Recover(ctx); err != nil {
						t.Fatal(err)
					}
					resumed, resumeErr := e.Resume(ctx, run.ID, nil, false)
					if resumeErr == nil || resumed == nil || resumed.FailureClass != "storage" || FailureClass(resumeErr) != "storage" || boundary.calls != 1 {
						t.Fatalf("resume lost storage outcome or replayed effects: calls=%d run=%+v err=%v", boundary.calls, resumed, resumeErr)
					}
				}
			})
		}
	}
}

type scriptedCommandBoundary struct {
	boundCommandBoundary
	run func(context.Context, CommandRequest) (map[string]any, error)
}

func (b scriptedCommandBoundary) RunCommand(ctx context.Context, req CommandRequest) (map[string]any, error) {
	return b.run(ctx, req)
}

func TestMixedSchemaCancellationRunRecovery(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		for _, reusable := range []bool{false, true} {
			for _, legacy := range []bool{false, true} {
				t.Run(fmt.Sprintf("parallel=%v/reusable=%v/legacy=%v", parallel, reusable, legacy), func(t *testing.T) {
					source := `jobs:
  task:
    steps:
      - id: invalid
        argv: [schema-output]
        continue-on-error: true
        with:
          output:
            format: json
            schema: {type: object, required: [disk], properties: {disk: {type: string}}}
        onFailure:
          - id: observer
            argv: [cancel-observer]
        finally:
          - id: cleanup
            argv: [must-not-run]
      - id: after
        argv: [must-not-run]
`
					if parallel {
						source = `jobs:
  task:
    steps:
      - id: block
        parallel:
          - id: invalid
            argv: [schema-output]
            with:
              output:
                format: json
                schema: {type: object, required: [disk], properties: {disk: {type: string}}}
          - id: sibling
            argv: [wait-for-cancel]
      - id: after
        argv: [must-not-run]
`
					}
					e, store := durableExecutor(t, source, nil)
					jobID := "task"
					if reusable {
						writeWorkflow(t, e.WorkspaceDir, "child.yml", "on: {workflow_call: {}}\n"+source)
						writeWorkflow(t, e.WorkspaceDir, "main.yml", "jobs: {call: {uses: workflows/child.yml}}\n")
						jobID = "call"
					}
					siblingStarted := make(chan struct{})
					var calls atomic.Int32
					e.Boundary = &scriptedCommandBoundary{run: func(ctx context.Context, req CommandRequest) (map[string]any, error) {
						calls.Add(1)
						switch req.Argv[0] {
						case "schema-output":
							if parallel {
								select {
								case <-siblingStarted:
								case <-ctx.Done():
									return nil, ctx.Err()
								}
							}
							return map[string]any{"stdout": "{}"}, nil
						case "cancel-observer":
							return nil, context.Canceled
						case "wait-for-cancel":
							close(siblingStarted)
							<-ctx.Done()
							return nil, ctx.Err()
						default:
							return nil, fmt.Errorf("unexpected command %q", req.Argv[0])
						}
					}}
					ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
					defer cancel()
					assertOutcome := func(run *Run, err error) {
						t.Helper()
						if ctx.Err() != nil || err == nil || run == nil || run.Status != RunStatusFailed || run.FailureClass != "schema" || FailureClass(err) != "schema" || !errors.Is(err, context.Canceled) || cancellationOnly(err) || !hardExecutionFailure(err) || unsafeFailureClass(err) != "canceled" || retainedJobUnsafeClass(run.Jobs[jobID]) != "canceled" {
							t.Fatalf("mixed cancellation identity lost: run=%+v err=%v unsafe=%s", run, err, unsafeFailureClass(err))
						}
					}
					run, err := e.Run(ctx, RunRequest{Ref: "workflows/main.yml"})
					assertOutcome(run, err)
					if calls.Load() != 2 {
						t.Fatalf("unsafe failure admitted extra commands: %d", calls.Load())
					}
					saved, _, err := store.Load(ctx, run.ID)
					if err != nil {
						t.Fatal(err)
					}
					if saved.Jobs[jobID].UnsafeFailureClass != "canceled" {
						t.Fatalf("job lost durable unsafe identity: %+v", saved.Jobs[jobID])
					}
					if legacy {
						var strip func(map[string]JobExecution)
						strip = func(jobs map[string]JobExecution) {
							for id, job := range jobs {
								job.UnsafeFailureClass = ""
								strip(job.ChildJobs)
								jobs[id] = job
							}
						}
						strip(saved.Jobs)
						if err := store.Save(ctx, saved); err != nil {
							t.Fatal(err)
						}
					}
					if err := store.Close(); err != nil {
						t.Fatal(err)
					}
					reopened, err := OpenSQLite(store.Dir)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = reopened.Close() })
					e.Store = reopened
					if err := reopened.Recover(ctx); err != nil {
						t.Fatal(err)
					}
					resumed, resumeErr := e.Resume(ctx, run.ID, nil, false)
					if parallel {
						// Failed ordinary branch attempts retain the existing explicit
						// retry guard; observing recovery must not replay those effects.
						if resumed != nil || resumeErr == nil || !strings.Contains(resumeErr.Error(), "retry_uncertain") || ctx.Err() != nil {
							t.Fatalf("parallel recovery bypassed uncertainty guard: %+v %v", resumed, resumeErr)
						}
						retained, _, loadErr := reopened.Load(ctx, run.ID)
						if loadErr != nil || retainedJobUnsafeClass(retained.Jobs[jobID]) != "canceled" {
							t.Fatalf("guarded parallel recovery lost cancellation evidence: %+v %v", retained, loadErr)
						}
					} else {
						assertOutcome(resumed, resumeErr)
					}
					if calls.Load() != 2 {
						t.Fatalf("resume replayed failed or canceled effects: %d", calls.Load())
					}
				})
			}
		}
	}
}

func TestMixedOrdinaryCancellationRunRecovery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
		class   string
	}{
		{"command", errors.New("command failed independently"), "command"},
		{"provider", ErrProviderFailure, "provider_failure"},
		{"usage", ErrUsageExhausted, "usage_exhausted"},
	} {
		for _, reusable := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reusable=%v", tc.name, reusable), func(t *testing.T) {
				source := "jobs: {task: {steps: [{id: fail, argv: [blocked-fake], continue-on-error: true, finally: [{id: cleanup, argv: [must-not-run]}]}, {id: after, argv: [must-not-run]}]}}\n"
				e, store := durableExecutor(t, source, nil)
				boundary := &failureCommandBoundary{failure: errors.Join(tc.failure, context.Canceled)}
				e.Boundary = boundary
				jobID := "task"
				if reusable {
					writeWorkflow(t, e.WorkspaceDir, "child.yml", "on: {workflow_call: {}}\n"+source)
					writeWorkflow(t, e.WorkspaceDir, "main.yml", "jobs: {call: {uses: workflows/child.yml}}\n")
					jobID = "call"
				}
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				check := func(run *Run, err error) {
					t.Helper()
					if ctx.Err() != nil || run == nil || err == nil || run.Status != RunStatusFailed || run.FailureClass != tc.class || FailureClass(err) != tc.class || !errors.Is(err, context.Canceled) || cancellationOnly(err) || !hardExecutionFailure(err) || run.Jobs[jobID].UnsafeFailureClass != "canceled" || boundary.calls != 1 {
						t.Fatalf("mixed ordinary cancellation lost identity or barrier: calls=%d run=%+v err=%v", boundary.calls, run, err)
					}
					if tc.failure == ErrProviderFailure || tc.failure == ErrUsageExhausted {
						if !errors.Is(err, tc.failure) {
							t.Fatalf("lost original typed failure: %v", err)
						}
					}
				}
				run, err := e.Run(ctx, RunRequest{Ref: "workflows/main.yml"})
				check(run, err)
				if err := store.Recover(ctx); err != nil {
					t.Fatal(err)
				}
				resumed, resumeErr := e.Resume(ctx, run.ID, nil, false)
				check(resumed, resumeErr)
			})
		}
	}
}

func TestSchemaAuthorizationRunRecoveryAndWorkerReceipt(t *testing.T) {
	for _, denial := range []string{"403 Forbidden", "authorization failed", "permission denied", "access denied", "unauthorized"} {
		for _, reusable := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reusable=%v", denial, reusable), func(t *testing.T) {
				source := `jobs:
  task:
    steps:
      - id: invalid
        argv: [schema-output]
        with:
          output:
            format: json
            schema: {type: object, required: [field-private-token], properties: {field-private-token: {type: string}}}
        onFailure:
          - id: observer
            argv: [authorization-error]
`
				e, store := durableExecutor(t, source, nil)
				jobID := "task"
				if reusable {
					writeWorkflow(t, e.WorkspaceDir, "child.yml", "on: {workflow_call: {}}\n"+source)
					writeWorkflow(t, e.WorkspaceDir, "main.yml", "jobs: {call: {uses: workflows/child.yml}}\n")
					jobID = "call"
				}
				var calls atomic.Int32
				e.Boundary = &scriptedCommandBoundary{run: func(_ context.Context, req CommandRequest) (map[string]any, error) {
					calls.Add(1)
					if req.Argv[0] == "schema-output" {
						return map[string]any{"stdout": "{}"}, nil
					}
					return nil, errors.New("provider failed: " + denial)
				}}
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				assertOutcome := func(run *Run, err error) {
					t.Helper()
					if run == nil || err == nil || FailureClass(err) != "schema" || run.FailureClass != "schema" || hardExecutionFailure(err) || unsafeWorkerFailureClass(err) != "authentication" || retainedJobWorkerUnsafeClass(run.Jobs[jobID]) != "authentication" {
						t.Fatalf("independent worker authorization lost: run=%+v err=%v shared=%s worker=%s", run, err, unsafeFailureClass(err), unsafeWorkerFailureClass(err))
					}
					// Both partial schema redaction and complete authorization redaction
					// must preserve the policy identity in the retained error tree.
					redacted := RedactError(err, map[string]string{"schema": "private-token", "provider": denial})
					if strings.Contains(redacted.Error(), denial) || FailureClass(redacted) != "schema" || unsafeWorkerFailureClass(redacted) != "authentication" {
						t.Fatalf("redaction changed retained policy: %v", redacted)
					}
				}
				run, err := e.Run(ctx, RunRequest{Ref: "workflows/main.yml"})
				assertOutcome(run, err)
				manager, req, msg := failureFixtureWithSession(t, &failedNativeSession{failure: err})
				if msg.UnsafeFailureClass != "authentication" {
					t.Fatalf("run error lost worker message barrier: %+v", msg)
				}
				if _, ackErr := manager.AcknowledgeFailure(failureTestContext(t), req); ackErr == nil {
					t.Fatal("aggregated authorization failure was acknowledged")
				}
				if stopErr := manager.StopRun(failureTestContext(t), req.RunID); !errors.Is(stopErr, process.ErrCleanup) {
					t.Fatalf("aggregated authorization lost cleanup barrier: %v", stopErr)
				}
				saved, _, loadErr := store.Load(ctx, run.ID)
				if loadErr != nil || saved.Jobs[jobID].WorkerUnsafeFailureClass != "authentication" {
					t.Fatalf("missing durable worker evidence: %+v %v", saved, loadErr)
				}
				// Remove every introduced worker field in root/child runs and
				// attempts, including nested handlers, to model a legacy database.
				stripLegacyWorkerCheckpoints(t, ctx, store, run.ID, map[string]bool{})
				if closeErr := store.Close(); closeErr != nil {
					t.Fatal(closeErr)
				}
				reopened, openErr := OpenSQLite(store.Dir)
				if openErr != nil {
					t.Fatal(openErr)
				}
				t.Cleanup(func() { _ = reopened.Close() })
				e.Store = reopened
				if recoverErr := reopened.Recover(ctx); recoverErr != nil {
					t.Fatal(recoverErr)
				}
				resumed, resumeErr := e.Resume(ctx, run.ID, nil, false)
				assertOutcome(resumed, resumeErr)
				if calls.Load() != 2 {
					t.Fatalf("replayed provider effects: %d", calls.Load())
				}
			})
		}
	}
}

func TestConversationMixedFailureRecovery(t *testing.T) {
	for _, name := range []string{"answer", "disk", "permission denied"} {
		for _, independent := range []struct {
			name           string
			err            error
			shared, worker string
		}{
			{"canceled", context.Canceled, "canceled", "canceled"},
			{"authorization", errors.New("provider failed: 403 Forbidden"), "", "authentication"},
		} {
			t.Run(name+"/"+independent.name, func(t *testing.T) {
				runner := newConversationSession(func(ctx context.Context, req SessionRequest, emit func(ProviderEvent)) (SessionResult, error) {
					result := conversationEvent(req, emit)
					if req.AgentID == "builder" {
						return result, conversationCall(ctx, req, "next", "send", `{"to":"reviewer","message":"review"}`)
					}
					return result, rejectedConversationFinish(ctx, req, independent.err)
				})
				source := strings.ReplaceAll(conversationYAML, "answer:", fmt.Sprintf("%q:", name))
				source = strings.Replace(source, "required: [answer]", fmt.Sprintf("required: [%q]", name), 1)
				source = strings.Replace(source, "        conversation:", "        continue-on-error: true\n        conversation:", 1)
				// Cancellation must block continuation. Worker-only authorization
				// remains subject to the existing shared continuation policy.
				if independent.shared != "" {
					source += "      - id: after\n        argv: [must-not-run]\n"
				}
				e, store := durableExecutor(t, source, runner)
				boundary := &failureCommandBoundary{failure: errors.New("unexpected downstream command")}
				e.Boundary = boundary
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				assertOutcome := func(run *Run, err error) {
					t.Helper()
					step := run.Jobs["solve"].Steps["solution"]
					if ctx.Err() != nil || step.FailureClass != "schema" || step.UnsafeFailureClass != independent.shared || step.WorkerUnsafeFailureClass != independent.worker {
						t.Fatalf("conversation lost mixed evidence: %+v err=%v", step, err)
					}
					if independent.shared != "" && (err == nil || !errors.Is(err, context.Canceled) || !hardExecutionFailure(err) || run.Status != RunStatusFailed || boundary.calls != 0) {
						t.Fatalf("conversation admitted canceled failure: %+v %v calls=%d", run, err, boundary.calls)
					}
				}
				run, err := e.Run(ctx, RunRequest{Ref: "workflows/main.yml", Inputs: map[string]any{"task": "task"}})
				if run == nil {
					t.Fatal(err)
				}
				assertOutcome(run, err)
				attempts, attemptErr := store.Attempts(ctx, run.ID)
				if attemptErr != nil {
					t.Fatal(attemptErr)
				}
				found := false
				for _, attempt := range attempts {
					if attempt.Conversation == nil || attempt.Conversation.Failure == "" {
						continue
					}
					found = true
					restored := (&conversationExecution{state: attempt.Conversation}).failure()
					if FailureClass(restored) != "schema" || unsafeFailureClass(restored) != independent.shared || unsafeWorkerFailureClass(restored) != independent.worker {
						t.Fatalf("conversation checkpoint dropped independent failure: %+v %v", attempt.Conversation, restored)
					}
				}
				if !found {
					t.Fatal("missing conversation failure checkpoint")
				}
				if closeErr := store.Close(); closeErr != nil {
					t.Fatal(closeErr)
				}
				reopened, openErr := OpenSQLite(store.Dir)
				if openErr != nil {
					t.Fatal(openErr)
				}
				t.Cleanup(func() { _ = reopened.Close() })
				e.Store = reopened
				if recoverErr := reopened.Recover(ctx); recoverErr != nil {
					t.Fatal(recoverErr)
				}
				resumed, resumeErr := e.Resume(ctx, run.ID, nil, true)
				if resumed == nil {
					t.Fatal(resumeErr)
				}
				assertOutcome(resumed, resumeErr)
				if runner.calls.Load() != 2 {
					t.Fatalf("replayed failed participant: %d", runner.calls.Load())
				}
			})
		}
	}
}

func stripLegacyWorkerStepMetadata(step StepExecution) StepExecution {
	step.WorkerUnsafeFailureClass = ""
	step.FailureIdentities = nil
	if step.Lifecycle != nil {
		for kind, handlers := range step.Lifecycle.Handlers {
			for index, handler := range handlers {
				handlers[index] = stripLegacyWorkerStepMetadata(handler)
			}
			step.Lifecycle.Handlers[kind] = handlers
		}
	}
	return step
}

func stripLegacyWorkerJobMetadata(jobs map[string]JobExecution) (childRuns []string) {
	for id, job := range jobs {
		job.WorkerUnsafeFailureClass = ""
		job.FailureIdentities = nil
		for stepID, step := range job.Steps {
			job.Steps[stepID] = stripLegacyWorkerStepMetadata(step)
		}
		if job.ChildRunID != "" {
			childRuns = append(childRuns, job.ChildRunID)
		}
		childRuns = append(childRuns, stripLegacyWorkerJobMetadata(job.ChildJobs)...)
		for _, item := range job.Items {
			childRuns = append(childRuns, stripLegacyWorkerJobMetadata(item.Jobs)...)
		}
		for _, iteration := range job.Iterations {
			for stepID, step := range iteration.Steps {
				iteration.Steps[stepID] = stripLegacyWorkerStepMetadata(step)
			}
		}
		jobs[id] = job
	}
	return childRuns
}

func stripLegacyWorkerCheckpoints(t *testing.T, ctx context.Context, store *SQLiteStore, runID string, visited map[string]bool) {
	t.Helper()
	if visited[runID] {
		return
	}
	visited[runID] = true
	run, _, err := store.Load(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	childRuns := stripLegacyWorkerJobMetadata(run.Jobs)
	encoded, err := json.Marshal(run)
	if err != nil || strings.Contains(string(encoded), "worker_unsafe_failure_class") {
		t.Fatalf("legacy run still has worker fields: %s %v", encoded, err)
	}
	if err := store.Save(ctx, run); err != nil {
		t.Fatal(err)
	}
	attempts, err := store.Attempts(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	for _, attempt := range attempts {
		attempt.Result = stripLegacyWorkerStepMetadata(attempt.Result)
		if attempt.Conversation != nil {
			attempt.Conversation.WorkerUnsafeFailureClass = ""
			attempt.Conversation.FailureIdentities = nil
		}
		encoded, err := json.Marshal(attempt)
		if err != nil || strings.Contains(string(encoded), "worker_unsafe_failure_class") || strings.Contains(string(encoded), "workerUnsafeFailureClass") {
			t.Fatalf("legacy attempt still has worker fields: %s %v", encoded, err)
		}
		// Completed attempts are immutable through the production journal API.
		// This disposable fixture deliberately writes the older wire format.
		if _, err := store.db.ExecContext(ctx, "UPDATE attempts SET record=? WHERE id=?", encoded, attempt.ID); err != nil {
			t.Fatal(err)
		}
	}
	for _, childID := range childRuns {
		stripLegacyWorkerCheckpoints(t, ctx, store, childID, visited)
	}
}

func TestLegacyWorkerAuthorizationCheckpointEvidence(t *testing.T) {
	for _, location := range []string{"step", "handler", "child", "child-summary", "item", "item-summary", "history"} {
		for _, independent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/independent=%v", location, independent), func(t *testing.T) {
				// The schema diagnostic itself contains worker authorization
				// signal. Only the separate ordinary failure may establish a guard.
				schema := StepExecution{Status: RunStatusFailed, FailureClass: "schema", Error: "invalid structured output: missing 403 forbidden permission denied authorization credential"}
				evidence := schema
				if independent {
					evidence = StepExecution{Status: RunStatusFailed, FailureClass: "execution", Error: "provider failed: 403 Forbidden"}
				}
				job := JobExecution{Status: RunStatusFailed, FailureClass: "schema", Error: schema.Error, Steps: map[string]StepExecution{"invalid": schema}}
				child := JobExecution{Status: RunStatusFailed, FailureClass: "schema", Error: schema.Error, Steps: map[string]StepExecution{"evidence": evidence}}
				if strings.HasSuffix(location, "-summary") {
					child.Steps = nil
					child.FailureClass, child.Error = evidence.FailureClass, evidence.Error
				}
				switch location {
				case "step":
					job.Steps["evidence"] = evidence
				case "handler":
					schema.Lifecycle = &StepLifecycle{Handlers: map[string][]StepExecution{"onFailure": {evidence}}}
					job.Steps["invalid"] = schema
				case "child", "child-summary":
					job.ChildJobs = map[string]JobExecution{"child": child}
				case "item", "item-summary":
					job.Items = []IterationItemResult{{Jobs: map[string]JobExecution{"child": child}}}
				case "history":
					job.Iterations = []JobIteration{{Steps: map[string]StepExecution{"evidence": evidence}}}
				}
				// Round-trip the legacy wire representation, which has none of
				// the new optional worker-policy summaries at any depth.
				encoded, err := json.Marshal(job)
				if err != nil || strings.Contains(string(encoded), "worker_unsafe_failure_class") {
					t.Fatalf("invalid legacy fixture: %s %v", encoded, err)
				}
				var restored JobExecution
				if err := json.Unmarshal(encoded, &restored); err != nil {
					t.Fatal(err)
				}
				outcome := jobRunOutcome(map[string]Job{"task": {}}, map[string]JobExecution{"task": restored}, []string{"task"}, false, nil, nil)
				want := ""
				if independent {
					want = "authentication"
				}
				if outcome.status != RunStatusFailed || outcome.failureClass != "schema" || hardExecutionFailure(outcome.err) || unsafeWorkerFailureClass(outcome.err) != want {
					t.Fatalf("legacy arbitration changed policy: %+v worker=%s want=%s", outcome, unsafeWorkerFailureClass(outcome.err), want)
				}
				redacted := RedactError(outcome.err, map[string]string{"secret": "invalid structured output"})
				if FailureClass(redacted) != "schema" || unsafeWorkerFailureClass(redacted) != want {
					t.Fatalf("legacy redaction lost policy: %v", redacted)
				}
			})
		}
	}
}

func rejectedConversationFinish(ctx context.Context, req SessionRequest, independent error) error {
	if err := conversationCall(ctx, req, "invalid", "finish", `{}`); err == nil {
		return errors.New("invalid completion accepted")
	}
	return independent
}

func TestConversationAcceptedFinishReturnsPromptly(t *testing.T) {
	runner := newConversationSession(func(ctx context.Context, req SessionRequest, emit func(ProviderEvent)) (SessionResult, error) {
		result := conversationEvent(req, emit)
		if req.AgentID == "builder" {
			return result, conversationCall(ctx, req, "next", "send", `{"to":"reviewer","message":"review"}`)
		}
		return result, rejectedConversationFinish(ctx, req, context.Canceled)
	})
	// Deliberately accept the empty completion to exercise the regression
	// callback's failure branch without exiting the executor's worker goroutine.
	source := strings.Replace(conversationYAML, "required: [answer]", "required: []", 1)
	e, _ := durableExecutor(t, source, runner)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	run, err := e.Run(ctx, RunRequest{Ref: "workflows/main.yml", Inputs: map[string]any{"task": "task"}})
	if ctx.Err() != nil || run == nil || run.Status != RunStatusFailed || err == nil || !strings.Contains(err.Error(), "invalid completion accepted") || runner.calls.Load() != 2 {
		t.Fatalf("accepted completion failed to return its diagnostic: run=%+v err=%v calls=%d", run, err, runner.calls.Load())
	}
}

func TestRenderedContractFailurePreservesAdmission(t *testing.T) {
	for _, name := range schemaDiagnosticNames {
		for _, kind := range []string{"command", "agent", "conversation"} {
			for _, lifecycle := range []bool{false, true} {
				if kind == "conversation" && lifecycle {
					continue // Conversations cannot own lifecycle handlers.
				}
				t.Run(fmt.Sprintf("%s/%s/lifecycle=%v", name, kind, lifecycle), func(t *testing.T) {
					form, controls := "        argv: [schema-output]\n", ""
					if kind == "agent" {
						form, controls = "        uses: agent/run\n", "          agent: primary.yaml\n          prompt: task\n"
					} else if kind == "conversation" {
						form = "        conversation: [builder, reviewer]\n        finishBy: reviewer\n        prompt: task\n"
					}
					hooks := ""
					if lifecycle {
						hooks = "        onFailure:\n          - id: report\n            argv: [reported]\n        finally:\n          - id: cleanup\n            argv: [cleaned]\n"
					}
					source := fmt.Sprintf(`jobs:
  task:
    steps:
      - id: invalid
%s        continue-on-error: true
%s        with:
%s          output:
            format: json
            schema:
              type: object
              properties:
                %q: {type: string, pattern: '${{ inputs.pattern }}'}
      - id: after
        argv: [continued]
`, form, hooks, controls, name)
					var providerCalls atomic.Int32
					var runner AgentRunner = agentFunc(func(context.Context, AgentRequest) (map[string]any, error) {
						providerCalls.Add(1)
						return nil, errors.New("unexpected provider dispatch")
					})
					if kind == "conversation" {
						runner = newConversationSession(func(context.Context, SessionRequest, func(ProviderEvent)) (SessionResult, error) {
							providerCalls.Add(1)
							return SessionResult{}, errors.New("unexpected conversation dispatch")
						})
					}
					e, _ := durableExecutor(t, source, runner)
					var commands []string
					e.Boundary = &scriptedCommandBoundary{run: func(_ context.Context, req CommandRequest) (map[string]any, error) {
						commands = append(commands, req.Argv[0])
						return map[string]any{"stdout": "{}"}, nil
					}}
					ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
					defer cancel()
					run, err := e.Run(ctx, RunRequest{Ref: "workflows/main.yml", Inputs: map[string]any{"pattern": "["}})
					if err != nil || run == nil || run.Status != RunStatusSucceeded || providerCalls.Load() != 0 {
						t.Fatalf("rendered contract changed admission: run=%+v err=%v provider=%d", run, err, providerCalls.Load())
					}
					step := run.Jobs["task"].Steps["invalid"]
					if step.FailureClass != "schema" || step.UnsafeFailureClass != "" || step.WorkerUnsafeFailureClass != "" || !strings.Contains(step.Error, "invalid agent output schema") || !strings.Contains(step.Error, name) {
						t.Fatalf("rendered schema data changed identity: %+v", step)
					}
					want := []string{}
					if kind == "command" {
						want = append(want, "schema-output")
					}
					if lifecycle {
						want = append(want, "reported", "cleaned")
					}
					want = append(want, "continued")
					if !reflect.DeepEqual(commands, want) {
						t.Fatalf("rendered contract blocked handlers/continuation: got=%v want=%v", commands, want)
					}
				})
			}
		}
		step := Step{Uses: "agent/run", With: map[string]any{"output": map[string]any{"schema": map[string]any{"type": "object", "properties": map[string]any{name: map[string]any{"type": "string", "pattern": "${{ inputs.pattern }}"}}}}}}
		err := validateLifecycleReplacement(step, map[string]any{"structured": map[string]any{}}, expressionContext{Inputs: map[string]any{"pattern": "["}})
		if err == nil || FailureClass(err) != "schema" || hardExecutionFailure(err) || unsafeWorkerFailureClass(err) != "" || !strings.Contains(err.Error(), name) {
			t.Fatalf("rendered fallback contract changed identity: %v", err)
		}
	}
}

func TestRenderedContractKeepsProviderFailure(t *testing.T) {
	source := `jobs:
  task:
    steps:
      - id: task
        uses: agent/run
        with:
          agent: primary.yaml
          prompt: task
          output:
            schema: {type: object, properties: {disk: {type: string, pattern: '${{ inputs.pattern }}'}}}
`
	var calls atomic.Int32
	e, _ := durableExecutor(t, source, agentFunc(func(context.Context, AgentRequest) (map[string]any, error) {
		calls.Add(1)
		return nil, fmt.Errorf("provider disk diagnostic: %w", ErrProviderFailure)
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	run, err := e.Run(ctx, RunRequest{Ref: "workflows/main.yml", Inputs: map[string]any{"pattern": "a"}})
	if err == nil || run == nil || !errors.Is(err, ErrProviderFailure) || FailureClass(err) != "provider_failure" || calls.Load() != 1 {
		t.Fatalf("runtime contract consumed provider identity: run=%+v err=%v calls=%d", run, err, calls.Load())
	}
}

func TestConversationCleanupIdentityRecovery(t *testing.T) {
	storage := &runtimeexec.StorageError{Err: errors.New("write: no space left on device")}
	for _, tc := range []struct {
		name    string
		err     error
		causes  []error
		cleanup bool
	}{
		{"cleanup", process.ErrCleanup, []error{process.ErrCleanup}, true},
		{"cleanup_canceled", errors.Join(process.ErrCleanup, context.Canceled), []error{process.ErrCleanup, context.Canceled}, true},
		{"cleanup_integrity", errors.Join(process.ErrCleanup, ErrActionIntegrity), []error{process.ErrCleanup, ErrActionIntegrity}, true},
		{"cleanup_prerequisite", errors.Join(process.ErrCleanup, operational.ErrUnavailable), []error{process.ErrCleanup, operational.ErrUnavailable}, true},
		{"combined", errors.Join(process.ErrCleanup, ErrActionIntegrity, operational.ErrUnavailable, errStepPersistence, context.Canceled, ErrProviderFailure, ErrUsageExhausted, storage), []error{process.ErrCleanup, ErrActionIntegrity, operational.ErrUnavailable, errStepPersistence, context.Canceled, ErrProviderFailure, ErrUsageExhausted}, true},
		{"uncertain_text", errors.New("participant uncertain"), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := newConversationSession(func(ctx context.Context, req SessionRequest, emit func(ProviderEvent)) (SessionResult, error) {
				result := conversationEvent(req, emit)
				if req.AgentID == "builder" {
					return result, conversationCall(ctx, req, "next", "send", `{"to":"reviewer","message":"review"}`)
				}
				return result, rejectedConversationFinish(ctx, req, tc.err)
			})
			source := strings.Replace(conversationYAML, "  solve:\n", "  solve:\n    continue-on-error: true\n", 1)
			source += "  dependent:\n    needs: solve\n    steps:\n      - id: after\n        argv: [dependent-effect]\n"
			e, store := durableExecutor(t, source, runner)
			var effects atomic.Int32
			e.Boundary = &scriptedCommandBoundary{run: func(context.Context, CommandRequest) (map[string]any, error) {
				effects.Add(1)
				return map[string]any{"stdout": "done"}, nil
			}}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			assertOutcome := func(run *Run, err error) {
				t.Helper()
				if run == nil || ctx.Err() != nil || errors.Is(err, process.ErrCleanup) != tc.cleanup {
					t.Fatalf("conversation cleanup identity changed: run=%+v err=%v", run, err)
				}
				if tc.cleanup {
					if run.Status != RunStatusNeedsAttention || run.Jobs["solve"].Status != RunStatusNeedsAttention || run.Jobs["dependent"].Status != RunStatusSkipped || effects.Load() != 0 {
						t.Fatalf("cleanup admitted dependent job: run=%+v err=%v effects=%d", run, err, effects.Load())
					}
					for _, cause := range tc.causes {
						if !errors.Is(err, cause) {
							t.Fatalf("lost combined cause %v: %v", cause, err)
						}
					}
					if tc.name == "combined" {
						var restoredStorage *runtimeexec.StorageError
						if !errors.As(err, &restoredStorage) {
							t.Fatalf("lost combined runtime storage: %v", err)
						}
					}
				} else if err != nil || run.Status != RunStatusSucceeded || run.Jobs["solve"].Status != RunStatusFailed || run.Jobs["dependent"].Status != RunStatusSucceeded || effects.Load() != 1 {
					t.Fatalf("uncertainty text became cleanup: run=%+v err=%v effects=%d", run, err, effects.Load())
				}
			}
			run, err := e.Run(ctx, RunRequest{Ref: "workflows/main.yml", Inputs: map[string]any{"task": "task"}})
			assertOutcome(run, err)
			attempts, err := store.Attempts(ctx, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, attempt := range attempts {
				if attempt.Conversation == nil || attempt.Conversation.Failure == "" {
					continue
				}
				found = true
				restored := (&conversationExecution{state: attempt.Conversation}).failure()
				if errors.Is(restored, process.ErrCleanup) != tc.cleanup {
					t.Fatalf("checkpoint guessed/lost cleanup: %+v %v", attempt.Conversation, restored)
				}
				for _, cause := range tc.causes {
					if !errors.Is(restored, cause) {
						t.Fatalf("conversation checkpoint lost %v: %v", cause, restored)
					}
				}
			}
			if !found {
				t.Fatal("missing conversation checkpoint")
			}
			saved, _, loadErr := store.Load(ctx, run.ID)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			job := saved.Jobs["solve"]
			job.FailureIdentities = nil
			saved.Jobs["solve"] = job
			if tc.cleanup {
				outcome := jobRunOutcome(map[string]Job{"solve": {ContinueOnError: true}, "dependent": {}}, saved.Jobs, []string{"solve", "dependent"}, false, nil, nil)
				for _, cause := range tc.causes {
					if !errors.Is(outcome.err, cause) {
						t.Fatalf("step evidence lost cause %v: %v", cause, outcome.err)
					}
				}
			}
			if err := store.Save(ctx, saved); err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenSQLite(store.Dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reopened.Close() })
			e.Store = reopened
			if err := reopened.Recover(ctx); err != nil {
				t.Fatal(err)
			}
			resumed, resumeErr := e.Resume(ctx, run.ID, nil, true)
			assertOutcome(resumed, resumeErr)
			if runner.calls.Load() != 2 {
				t.Fatalf("replayed participant failure: %d", runner.calls.Load())
			}
		})
	}
}
