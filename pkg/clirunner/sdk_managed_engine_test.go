package clirunner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

type sdkManagedEngineFixture struct {
	runner   *Runner
	pool     *workflows.Capacity
	children atomic.Int32
}

func (f *sdkManagedEngineFixture) Capabilities(string) (workflows.ProviderCapabilities, error) {
	return workflows.ProviderCapabilities{Sessions: true, Resume: true, Interrupt: true, ManagedPolicy: true}, nil
}
func (f *sdkManagedEngineFixture) UsageProvider(role, model string) (string, string) {
	if role == "child" {
		return "fixture", model
	}
	return f.runner.UsageProvider(role, model)
}
func (f *sdkManagedEngineFixture) ToolPolicy(role string) ([]workflows.ToolGrant, []workflows.ToolDefinition) {
	if role == "child" || role == "empty" {
		return []workflows.ToolGrant{}, nil
	}
	return []workflows.ToolGrant{{Server: "engine", Tool: "worker_spawn"}, {Server: "engine", Tool: "worker_wait"}}, workflows.EngineTools()
}
func (f *sdkManagedEngineFixture) RunTurn(ctx context.Context, req workflows.SessionRequest, emit func(workflows.ProviderEvent)) (workflows.SessionResult, error) {
	if req.AgentID == "child" {
		if f.pool.Suspended() != 1 {
			return workflows.SessionResult{}, fmt.Errorf("SDK child lacked attested parent suspension")
		}
		f.children.Add(1)
		sid := "child-" + req.ParentWorkerID
		if emit != nil {
			emit(workflows.ProviderEvent{Type: "session", SessionID: sid})
		}
		return workflows.SessionResult{Status: workflows.RunStatusSucceeded, SessionID: sid, Outputs: map[string]any{"text": "CHILD_JOINED", "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}}}, nil
	}
	return managedFixtureRunTurn(ctx, f.runner, req, emit)
}
func TestSDKManagedProductionEngineModelSelectors(t *testing.T) {
	for _, selector := range []string{"sonnet", "opus", "haiku", ""} {
		t.Run("selector-"+selector, func(t *testing.T) { testSDKManagedEngine(t, "model:"+selector) })
	}
}
func TestSDKManagedProductionEngineCapacityOne(t *testing.T) { testSDKManagedEngine(t, "capacity") }
func TestSDKManagedProductionEngineControls(t *testing.T) {
	for _, mode := range []string{"known-denial-continuation", "known-denial-wrong-type", "known-denial-unknown-argument", "unknown-after-batch", "known-response-then-rejected-request"} {
		t.Run(mode, func(t *testing.T) { testSDKManagedEngine(t, mode) })
	}
}
func testSDKManagedEngine(t *testing.T, mode string) {
	if os.Getenv("AGENT_WORKFLOW_SDK_TEST") != "1" {
		t.Skip("locked SDK/local fake gateway only")
	}
	root := t.TempDir()
	evidence := newManagedNativeEvidence(t, root)
	store, err := workflows.OpenSQLite(filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	run := &workflows.Run{ID: "sdk-managed-capacity", Version: 1, Status: workflows.RunStatusQueued, Jobs: map[string]workflows.JobExecution{}}
	if err = store.Admit(t.Context(), run, workflows.Snapshot{Version: 1}); err != nil {
		t.Fatal(err)
	}
	run.Status = workflows.RunStatusRunning
	if err = store.Claim(t.Context(), run, workflows.RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	spawn := "mcp__broker__" + workflows.ToolWireName(workflows.ToolDefinition{Server: "engine", Name: "worker_spawn"})
	wait := "mcp__broker__" + workflows.ToolWireName(workflows.ToolDefinition{Server: "engine", Name: "worker_wait"})
	var requests atomic.Int32
	var manager *workflows.WorkerManager
	var initialDispatch, childrenReady atomic.Bool
	gateway := httptest.NewServer(evidence.handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/messages") {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"input_tokens":16,"data":[],"has_more":false}`)
			return
		}
		var body map[string]any
		if e := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&body); e != nil {
			t.Error(e)
			w.WriteHeader(400)
			return
		}
		stage := requests.Add(1)
		if mode == "known-response-then-rejected-request" {
			raw, _ := json.Marshal(map[string]any{"stage": stage, "headers": r.Header, "body": body})
			t.Logf("HTTP400 original request: %s", raw)
		}
		model, _ := body["model"].(string)
		w = skillChildSDKWriter{ResponseWriter: w, id: fmt.Sprint("sdk-engine-response-", stage)}
		call := func(id, name string, args map[string]any) map[string]any {
			return map[string]any{"type": "tool_use", "id": id, "name": name, "input": args}
		}
		if strings.HasPrefix(mode, "known-denial") {
			if stage == 1 {
				arguments := map[string]any{"turns": 1}
				if mode == "known-denial-wrong-type" {
					arguments = map[string]any{"role": "child", "turns": "one"}
				}
				if mode == "known-denial-unknown-argument" {
					arguments = map[string]any{"role": "child", "turns": 1, "surprise": true}
				}
				writeSDKMessage(w, model, []map[string]any{call("known-schema-denied", spawn, arguments)}, "tool_use")
			} else {
				writeSDKMessage(w, model, []map[string]any{{"type": "text", "text": "SDK_KNOWN_DENIAL_SETTLED"}}, "end_turn")
			}
			return
		}
		if mode == "known-response-then-rejected-request" && stage == 2 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"type":"error","error":{"type":"invalid_request_error","message":"Bounded fixture rejects next original request"}}`)
			return
		}
		if mode == "unknown-after-batch" && stage == 2 {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"unknown-original-response\",\"type\":\"message\",\"role\":\"assistant\",\"model\":%q,\"content\":[],\"usage\":{\"input_tokens\":16,\"output_tokens\":0}}}\n\n", model)
			return
		}
		switch stage {
		case 1:
			tools, _ := body["tools"].([]any)
			if len(tools) != 2 {
				t.Errorf("SDK exact broker catalog differs: %+v", tools)
			}
			writeSDKMessage(w, model, []map[string]any{call("spawn-a", spawn, map[string]any{"role": "child", "turns": 1, "prompt": "a"}), call("spawn-b", spawn, map[string]any{"role": "child", "turns": 1, "prompt": "b"})}, "tool_use")
		case 2:
			receipts, e := store.ToolCalls(t.Context(), run.ID, false)
			if e != nil {
				t.Error(e)
				return
			}
			var blocks []map[string]any
			history, _ := json.Marshal(body["messages"])
			for _, receipt := range receipts {
				if receipt.Tool != "worker_spawn" {
					continue
				}
				if receipt.Status != "completed" || !strings.Contains(string(history), receipt.CallID) {
					t.Errorf("SDK model resumed before original spawn result: %+v", receipt)
				}
				var result struct {
					Worker  workflows.Worker        `json:"worker"`
					Message workflows.WorkerMessage `json:"message"`
				}
				if e = json.Unmarshal(receipt.Result, &result); e != nil || result.Worker.ID == "" || result.Message.ID == "" {
					t.Errorf("invalid original spawn receipt %s", receipt.Result)
					return
				}
				if mode == "capacity" {
					messages, err := manager.Messages(r.Context(), run.ID, result.Worker.ID)
					if err != nil || len(messages) != 1 || messages[0].ID != result.Message.ID || messages[0].Status != workflows.RunStatusQueued {
						t.Errorf("SDK wait target was not pending: %+v %v", messages, err)
						return
					}
				}
				blocks = append(blocks, call("wait-"+receipt.CallID, wait, map[string]any{"worker_id": result.Worker.ID, "message_id": result.Message.ID}))
			}
			if len(blocks) != 2 {
				t.Errorf("SDK incomplete original spawn receipts %d", len(blocks))
			}
			writeSDKMessage(w, model, blocks, "tool_use")
		case 3:
			writeSDKMessage(w, model, []map[string]any{{"type": "text", "text": "SDK_PARENT_AND_CHILDREN_JOINED"}}, "end_turn")
		default:
			t.Errorf("unplanned SDK model attempt %d", stage)
			w.WriteHeader(400)
		}
	})))
	defer gateway.Close()
	defer evidence.finish(gateway.Close)
	bridge, e := filepath.Abs("../../bridge/claude/bridge.mjs")
	if e != nil {
		t.Fatal(e)
	}
	if mode == "known-response-then-rejected-request" {
		// Test-only transparent capture of the maintained production bridge's
		// exact frames; no model/request/permission behavior is replaced.
		trace := filepath.Join(root, "original-bridge-frames.jsonl")
		wrapper := filepath.Join(root, "capture.mjs")
		script := fmt.Sprintf(`import { appendFileSync } from 'node:fs';
const write = process.stdout.write.bind(process.stdout); let bytes=0;
process.stdout.write = (chunk, ...args) => { bytes+=Buffer.byteLength(chunk); if(bytes>16*1024*1024) throw new Error('owned capture bound'); appendFileSync(%q,chunk); return write(chunk,...args); };
await import(%q);`, trace, "file://"+bridge)
		if err := os.WriteFile(wrapper, []byte(script), 0600); err != nil {
			t.Fatal(err)
		}
		bridge = wrapper
		defer func() {
			raw, err := os.ReadFile(trace)
			t.Logf("HTTP400 original bridge frames (read=%v):\n%s", err, raw)
		}()
	}
	t.Setenv("SDK_ENGINE_FIXTURE_KEY", "fake-only")
	pool := &workflows.Capacity{Slots: make(chan struct{}, 1), MaxSuspended: 8}
	selector := "claude-sonnet-4-6"
	if strings.HasPrefix(mode, "model:") {
		selector = strings.TrimPrefix(mode, "model:")
	}
	fixture := &sdkManagedEngineFixture{pool: pool, runner: managedContainerFixtureRunner(&Runner{Workspace: root, Config: Config{Agents: map[string]Agent{"parent": {Provider: "claude-sdk", Bridge: bridge, Model: selector, Authentication: Authentication{Mode: "gateway", Endpoint: gateway.URL, CredentialEnv: "SDK_ENGINE_FIXTURE_KEY"}}}}})}
	manager = &workflows.WorkerManager{Store: store, Capacity: pool, Factory: func(ctx context.Context, _, role string, _ []string) (workflows.SessionRunner, []string, map[string]string, error) {
		if role == "child" {
			report, e := store.Usage(ctx, run.ID)
			if e == nil {
				evidence.usage(run.ID, report)
			}
			if e != nil || report.Summary.InputTokens == nil || *report.Summary.InputTokens < 16 {
				return nil, nil, nil, fmt.Errorf("SDK effect preceded durable usage: %+v %v", report, e)
			}
		}
		return fixture, []string{}, nil, nil
	}}
	if mode == "capacity" {
		// Allow the parent dispatch, then keep children queued through spawn.
		// Only an observed pending wait with released capacity opens the gate.
		manager.AdmissionReady = func(context.Context) error {
			if childrenReady.Load() || !initialDispatch.Swap(true) {
				return nil
			}
			return fmt.Errorf("SDK fixture holds child scheduling until pending wait")
		}
	}
	broker := &workflows.Broker{Store: store, Workers: manager}
	manager.BindTools = func(ctx context.Context, in workflows.ToolInvocation) (workflows.ToolBinding, error) {
		in.Catalog = workflows.EngineTools()
		return broker.Bind(ctx, in)
	}
	if err = manager.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	turns := 3
	if strings.HasPrefix(mode, "known-denial") {
		turns = 2
	}
	parent, err := manager.Spawn(t.Context(), workflows.WorkerSpec{RunID: run.ID, Role: "parent", Turns: turns})
	if err != nil {
		t.Fatal(err)
	}
	original, err := manager.Send(t.Context(), run.ID, parent.ID, "original", "Run two admitted child tasks")
	if err != nil {
		t.Fatal(err)
	}
	executionBudget := 30 * time.Second // Preserve the local single-lifecycle policy.
	if os.Getenv("AGENT_WORKFLOW_TEST_MANAGED_CONTAINER_IMAGE") != "" || strings.HasPrefix(mode, "known-denial") {
		executionBudget = 45 * time.Second
	}
	ctx, cancel := context.WithTimeout(t.Context(), executionBudget)
	defer cancel()
	serveCtx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { manager.Serve(serveCtx); close(done) }()
	defer func() { stop(); awaitManagedServe(t, done) }()
	var completed workflows.WorkerMessage
	for ctx.Err() == nil {
		if mode == "capacity" && !childrenReady.Load() {
			receipts, err := store.ToolCalls(ctx, run.ID, false)
			if err != nil {
				t.Fatal(err)
			}
			for _, receipt := range receipts {
				if receipt.InvocationID == original.ID && (receipt.CallID == "wait-spawn-a" || receipt.CallID == "wait-spawn-b") && receipt.Tool == "worker_wait" && receipt.Status == "dispatched" && pool.Suspended() == 1 {
					if fixture.children.Load() != 0 {
						t.Fatal("SDK children completed before the pending wait barrier")
					}
					childrenReady.Store(true)
				}
			}
		}
		messages, e := manager.Messages(ctx, run.ID, parent.ID)
		if e != nil {
			t.Fatal(e)
		}
		if len(messages) == 1 && messages[0].Status != workflows.RunStatusQueued && messages[0].Status != workflows.RunStatusRunning {
			completed = messages[0]
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := ctx.Err(); err != nil {
		t.Fatal("SDK original observation deadline", err)
	}
	cancel()
	ctx, cancel = context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if strings.HasPrefix(mode, "known-denial") {
		if completed.Status != workflows.RunStatusSucceeded || requests.Load() != 2 || fixture.children.Load() != 0 {
			t.Fatalf("known schema denial failed to settle: %+v API%d", completed, requests.Load())
		}
		// No active original remains: actually join before the baseline snapshot.
		stop()
		awaitManagedServe(t, done)
		evidence.observe("known-denial-before-continuation", store, run.ID)
		firstSession := completed.Result.SessionID
		cancel()
		ctx, cancel = context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()
		serveCtx, stop = context.WithCancel(t.Context())
		done = make(chan struct{})
		go func(ctx context.Context, joined chan struct{}) { manager.Serve(ctx); close(joined) }(serveCtx, done)
		next, err := manager.Send(ctx, run.ID, parent.ID, "continued-original", "Continue the same retained session")
		if err != nil {
			t.Fatal(err)
		}
		var continued workflows.WorkerMessage
		for ctx.Err() == nil {
			messages, e := manager.Messages(ctx, run.ID, parent.ID)
			if e != nil {
				t.Fatal(e)
			}
			for _, msg := range messages {
				if msg.ID == next.ID && msg.Status != workflows.RunStatusQueued && msg.Status != workflows.RunStatusRunning {
					continued = msg
				}
			}
			if continued.ID != "" {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		observationErr := ctx.Err()
		cancel()
		stop()
		awaitManagedServe(t, done)
		evidence.observe("known-denial-after-continuation", store, run.ID)
		if observationErr != nil {
			t.Fatal("SDK continuation observation deadline", observationErr)
		}
		ctx, cancel = context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		receipts, err := store.ToolCalls(ctx, run.ID, false)
		if err != nil || len(receipts) != 1 || receipts[0].Status != "denied" {
			t.Fatal("known denial receipt lost", receipts, err)
		}
		worker, err := manager.Get(ctx, run.ID, parent.ID)
		if err != nil || continued.Status != workflows.RunStatusSucceeded || continued.Result.SessionID != firstSession || worker.Remaining != 0 || requests.Load() != 3 {
			t.Fatalf("normal retained continuation failed: %+v %+v %v API%d", continued, worker, err, requests.Load())
		}
		report, err := store.Usage(ctx, run.ID)
		if err == nil {
			evidence.usage(run.ID, report)
		}
		if err != nil || !report.Summary.Complete || report.Summary.InputTokens == nil || *report.Summary.InputTokens != 48 || report.Summary.OutputTokens == nil || *report.Summary.OutputTokens != 15 {
			t.Fatal("known-denial continuation accounting", report, err)
		}
		t.Logf("known committed denied receipt + normal same-session continuation;0child/API3/Remaining0/48-15")
		return
	}
	if mode == "unknown-after-batch" || mode == "known-response-then-rejected-request" {
		if completed.Status == workflows.RunStatusSucceeded || requests.Load() != 2 || completed.UnsafeFailureClass != "integrity" {
			t.Fatalf("unknown original response escaped hold: %+v API%d", completed, requests.Load())
		}
		stop()
		awaitManagedServe(t, done)
		cancel()
		ctx, cancel = context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		receipts, err := store.ToolCalls(ctx, run.ID, false)
		if err != nil || len(receipts) != 2 {
			t.Fatal(receipts, err)
		}
		originalReceipts := make(map[string][]byte, 2)
		originalResults := make(map[string][]byte, 2)
		for _, r := range receipts {
			if r.Status != "completed" || r.RunID != run.ID || r.Generation != run.Generation || r.InvocationID != original.ID || r.Server != "engine" || r.Tool != "worker_spawn" || (r.CallID != "spawn-a" && r.CallID != "spawn-b") || r.ArgumentFingerprint == "" || len(r.Result) == 0 || originalReceipts[r.CallID] != nil {
				t.Fatal(r)
			}
			raw, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			originalReceipts[r.CallID] = raw
			originalResults[r.CallID] = append([]byte(nil), r.Result...)
		}
		oldOwner, oldGen := run.Owner, run.Generation
		evidence.observe("joined-before-reopen", store, run.ID)
		if err = store.Close(); err != nil {
			t.Fatal(err)
		}
		store, err = workflows.OpenSQLite(filepath.Join(root, "state"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		defer evidence.finish(gateway.Close)
		if err = store.Recover(ctx); err != nil {
			t.Fatal(err)
		}
		recoveredReceipts, err := store.ToolCalls(t.Context(), run.ID, false)
		if err != nil || len(recoveredReceipts) != len(originalReceipts) {
			t.Fatal("original SDK receipts lost during recovery", recoveredReceipts, err)
		}
		for _, receipt := range recoveredReceipts {
			before, ok := originalReceipts[receipt.CallID]
			after, err := json.Marshal(receipt)
			if err != nil || !ok || !bytes.Equal(before, after) {
				t.Fatalf("original SDK receipt changed during recovery: call=%s before_sha256=%x after_sha256=%x err=%v", receipt.CallID, sha256.Sum256(before), sha256.Sum256(after), err)
			}
			if !bytes.Equal(originalResults[receipt.CallID], receipt.Result) {
				t.Fatalf("original SDK raw result changed during recovery: call=%s before_sha256=%x after_sha256=%x", receipt.CallID, sha256.Sum256(originalResults[receipt.CallID]), sha256.Sum256(receipt.Result))
			}
			delete(originalResults, receipt.CallID)
			delete(originalReceipts, receipt.CallID)
		}
		if len(originalReceipts) != 0 || len(originalResults) != 0 {
			t.Fatal("original SDK receipt missing after recovery", originalReceipts)
		}
		resumed, e := store.QueueResume(ctx, run.ID, "same-original-sdk-unknown", true, 1)
		if e != nil {
			t.Fatal(e)
		}
		resumed.Status = workflows.RunStatusRunning
		if err = store.Claim(ctx, resumed, workflows.RunStatusQueued); err != nil {
			t.Fatal(err)
		}
		if resumed.Owner == oldOwner || resumed.Generation != oldGen+1 {
			t.Fatal("SDK owner fence did not advance", resumed)
		}
		recovered := &workflows.WorkerManager{Store: store, Capacity: &workflows.Capacity{Slots: make(chan struct{}, 1)}, Factory: manager.Factory}
		if err = recovered.Init(ctx); err != nil {
			t.Fatal(err)
		}
		if err = recovered.Resume(ctx, run.ID, parent.ID); err == nil {
			t.Fatal("new owner public Resume discarded unknown original SDK attempt")
		}
		if _, err = recovered.Send(ctx, run.ID, parent.ID, "new-after-loss", "must not run"); err == nil {
			t.Fatal("new owner granted replacement SDK work")
		}
		messages, err := recovered.Messages(ctx, run.ID, parent.ID)
		if err != nil || len(messages) != 1 || messages[0].ID != original.ID || !messages[0].StartedAt.Equal(completed.StartedAt) {
			t.Fatal(messages, err)
		}
		current, err := recovered.Get(ctx, run.ID, parent.ID)
		if err != nil || current.Remaining != 0 {
			t.Fatal(current, err)
		}
		report, err := store.Usage(ctx, run.ID)
		if err == nil {
			evidence.usage(run.ID, report)
		}
		if err != nil || report.Summary.Complete || report.Summary.InputTokens == nil || *report.Summary.InputTokens < 16 {
			t.Fatal("known original charge lost on unknown response restart", report, err)
		}
		evidence.observe("unknown-final", store, run.ID)
		t.Logf("native unknown response after2 completed original effects;API2/no newAPI;SQLite reopen/newobjects/owner gen%d->%d/sameStartedAt/Remaining0", oldGen, resumed.Generation)
		return
	}
	stop()
	awaitManagedServe(t, done)
	cancel()
	ctx, cancel = context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if mode == "capacity" && !childrenReady.Load() {
		t.Fatal("SDK capacity test never observed the pending wait barrier")
	}
	if completed.Status != workflows.RunStatusSucceeded || completed.Result.Outputs["text"] != "SDK_PARENT_AND_CHILDREN_JOINED" || requests.Load() != 3 || fixture.children.Load() != 2 {
		t.Fatalf("SDK capacity1 original=%+v APIs=%d children=%d", completed, requests.Load(), fixture.children.Load())
	}
	current, err := manager.Get(ctx, run.ID, parent.ID)
	if err != nil || current.Remaining != 0 {
		t.Fatal("SDK allowance changed", current, err)
	}
	receipts, err := store.ToolCalls(ctx, run.ID, false)
	if err != nil || len(receipts) != 4 {
		t.Fatal(receipts, err)
	}
	for _, receipt := range receipts {
		if receipt.Status != "completed" || receipt.InvocationID != original.ID {
			t.Fatal("SDK original receipt changed", receipt)
		}
	}
	report, err := store.Usage(ctx, run.ID)
	if err == nil {
		evidence.usage(run.ID, report)
	}
	if err != nil {
		t.Fatal(err)
	}
	if report.Summary.InputTokens == nil || *report.Summary.InputTokens != 50 || report.Summary.OutputTokens == nil || *report.Summary.OutputTokens != 17 || !report.Summary.Complete {
		t.Fatalf("SDK aggregate repeated/omitted original responses: %+v", report)
	}
	t.Logf("locked SDK .332 native2.1.334 capacity1 APIs3 child2 receipts4 original=%s Remaining0 usage50/17", original.ID)
}
