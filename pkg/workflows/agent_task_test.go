package workflows

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/process"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

func TestNativeAgentTaskRejectsSecretsBeforeRetainingDispatch(t *testing.T) {
	const secret = "private-native-input-token"
	e, s, f := agentTaskFixture(t, `jobs:
  review:
    steps:
      - id: review
        uses: agent/run
        with:
          agent: reviewer.yaml
          prompt: Review the task.
          input: {credential: '${{ secrets.token }}'}
`, func(SessionRequest) (map[string]any, error) {
		return nil, errors.New("secret-bearing task reached the provider")
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	run, err := e.Run(ctx, RunRequest{Ref: "workflows/main.yml", Secrets: map[string]string{"token": secret}})
	if err == nil || !strings.Contains(err.Error(), "credential references") {
		t.Fatalf("expected input rejection, got %v", err)
	}
	attempts, err := s.Attempts(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(attempts)
	if err != nil || strings.Contains(string(data), secret) {
		t.Fatalf("secret retained in attempt journal: %s (%v)", data, err)
	}
	for _, attempt := range attempts {
		if attempt.AgentTask != nil {
			t.Fatal("rejected input retained a dispatch intent")
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) != 0 {
		t.Fatal("rejected input dispatched work")
	}
}

func TestNativeAgentObservedFailureRequiresExactProviderError(t *testing.T) {
	for _, checklist := range []string{"", ", checklist: {max-retries: 0, stages: [verify]}"} {
		t.Run(fmt.Sprint(checklist != ""), func(t *testing.T) { testNativeObservedFailure(t, checklist) })
	}
}

func testNativeObservedFailure(t *testing.T, checklist string) {
	e, _, _ := agentTaskFixture(t, fmt.Sprintf(`jobs:
  review:
    steps:
      - id: review
        uses: agent/run
        with: {agent: reviewer.yaml, prompt: Review%s}
`, checklist), func(SessionRequest) (map[string]any, error) {
		return map[string]any{"text": "retained partial work"}, fmt.Errorf("%w: ordinary provider rejection", ErrProviderFailure)
	})
	run, err := e.Run(context.Background(), RunRequest{Ref: "workflows/main.yml"})
	if err == nil {
		t.Fatal("failed provider turn became success")
	}
	result := run.Jobs["review"].Steps["review"]
	ec := expressionContext{RunID: run.ID}
	step := Step{Uses: "agent/run"}
	if checklist != "" {
		step.With = map[string]any{"checklist": true}
	}
	if !e.observedNativeTaskFailure(context.Background(), step, result, ec) {
		t.Fatal("exact observed provider failure was not eligible for explicit continuation")
	}
	changed := result
	changed.Error = "unrelated controller guard failure"
	if e.observedNativeTaskFailure(context.Background(), step, changed, ec) {
		t.Fatal("provider receipt authorized an unrelated guard failure")
	}
	changed = result
	changed.Lifecycle = &StepLifecycle{Handlers: map[string][]StepExecution{"finally": {{Status: RunStatusFailed}}}}
	if e.observedNativeTaskFailure(context.Background(), step, changed, ec) {
		t.Fatal("provider receipt hid a finalizer failure")
	}
}

func TestNativeAgentStaleOwnerCannotEnqueueOrReadSendReceipt(t *testing.T) {
	m, request := waitFixture(t)
	ctx := fenceContext(context.Background(), &Run{ID: request.RunID, Owner: "previous-owner", Generation: 1})
	if _, err := m.Store.db.Exec("UPDATE runs SET owner=? WHERE id=?", "replacement-owner", request.RunID); err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"request", "stale-new-request"} {
		if _, err := m.Send(ctx, request.RunID, request.WorkerID, operation, "first"); !errors.Is(err, ErrActionIntegrity) {
			t.Fatal("stale task owner used the mailbox", operation, err)
		}
	}
	messages, err := m.Messages(context.Background(), request.RunID, request.WorkerID)
	if err != nil || len(messages) != 1 {
		t.Fatal("stale owner enqueued work", messages, err)
	}
}

type nativeTaskFixture struct {
	mu       sync.Mutex
	requests []SessionRequest
	respond  func(SessionRequest) (map[string]any, error)
}

func (f *nativeTaskFixture) AdmitNativeTask(d *AgentDefinition) (*AgentDefinition, error) {
	copy := *d
	return &copy, nil
}
func (f *nativeTaskFixture) Capabilities(string) (ProviderCapabilities, error) {
	return ProviderCapabilities{Sessions: true, Resume: true}, nil
}
func (f *nativeTaskFixture) RunAgent(context.Context, AgentRequest) (map[string]any, error) {
	return nil, fmt.Errorf("must use durable session")
}
func (f *nativeTaskFixture) RunTurn(ctx context.Context, req SessionRequest, emit func(ProviderEvent)) (SessionResult, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.mu.Unlock()
	session := req.SessionID
	if req.RepairOnly {
		session = "repair-" + req.InvocationID
	} else if session == "" {
		session = "session-" + req.ParentWorkerID
	}
	emit(ProviderEvent{Type: "session", SessionID: session})
	out, err := f.respond(req)
	return SessionResult{SessionID: session, Status: RunStatusSucceeded, Outputs: out}, err
}
func agentTaskFixture(t *testing.T, source string, respond func(SessionRequest) (map[string]any, error)) (*Executor, *SQLiteStore, *nativeTaskFixture) {
	t.Helper()
	f := &nativeTaskFixture{respond: respond}
	e, s := durableExecutor(t, source, f)
	if err := os.WriteFile(filepath.Join(e.WorkspaceDir, "workflows", "reviewer.yaml"), []byte("name: 'reviewer'\ndescription: 'Review changes'\ninstructions: 'Review admitted changes.'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	e.Slots = make(chan struct{}, 1)
	e.Capacity = &Capacity{Slots: e.Slots}
	m := &WorkerManager{Store: s, Slots: e.Slots, Capacity: e.Capacity, Factory: func(context.Context, string, string, []string) (SessionRunner, []string, map[string]string, error) {
		return f, nil, nil, nil
	}}
	if err := m.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.Workers = m
	e.BeforeFinalize = m.StopRun
	serveWorkers(t, m)
	return e, s, f
}
func TestNativeAgentTaskIdentityContinuationAndIndependentAgent(t *testing.T) {
	e, _, f := agentTaskFixture(t, `jobs:
  review:
    steps:
      - id: first
        uses: agent/run
        with: {agent: reviewer.yaml, prompt: first, input: {number: 9007199254740993, flag: true}}
      - id: followup
        uses: agent/run
        with: {agent: '${{ steps.first.outputs.agent }}', prompt: next}
      - id: independent
        uses: agent/run
        with: {agent: reviewer.yaml, prompt: independent}
`, func(req SessionRequest) (map[string]any, error) {
		return map[string]any{"text": req.Prompt, "session_id": "private-provider-session"}, nil
	})
	run, err := e.Run(context.Background(), RunRequest{Ref: "workflows/main.yml"})
	if err != nil {
		t.Fatal(err)
	}
	steps := run.Jobs["review"].Steps
	for _, step := range steps {
		if _, exposed := step.Outputs["session_id"]; exposed {
			t.Fatal("task exposed its provider session identity")
		}
	}
	if steps["first"].Outputs["agent"] != steps["followup"].Outputs["agent"] || steps["first"].Outputs["agent"] == steps["independent"].Outputs["agent"] {
		t.Fatal(steps)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) != 3 || f.requests[0].SessionID != "" || f.requests[1].SessionID == "" || f.requests[0].ParentWorkerID != f.requests[1].ParentWorkerID || f.requests[2].SessionID != "" {
		t.Fatal(f.requests)
	}
	if f.requests[0].Definition.DeveloperInstructions != "Review admitted changes." {
		t.Fatal(f.requests[0])
	}
}

func TestNativeAgentRepairPreservesWorkerSessionAndChargesTurns(t *testing.T) {
	e, _, fixture := agentTaskFixture(t, `jobs:
  review:
    steps:
      - id: first
        uses: agent/run
        with:
          agent: reviewer.yaml
          prompt: first
          turns: 4
          output: {format: json, repair-attempts: 1, schema: {type: object, required: [ok], properties: {ok: {type: boolean}}}}
      - id: followup
        uses: agent/run
        with: {agent: '${{ steps.first.outputs.agent }}', prompt: next}
`, func(req SessionRequest) (map[string]any, error) {
		if !req.RepairOnly && strings.HasPrefix(req.Prompt, "first") {
			return map[string]any{"text": `{"ok":"invalid"}`}, nil
		}
		return map[string]any{"text": `{"ok":true}`}, nil
	})
	run, err := e.Run(context.Background(), RunRequest{Ref: "workflows/main.yml"})
	if err != nil {
		t.Fatal(err)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	requests := fixture.requests
	if len(requests) != 3 || !requests[1].RepairOnly || requests[1].SessionID != "" || requests[2].SessionID != "session-"+requests[0].ParentWorkerID {
		t.Fatalf("repair changed worker continuation: %+v", requests)
	}
	workers, err := e.Workers.List(context.Background(), run.ID)
	if err != nil || len(workers) != 1 || workers[0].Remaining != 1 || workers[0].SessionID != requests[2].SessionID {
		t.Fatalf("repair changed session or turn accounting: %+v %v", workers, err)
	}
}
func TestNativeAgentTaskDefinitionSnapshotAndHooks(t *testing.T) {
	e, s, f := agentTaskFixture(t, `jobs:
  review:
    steps:
      - id: review
        uses: agent/run
        with:
          agent: reviewer.yaml
          prompt: first
          output: {format: json, repair-attempts: 0, schema: {type: object, required: [complete, count], properties: {complete: {type: boolean}, count: {type: integer}}}}
        onResult:
          - id: verify
            argv: [python3, -c, 'import json,sys; e=json.load(sys.stdin); assert e["type"]=="onResult"; assert e["result"]["count"]==9007199254740993; print(json.dumps({"complete": True, "feedback": {"number": e["result"]["count"]}}))']
        onComplete:
          - {id: accept, argv: [python3, -c, 'import json,sys; e=json.load(sys.stdin); assert e["source"]["trigger"]=="original"; print("accepted")']}
        finally:
          - {id: finalize, argv: [true]}
`, func(req SessionRequest) (map[string]any, error) {
		return map[string]any{"text": `{"complete":true,"count":9007199254740993}`}, nil
	})
	prepared, err := e.Prepare(context.Background(), RunRequest{Ref: "workflows/main.yml", Event: map[string]any{"trigger": "original"}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(e.WorkspaceDir, "workflows", "reviewer.yaml"), []byte("invalid = true"), 0600); err != nil {
		t.Fatal(err)
	}
	// Run admitted snapshot through the same queued owner entry used by controllers.
	run, err := e.Resume(context.Background(), prepared.ID, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	result := run.Jobs["review"].Steps["review"]
	if result.Outputs["complete"] != true || len(result.Lifecycle.Handlers["onComplete"]) != 1 {
		t.Fatalf("%+v", result)
	}
	verdict := result.Lifecycle.Verification.(map[string]any)
	number := verdict["feedback"].(map[string]any)["number"]
	if fmt.Sprint(number) != "9007199254740993" {
		t.Fatal(number)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) != 1 || f.requests[0].Definition.DeveloperInstructions != "Review admitted changes." {
		t.Fatal(f.requests)
	}
	attempts, err := s.Attempts(context.Background(), run.ID)
	if err != nil || len(attempts) != 4 {
		t.Fatal(attempts, err)
	}
}
func TestNativeAgentTaskIncompleteAndBoundedFollowup(t *testing.T) {
	for _, followup := range []bool{false, true} {
		t.Run(fmt.Sprint(followup), func(t *testing.T) {
			extra := "          - {argv: [true]}\n"
			if followup {
				extra = "          - uses: agent/run\n            with: {agent: '${{ event.agent }}', prompt: finish}\n"
			}
			e, _, f := agentTaskFixture(t, `jobs:
  review:
    steps:
      - id: review
        uses: agent/run
        with: {agent: reviewer.yaml, prompt: first, output: {format: json, repair-attempts: 0, schema: {type: object, required: [complete], properties: {complete: {type: boolean}}}}}
        onResult:
          - argv: [python3, -c, 'import json,sys; json.load(sys.stdin); print("{\"complete\":true}")']
        onIncomplete:
`+extra, func(req SessionRequest) (map[string]any, error) {
				return map[string]any{"text": fmt.Sprintf(`{"complete":%t}`, strings.HasPrefix(req.Prompt, "finish"))}, nil
			})
			run, err := e.Run(context.Background(), RunRequest{Ref: "workflows/main.yml"})
			if err != nil {
				t.Fatal(err)
			}
			result := run.Jobs["review"].Steps["review"]
			if result.Outputs["complete"] != followup {
				t.Fatal(result)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			want := 1
			if followup {
				want = 2
			}
			if len(f.requests) != want {
				t.Fatal(f.requests)
			}
		})
	}
}
func TestNativeAgentDefinitionLoading(t *testing.T) {
	dir := t.TempDir()
	if _, err := LoadAgentDefinition(dir); err == nil {
		t.Fatal("empty directory accepted")
	}
	valid := "name: 'review'\ndescription: 'Review'\ninstructions: 'Review changes.'\nmodel: 'configured-model'\nreasoning-effort: 'high'\n"
	path := filepath.Join(dir, "review.yaml")
	if err := os.WriteFile(path, []byte(valid), 0600); err != nil {
		t.Fatal(err)
	}
	d, err := LoadAgentDefinition(dir)
	if err != nil || d.Bytes != valid || d.Model != "configured-model" {
		t.Fatal(d, err)
	}
	if err = os.WriteFile(filepath.Join(dir, "second.yaml"), []byte(valid), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = LoadAgentDefinition(dir); err == nil {
		t.Fatal("ambiguous directory accepted")
	}
	for _, field := range []string{"sandbox_mode: 'danger-full-access'", "approval_policy: 'never'", "mcp_servers: {}", "tools: ['shell']"} {
		if err = os.WriteFile(path, []byte(valid+field+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err = LoadAgentDefinition(path); err == nil || !strings.Contains(err.Error(), "unsupported") {
			t.Fatal(field, err)
		}
	}
}

func TestNativeAgentTaskRecoveryAndReportingFailures(t *testing.T) {
	for _, scenario := range []string{"invalid", "verifier", "finalizer"} {
		t.Run(scenario, func(t *testing.T) {
			verifier := "          - argv: [python3, -c, 'print(\"{\\\"complete\\\":true}\")']\n"
			finalizer := "          - {argv: [true]}\n"
			if scenario == "verifier" {
				verifier = "          - argv: [python3, -c, 'import json,sys; e=json.load(sys.stdin); print(\"invalid\" if e[\"result\"].get(\"original\") else \"{\\\"complete\\\":true}\")']\n"
			}
			if scenario == "finalizer" {
				finalizer = "          - {argv: [false]}\n"
			}
			source := `jobs:
  review:
    steps:
      - id: review
        uses: agent/run
        with: {agent: reviewer.yaml, prompt: first, output: {format: json, repair-attempts: 0, schema: {type: object, required: [complete], properties: {complete: {type: boolean}}}}}
        onResult:
` + verifier + `        onError:
          - uses: agent/run
            with: {agent: reviewer.yaml, prompt: recover, output: {format: json, repair-attempts: 0, schema: {type: object, required: [complete], properties: {complete: {type: boolean}}}}}
        onFailure:
          - {argv: [true]}
        finally:
` + finalizer
			e, _, f := agentTaskFixture(t, source, func(req SessionRequest) (map[string]any, error) {
				if strings.HasPrefix(req.Prompt, "recover") {
					return map[string]any{"text": `{"complete":true}`}, nil
				}
				if scenario == "invalid" {
					return map[string]any{"text": "not json"}, nil
				}
				return map[string]any{"text": `{"complete":true,"original":true}`}, nil
			})
			run, err := e.Run(context.Background(), RunRequest{Ref: "workflows/main.yml"})
			result := run.Jobs["review"].Steps["review"]
			if scenario == "finalizer" {
				if err == nil || result.Status == RunStatusSucceeded {
					t.Fatal("finalizer failure was swallowed", result)
				}
			} else {
				if err != nil || result.Outputs["complete"] != true || result.Lifecycle.OriginalError == "" {
					t.Fatal(result, err)
				}
				if result.Lifecycle.Agent != "" && result.Outputs["agent"] != result.Lifecycle.Agent {
					t.Fatal("fallback replaced the owner's original agent reference", result)
				}
				if len(result.Lifecycle.Handlers["onFailure"]) != 0 || len(result.Lifecycle.Handlers["onError"]) != 1 {
					t.Fatal(result.Lifecycle)
				}
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			want := 2
			if scenario == "finalizer" {
				want = 1
			}
			if len(f.requests) != want {
				t.Fatal(f.requests)
			}
		})
	}
}

func TestNativeAgentTaskProviderFailureRecoveryAcknowledgesOriginal(t *testing.T) {
	e, _, _ := agentTaskFixture(t, `jobs:
  review:
    steps:
      - id: review
        uses: agent/run
        with: {agent: reviewer.yaml, prompt: first}
        onError:
          - uses: agent/run
            with: {agent: reviewer.yaml, prompt: recover}
`, func(req SessionRequest) (map[string]any, error) {
		if req.Prompt == "first" {
			return map[string]any{"text": "original failure"}, ErrProviderFailure
		}
		return map[string]any{"text": "recovered"}, nil
	})
	run, err := e.Run(context.Background(), RunRequest{Ref: "workflows/main.yml"})
	if err != nil {
		t.Fatal(err)
	}
	result := run.Jobs["review"].Steps["review"]
	if result.Outputs["text"] != "recovered" || result.Lifecycle.OriginalClass != "provider_failure" {
		t.Fatal(result)
	}
	workers, err := e.Workers.List(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	acknowledged := false
	for _, worker := range workers {
		messages, err := e.Workers.Messages(context.Background(), run.ID, worker.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, message := range messages {
			if message.Status == RunStatusFailed {
				acknowledged = message.FailureAcknowledgement != nil
			}
		}
	}
	if !acknowledged {
		t.Fatal("original native failure was not dispositioned")
	}
}

func TestNativeAgentStaleProducerCannotCommitCompletion(t *testing.T) {
	ctx := context.Background()
	manager, runID := workerFixture(t, &fakeSession{})
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseProducer := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseProducer()
	runner := &nativeTaskFixture{respond: func(SessionRequest) (map[string]any, error) {
		close(entered)
		<-release
		return map[string]any{"text": "stale result"}, nil
	}}
	manager.Factory = func(context.Context, string, string, []string) (SessionRunner, []string, map[string]string, error) {
		return runner, nil, nil, nil
	}
	definition := &AgentDefinition{Name: "fixture", Description: "Fixture", DeveloperInstructions: "Run fixture."}
	worker, err := manager.Spawn(ctx, WorkerSpec{RunID: runID, Role: "codex", Definition: definition})
	if err != nil {
		t.Fatal(err)
	}
	message, err := manager.sendTask(ctx, runID, worker.ID, "stale-producer", AgentRequest{Prompt: "test", Definition: definition})
	if err != nil {
		t.Fatal(err)
	}
	stop := serveWorkers(t, manager)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("producer did not start")
	}
	if _, err = manager.Store.db.Exec("UPDATE runs SET owner='successor',generation=generation+1 WHERE id=?", runID); err != nil {
		t.Fatal(err)
	}
	releaseProducer()
	// Stop joins the provider; the old owner must leave its unresolved evidence.
	stop()
	joined := make(chan struct{})
	go func() { manager.wg.Wait(); close(joined) }()
	select {
	case <-joined:
	case <-time.After(5 * time.Second):
		t.Fatal("producer did not finish")
	}
	retained, err := manager.taskMessage(ctx, worker.ID, message.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if retained.Status != RunStatusRunning || retained.Result.Outputs != nil || !retained.FinishedAt.IsZero() {
		t.Fatalf("stale completion crossed owner fence: %+v", retained)
	}
}

func TestNativeTaskLostCompletionReusesAuthoritativeTurn(t *testing.T) {
	e, store, fixture := agentTaskFixture(t, `jobs:
  task:
    steps:
      - id: task
        uses: agent/run
        with: {agent: reviewer.yaml, prompt: work, turns: 2}
`, func(SessionRequest) (map[string]any, error) { return map[string]any{"text": "original"}, nil })
	e.Store = &blockCompletionFault{SQLiteStore: store, failID: "task"}
	run, err := e.Run(context.Background(), RunRequest{Ref: "workflows/main.yml"})
	if err == nil || run == nil {
		t.Fatal("completion fault not exercised", run, err)
	}
	e.Store = store
	resumed, err := e.Resume(context.Background(), run.ID, nil, true)
	if err != nil || resumed.Status != RunStatusSucceeded {
		t.Fatal(resumed, err)
	}
	workers, loadErr := e.Workers.List(context.Background(), run.ID)
	if loadErr != nil || len(workers) != 1 || workers[0].TaskTurns != 2 || workers[0].Remaining != 1 {
		t.Fatal("resume changed original task allowance", workers, loadErr)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if len(fixture.requests) != 1 || resumed.Jobs["task"].Steps["task"].Outputs["text"] != "original" {
		t.Fatal("durable receipt duplicated provider work", fixture.requests, resumed)
	}
}

func TestNativeAgentAIVerificationRejectsDeclaredCompletion(t *testing.T) {
	e, _, fixture := agentTaskFixture(t, `jobs:
  task:
    steps:
      - id: task
        uses: agent/run
        with: {agent: reviewer.yaml, prompt: work, output: {format: json, repair-attempts: 0, schema: {type: object, required: [complete], properties: {complete: {type: boolean}}}}}
        onResult:
          - id: verifier
            uses: agent/run
            with: {agent: reviewer.yaml, prompt: verify}
        onComplete:
          - argv: [false]
        onIncomplete:
          - argv: [python3, -c, 'import json,sys; e=json.load(sys.stdin); assert e["result"]["complete"] is True; assert e["verification"]["complete"] is False; assert e["source"]["flag"] is False']
`, func(req SessionRequest) (map[string]any, error) {
		if strings.HasPrefix(req.Prompt, "verify") {
			event, ok := req.Input.(map[string]any)
			if !ok || event["type"] != "onResult" {
				return nil, fmt.Errorf("AI verifier lost typed event: %v", req.Input)
			}
			return map[string]any{"text": `{"complete":false,"feedback":{"number":9007199254740993}}`}, nil
		}
		return map[string]any{"text": `{"complete":true}`}, nil
	})
	run, err := e.Run(context.Background(), RunRequest{Ref: "workflows/main.yml", Event: map[string]any{"flag": false}})
	if err != nil {
		t.Fatal(err)
	}
	result := run.Jobs["task"].Steps["task"]
	if result.Outputs["complete"] != false || len(result.Lifecycle.Handlers["onComplete"]) != 0 || len(result.Lifecycle.Verifications) != 1 {
		t.Fatal(result)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if len(fixture.requests) != 2 || fixture.requests[0].ParentWorkerID == fixture.requests[1].ParentWorkerID {
		t.Fatal("verifier did not own an independent agent", fixture.requests)
	}
}

func (f *nativeTaskFixture) UsageProvider(_ string, model string) (string, string) {
	return "codex-app-server", model
}

func TestNativeTaskUsageRetainsExplicitModelWithoutUsageEvents(t *testing.T) {
	e, store, _ := agentTaskFixture(t, `jobs:
  task:
    steps:
      - uses: agent/run
        with: {agent: reviewer.yaml, model: explicit-model, prompt: work}
`, func(req SessionRequest) (map[string]any, error) {
		if req.Model != "explicit-model" {
			t.Errorf("request model: %q", req.Model)
		}
		return map[string]any{"text": "done"}, nil
	})
	path := filepath.Join(e.WorkspaceDir, "workflows", "reviewer.yaml")
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := file.WriteString("model: 'definition-model'\n")
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		t.Fatal(writeErr, closeErr)
	}
	run, err := e.Run(context.Background(), RunRequest{Ref: "workflows/main.yml"})
	if err != nil {
		t.Fatal(err)
	}
	report, err := store.Usage(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Invocations) != 1 || report.Invocations[0].Model != "explicit-model" {
		t.Fatalf("model attribution: %+v", report.Invocations)
	}
}

type delayedTaskSession struct {
	*nativeTaskFixture
	entered, canceled, release chan struct{}
	joined                     atomic.Bool
}

func (s *delayedTaskSession) RunTurn(ctx context.Context, req SessionRequest, emit func(ProviderEvent)) (SessionResult, error) {
	emit(ProviderEvent{Type: "session", SessionID: "delayed-session"})
	close(s.entered)
	<-ctx.Done()
	close(s.canceled)
	<-s.release
	s.joined.Store(true)
	return SessionResult{SessionID: "delayed-session", Status: RunStatusCanceled}, ctx.Err()
}

func TestNativeTaskWaitTimeoutJoinsProviderBeforeFinally(t *testing.T) {
	e, store, fixture := agentTaskFixture(t, `jobs:
  task:
    steps:
      - id: task
        uses: agent/run
        with: {agent: reviewer.yaml, prompt: work}
        finally:
          - argv: [cleanup]
`, func(SessionRequest) (map[string]any, error) { return nil, errors.New("unexpected fixture turn") })
	session := &delayedTaskSession{nativeTaskFixture: fixture, entered: make(chan struct{}), canceled: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(session.release) }) }
	defer release()
	e.Workers.Factory = func(context.Context, string, string, []string) (SessionRunner, []string, map[string]string, error) {
		return session, nil, nil, nil
	}
	handler := make(chan struct{})
	e.Boundary = &scriptedCommandBoundary{run: func(context.Context, CommandRequest) (map[string]any, error) {
		close(handler)
		if !session.joined.Load() {
			return nil, errors.New("finally overtook active provider")
		}
		return map[string]any{"stdout": "cleanup"}, nil
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := e.Run(ctx, RunRequest{Ref: "workflows/main.yml"}); done <- err }()
	select {
	case <-session.entered:
	case err := <-done:
		t.Fatal("workflow stopped before provider", err)
	case <-ctx.Done():
		t.Fatal("provider did not start")
	}
	// Move only the retained wait deadline: the provider context is still live,
	// as when capacity queuing consumed most of the original task wait budget.
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		var run, operation string
		var raw []byte
		err := store.db.QueryRow("SELECT run_id,operation_id,record FROM worker_waits LIMIT 1").Scan(&run, &operation, &raw)
		if err == nil {
			var wait workerWait
			if err = json.Unmarshal(raw, &wait); err != nil {
				t.Fatal(err)
			}
			wait.Deadline = time.Now().Add(-time.Second)
			raw, _ = json.Marshal(wait)
			if _, err = store.db.Exec("UPDATE worker_waits SET record=? WHERE run_id=? AND operation_id=?", raw, run, operation); err != nil {
				t.Fatal(err)
			}
			e.Workers.notifyWaiters()
			break
		}
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("wait did not register")
		}
	}
	select {
	case <-session.canceled:
	case <-ctx.Done():
		t.Fatal("wait timeout did not cancel provider")
	}
	select {
	case <-handler:
		t.Error("finally ran before provider joined")
	default:
	}
	release()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("original wait timeout was not retained", err)
		}
	case <-ctx.Done():
		t.Fatal("workflow did not finish")
	}
	select {
	case <-handler:
	default:
		t.Fatal("finally did not run after provider joined")
	}
}

func TestNativeSessionReopenScopesCleanupToItsOwnMessages(t *testing.T) {
	for _, scenario := range []string{"healthy-sibling", "own-tool", "own-invocation", "unbound-invocation"} {
		t.Run(scenario, func(t *testing.T) {
			m, req := waitFixture(t)
			ctx := context.Background()
			worker, err := m.Get(ctx, req.RunID, req.WorkerID)
			if err != nil {
				t.Fatal(err)
			}
			worker.Status = "closed"
			worker.SessionID = "original"
			worker.Remaining = 2
			worker.Definition = &AgentDefinition{Name: "fixture", Description: "fixture", DeveloperInstructions: "fixture"}
			if err = m.saveWorker(ctx, worker); err != nil {
				t.Fatal(err)
			}
			messages, err := m.Messages(ctx, req.RunID, req.WorkerID)
			if err != nil {
				t.Fatal(err)
			}
			message := messages[0]
			message.Status = RunStatusFailed
			raw, _ := json.Marshal(message)
			if _, err = m.Store.db.Exec("UPDATE messages SET status=?,record=? WHERE id=?", message.Status, raw, message.ID); err != nil {
				t.Fatal(err)
			}
			sibling, err := m.Spawn(ctx, WorkerSpec{RunID: req.RunID, Role: "parallel"})
			if err != nil {
				t.Fatal(err)
			}
			other, err := m.Send(ctx, req.RunID, sibling.ID, "parallel", "work")
			if err != nil {
				t.Fatal(err)
			}
			origin, _, err := m.Store.Load(ctx, req.RunID)
			if err != nil {
				t.Fatal(err)
			}
			logical := other.ID
			if scenario == "own-invocation" {
				logical = message.ID
			}
			if scenario == "unbound-invocation" {
				logical = ""
			}
			record := runtimeexec.Record{ID: "live-invocation", RunID: req.RunID, Owner: origin.Owner, Generation: origin.Generation, LogicalID: logical, State: "running"}
			if err = m.Store.AdmitInvocation(ctx, record); err != nil {
				t.Fatal(err)
			}
			logical = other.ID
			if scenario == "own-tool" {
				logical = message.ID
			}
			call := ToolCallRecord{RunID: req.RunID, Generation: origin.Generation, InvocationID: logical, CallID: "live-tool", Server: "fixture", Tool: "work", Status: "dispatched"}
			raw, _ = json.Marshal(call)
			if _, err = m.Store.db.Exec("INSERT INTO tool_calls VALUES(?,?,?,?,?,?,?,?,?)", call.RunID, call.Generation, call.InvocationID, call.CallID, call.Server, call.Tool, "fingerprint", call.Status, raw); err != nil {
				t.Fatal(err)
			}
			err = m.reopenAgentTask(ctx, req.RunID, worker.ID, worker.Role)
			switch scenario {
			case "healthy-sibling":
				if err != nil {
					t.Fatalf("parallel producer blocked settled session: %v", err)
				}
			case "own-tool":
				if !errors.Is(err, ErrUncertainTool) {
					t.Fatal("unsettled own tool allowed", err)
				}
			case "own-invocation", "unbound-invocation":
				if !errors.Is(err, process.ErrCleanup) {
					t.Fatal("unsettled own producer allowed", err)
				}
			}
		})
	}
}
