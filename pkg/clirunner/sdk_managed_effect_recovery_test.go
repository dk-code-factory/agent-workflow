//go:build linux

package clirunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

type sdkManagedEffectFixture struct{ *sdkManagedEngineFixture }

func (*sdkManagedEffectFixture) ToolPolicy(string) ([]workflows.ToolGrant, []workflows.ToolDefinition) {
	return []workflows.ToolGrant{{Server: "fixture", Tool: "a"}, {Server: "fixture", Tool: "b"}}, managedEffectDefinitions()
}

func TestSDKManagedProductionEngineExternalEffectRecoveryHold(t *testing.T) {
	for _, mode := range []string{"lost-external-reply", "cancel-mid-batch"} {
		t.Run(mode, func(t *testing.T) { testSDKManagedEffectRecoveryHold(t, mode) })
	}
}

func TestSDKManagedProductionEngineStreamRecoveryHold(t *testing.T) {
	for _, mode := range []string{"synthetic-stop", "late-unplanned-tool"} {
		t.Run(mode, func(t *testing.T) { testSDKManagedEffectRecoveryHold(t, mode) })
	}
}

// Use the maintained bridge, real locked SDK, durable broker and original
// WorkerManager admission. The same fixture routes through the owned network-none
// container when selected by managed-container-conformance. No callback replay or
// successful recovery of an unknown native attempt is claimed.
func testSDKManagedEffectRecoveryHold(t *testing.T, mode string) {
	if os.Getenv("AGENT_WORKFLOW_SDK_TEST") != "1" {
		t.Skip("locked SDK/local fake gateway only")
	}
	streamNegative := mode == "synthetic-stop" || mode == "late-unplanned-tool"
	root := t.TempDir()
	evidence := newManagedNativeEvidence(t, root)
	state := filepath.Join(root, "state")
	store, err := workflows.OpenSQLite(state)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if store != nil {
			store.Close()
		}
	}()
	run := &workflows.Run{ID: "sdk-effect-recovery-hold", Version: 1, Status: workflows.RunStatusQueued, Jobs: map[string]workflows.JobExecution{}}
	if err = store.Admit(t.Context(), run, workflows.Snapshot{Version: 1}); err != nil {
		t.Fatal(err)
	}
	run.Status = workflows.RunStatusRunning
	if err = store.Claim(t.Context(), run, workflows.RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	var requests, dispatches, effects atomic.Int32
	secondEffect := make(chan struct{})
	gateway := httptest.NewServer(evidence.handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/messages") {
			fmt.Fprint(w, `{"input_tokens":16,"data":[],"has_more":false}`)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if requests.Add(1) != 1 {
			t.Error("held SDK batch made another model request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		tools, _ := body["tools"].([]any)
		if len(tools) != 2 {
			t.Errorf("SDK external catalog is not exact: %+v", tools)
		}
		model, _ := body["model"].(string)
		w = skillChildSDKWriter{ResponseWriter: w, id: "sdk-effect-original-response"}
		wrapped := sdkBoundaryWriter{ResponseWriter: w, before: func(s string) bool {
			if strings.HasPrefix(s, "event: message_delta\n") {
				if mode == "synthetic-stop" {
					return false // message_stop alone must not seal this response.
				}
				if mode == "late-unplanned-tool" {
					fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"tool_use\",\"id\":\"unplanned-native\",\"name\":\"Bash\",\"input\":{}}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":2}\n\n")
				}
			}
			return true
		}}
		var calls []map[string]any
		for _, definition := range managedEffectDefinitions() {
			calls = append(calls, map[string]any{"type": "tool_use", "id": "sdk-effect-" + definition.Name, "name": "mcp__broker__" + workflows.ToolWireName(definition), "input": map[string]string{"nonce": definition.Name}})
		}
		writeSDKMessage(wrapped, model, calls, "tool_use")
	})))
	defer gateway.Close()
	defer evidence.finish(gateway.Close)
	bridge, err := filepath.Abs("../../bridge/claude/bridge.mjs")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SDK_EFFECT_FIXTURE_KEY", "fake-only")
	runner := managedContainerFixtureRunner(&Runner{Workspace: root, Config: Config{Agents: map[string]Agent{"effects": {Provider: "claude-sdk", Bridge: bridge, Model: "claude-sonnet-4-6", Authentication: Authentication{Mode: "gateway", Endpoint: gateway.URL, CredentialEnv: "SDK_EFFECT_FIXTURE_KEY"}}}}})
	external := func(ctx context.Context, definition workflows.ToolDefinition, arguments json.RawMessage) (json.RawMessage, error) {
		number := dispatches.Add(1)
		if streamNegative {
			t.Error("false SDK stream boundary dispatched an external effect")
			return nil, fmt.Errorf("false SDK stream boundary dispatched an external effect")
		}
		if number > 2 || definition.Server != "fixture" || (definition.Name != "a" && definition.Name != "b") || string(arguments) != fmt.Sprintf(`{"nonce":%q}`, definition.Name) {
			t.Error("SDK batch repeated or changed an original external call")
			return nil, fmt.Errorf("unexpected external call")
		}
		report, err := store.Usage(ctx, run.ID)
		if err != nil || report.Summary.InputTokens == nil || *report.Summary.InputTokens != 16 || report.Summary.OutputTokens == nil || *report.Summary.OutputTokens != 5 || report.Summary.Complete {
			return nil, fmt.Errorf("external effect preceded exact durable SDK charge: %+v %v", report, err)
		}
		if definition.Name == "b" {
			receipts, err := store.ToolCalls(ctx, run.ID, false)
			if err != nil || len(receipts) != 2 {
				return nil, fmt.Errorf("second SDK effect lacks original batch receipts: %+v %v", receipts, err)
			}
			var completed bool
			for _, receipt := range receipts {
				if receipt.CallID == "sdk-effect-a" && receipt.Status == "completed" && string(receipt.Result) == `{"original":"a"}` {
					completed = true
				}
			}
			if !completed {
				return nil, fmt.Errorf("SDK second effect preceded the first durable result")
			}
		}
		// O_EXCL makes a duplicated physical operation observable even if a
		// replacement in-memory broker lost its original call flight.
		file, err := os.OpenFile(filepath.Join(root, "effect-"+definition.Name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			t.Error("SDK external effect repeated or could not be recorded", err)
			return nil, err
		}
		_, writeErr := file.WriteString("original-effect-" + definition.Name)
		if err := errors.Join(writeErr, file.Close()); err != nil {
			return nil, err
		}
		effects.Add(1)
		if definition.Name == "a" {
			return json.RawMessage(`{"original":"a"}`), nil
		}
		close(secondEffect)
		if mode == "cancel-mid-batch" {
			<-ctx.Done() // The first result is committed; the second reply is pending.
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("reply lost after owned external effect")
	}
	newManager := func(current *workflows.SQLiteStore, pool *workflows.Capacity) *workflows.WorkerManager {
		fixture := &sdkManagedEffectFixture{sdkManagedEngineFixture: &sdkManagedEngineFixture{runner: &Runner{Workspace: runner.Workspace, Config: runner.Config}, pool: pool}}
		manager := &workflows.WorkerManager{Store: current, Capacity: pool, Factory: func(context.Context, string, string, []string) (workflows.SessionRunner, []string, map[string]string, error) {
			return fixture, []string{}, nil, nil
		}}
		broker := &workflows.Broker{Store: current, Workers: manager, External: external}
		manager.BindTools = func(ctx context.Context, in workflows.ToolInvocation) (workflows.ToolBinding, error) {
			in.Catalog = managedEffectDefinitions()
			return broker.Bind(ctx, in)
		}
		return manager
	}
	pool := &workflows.Capacity{Slots: make(chan struct{}, 1), MaxSuspended: 4}
	manager := newManager(store, pool)
	if err = manager.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	worker, err := manager.Spawn(t.Context(), workflows.WorkerSpec{RunID: run.ID, Role: "effects", Turns: 2})
	if err != nil {
		t.Fatal(err)
	}
	original, err := manager.Send(t.Context(), run.ID, worker.ID, "original", "Perform the two admitted original effects")
	if err != nil {
		t.Fatal(err)
	}
	queued, err := manager.Send(t.Context(), run.ID, worker.ID, "queued-before-hold", "Must not bypass the original unknown attempt")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	service, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { manager.Serve(service); close(done) }()
	defer func() { stop(); awaitManagedServe(t, done) }()
	if mode == "cancel-mid-batch" {
		select {
		case <-secondEffect:
		case <-ctx.Done():
			t.Fatal("SDK did not reach the owned pending second effect", ctx.Err())
		}
		if effects.Load() != 2 || requests.Load() != 1 || pool.Suspended() != 1 || len(pool.Slots) != 0 {
			t.Fatal("SDK cancellation did not cut a parked original batch", effects.Load(), requests.Load(), pool.Suspended(), len(pool.Slots))
		}
		stop()
	} else {
		for ctx.Err() == nil {
			current, err := manager.Get(ctx, run.ID, worker.ID)
			if err != nil {
				t.Fatal(err)
			}
			if current.Status == workflows.RunStatusNeedsAttention {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := ctx.Err(); err != nil {
			t.Fatal("SDK original hold observation deadline", err)
		}
		stop()
	}
	awaitManagedServe(t, done)
	cancel()
	ctx, cancel = context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	before, err := manager.Get(ctx, run.ID, worker.ID)
	if err != nil || before.Status != workflows.RunStatusNeedsAttention || before.Remaining != 1 || before.SessionID == "" {
		t.Fatal("SDK hold lost session or consumed allowance", before, err)
	}
	messages, err := manager.Messages(ctx, run.ID, worker.ID)
	if err != nil || len(messages) != 2 || messages[0].ID != original.ID || messages[0].StartedAt.IsZero() || messages[0].UnsafeFailureClass != "integrity" || messages[0].Result.SessionID != before.SessionID || messages[0].Result.ProviderVersion != "claude-agent-sdk@0.3.334" || messages[1].ID != queued.ID || messages[1].Status != workflows.RunStatusQueued || !messages[1].StartedAt.IsZero() {
		t.Fatal("SDK original identity or ordered mailbox changed", messages, err)
	}
	beforeMessages, err := json.Marshal(messages)
	if err != nil {
		t.Fatal(err)
	}
	receipts, err := store.ToolCalls(ctx, run.ID, false)
	wantEffects := int32(2)
	if streamNegative {
		wantEffects = 0
	}
	if err != nil || len(receipts) != int(wantEffects) || effects.Load() != wantEffects || dispatches.Load() != wantEffects || requests.Load() != 1 || pool.Suspended() != 0 || len(pool.Slots) != 0 {
		t.Fatal("SDK batch lost/repeated effects or retained a capacity lease", receipts, effects.Load(), dispatches.Load(), requests.Load(), pool.Suspended(), err)
	}
	for _, receipt := range receipts {
		wantStatus := map[string]string{"sdk-effect-a": "completed", "sdk-effect-b": "uncertain"}[receipt.CallID]
		if wantStatus == "" || receipt.Status != wantStatus || receipt.RunID != run.ID || receipt.Generation != run.Generation || receipt.InvocationID != original.ID || receipt.Server != "fixture" || receipt.CallID != "sdk-effect-"+receipt.Tool || receipt.ArgumentFingerprint == "" || receipt.AdmittedAt.IsZero() || receipt.FinishedAt.IsZero() {
			t.Fatal("SDK original effect receipt is not exact", receipt)
		}
		if receipt.Tool == "a" && string(receipt.Result) != `{"original":"a"}` || receipt.Tool == "b" && (len(receipt.Result) != 0 || receipt.FailureClass != "needs_attention") {
			t.Fatal("SDK effect outcome replaced the completed result or uncertain reply", receipt)
		}
	}
	if !streamNegative && !errors.Is(store.CheckToolEffects(ctx, run.ID), workflows.ErrUncertainTool) {
		t.Fatal("physical SDK effect lost its uncertainty guard")
	}
	beforeReceipts, err := json.Marshal(receipts)
	if err != nil {
		t.Fatal(err)
	}
	report, err := store.Usage(ctx, run.ID)
	if err != nil || report.Summary.Complete || !streamNegative && (report.Summary.InputTokens == nil || *report.Summary.InputTokens != 16 || report.Summary.OutputTokens == nil || *report.Summary.OutputTokens != 5) {
		t.Fatal("SDK held batch lost known original accounting", report, err)
	}
	beforeUsage, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.CheckInvocationCleanup(ctx, run.ID); err != nil {
		t.Fatal("SDK batch lacks joined owned runtime cleanup", err)
	}
	evidence.observe("sdk-effect-before-reopen", store, run.ID)
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store = nil
	store, err = workflows.OpenSQLite(state)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	resumed, err := store.QueueResume(ctx, run.ID, "new-owner-same-original", true, 1)
	if err != nil {
		t.Fatal(err)
	}
	resumed.Status = workflows.RunStatusRunning
	if err = store.Claim(ctx, resumed, workflows.RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	if resumed.Owner == run.Owner || resumed.Generation != run.Generation+1 {
		t.Fatal("SDK fixture did not replace the durable owner", resumed)
	}
	recovered := newManager(store, &workflows.Capacity{Slots: make(chan struct{}, 1), MaxSuspended: 4})
	if err = recovered.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if err = recovered.Resume(ctx, run.ID, worker.ID); err == nil {
		t.Fatal("new owner acknowledged unknown SDK work into another attempt")
	}
	if _, err = recovered.Send(ctx, run.ID, worker.ID, "new-after-hold", "Must not mint mailbox authority"); err == nil {
		t.Fatal("new SDK owner admitted later mailbox work")
	}
	// Prove an actual scheduler pass, rather than observing an idle/stopped
	// manager. The existing witness uses another run and adds no SDK API work.
	witness := prepareManagedSchedulerWitness(t, ctx, recovered)
	secondService, stopSecond := context.WithCancel(ctx)
	secondDone := make(chan struct{})
	go func() { recovered.Serve(secondService); close(secondDone) }()
	defer func() { stopSecond(); awaitManagedServe(t, secondDone) }()
	if err = witness(ctx); err != nil {
		t.Fatal(err)
	}
	stopSecond()
	awaitManagedServe(t, secondDone)
	after, err := recovered.Get(ctx, run.ID, worker.ID)
	if err != nil || after.SessionID != before.SessionID || after.Remaining != before.Remaining || after.Status != workflows.RunStatusNeedsAttention {
		t.Fatal("SDK new owner discarded original session/allowance/hold", after, err)
	}
	afterMessages, err := recovered.Messages(ctx, run.ID, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(afterMessages)
	if err != nil || !bytes.Equal(beforeMessages, raw) {
		t.Fatal("SDK reopen changed original start, result, generation or queued mailbox", afterMessages, err)
	}
	afterReceipts, err := store.ToolCalls(ctx, run.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = json.Marshal(afterReceipts)
	if err != nil || !bytes.Equal(beforeReceipts, raw) {
		t.Fatal("SDK reopen changed completed/uncertain original effect receipts", afterReceipts, err)
	}
	afterUsage, err := store.Usage(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = json.Marshal(afterUsage)
	if err != nil || !bytes.Equal(beforeUsage, raw) {
		t.Fatal("SDK reopen changed known charges or declared unknown usage complete", afterUsage, err)
	}
	for _, name := range []string{"a", "b"} {
		marker, err := os.ReadFile(filepath.Join(root, "effect-"+name))
		if streamNegative {
			if !os.IsNotExist(err) {
				t.Fatal("false SDK boundary created a physical effect", name, err)
			}
		} else if err != nil || string(marker) != "original-effect-"+name {
			t.Fatal("SDK recovery changed an original physical effect", name, err)
		}
	}
	if requests.Load() != 1 || effects.Load() != wantEffects || dispatches.Load() != wantEffects {
		t.Fatal("new SDK owner replayed unknown provider work or physical effects", requests.Load(), effects.Load(), dispatches.Load())
	}
	if err = store.CheckInvocationCleanup(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	evidence.observe("sdk-effect-reopened-hold", store, run.ID)
	t.Logf("SDK mode=%s original=%s session=%s owner-generation=%d->%d API1 effects%d unchanged receipts/mailbox/usage Remaining1 HOLD", mode, original.ID, before.SessionID, run.Generation, resumed.Generation, wantEffects)
}
