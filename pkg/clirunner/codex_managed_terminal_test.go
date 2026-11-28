//go:build linux

package clirunner

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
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

// Abort only the owned disposable fixture's final mailbox transaction. The
// source terminal and private engine checkpoint have already completed; this
// exercises native-free reconciliation of a lost completion acknowledgement.
func TestManagedCodexTerminalCheckpointReconcilesWithoutProvider(t *testing.T) {
	testManagedCodexTerminal(t, false)
}
func TestManagedCodexTerminalRecoveryRetainsContinuationHistory(t *testing.T) {
	testManagedCodexTerminal(t, true)
}
func testManagedCodexTerminal(t *testing.T, continuation bool) {
	remaining := 0
	if continuation {
		remaining = 1
	}
	identity := managedNativeFixtureIdentity(t)
	root := t.TempDir()
	evidence := newManagedNativeEvidence(t, root)
	stateRoot := filepath.Join(root, "state")
	store, err := workflows.OpenSQLite(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if store != nil {
			store.Close()
		}
	}()
	run := &workflows.Run{ID: "managed-terminal-checkpoint", Status: workflows.RunStatusQueued, Version: 1, Jobs: map[string]workflows.JobExecution{}}
	if err = store.Admit(t.Context(), run, workflows.Snapshot{Version: 1}); err != nil {
		t.Fatal(err)
	}
	run.Status = workflows.RunStatusRunning
	if err = store.Claim(t.Context(), run, workflows.RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	gateway := httptest.NewServer(evidence.handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
		if err != nil {
			t.Error(err)
			return
		}
		var body struct {
			Tools []any `json:"tools"`
		}
		if err = json.Unmarshal(raw, &body); err != nil {
			t.Error(err)
			return
		}
		if len(body.Tools) != 0 {
			t.Error("empty managed catalog exposed tools", string(raw))
		}
		stage := requests.Add(1)
		if stage != 1 && (!continuation || stage != 2) {
			t.Error("terminal recovery made another provider request")
		}
		if stage == 2 && !strings.Contains(string(raw), "ORIGINAL_TERMINAL_RECEIPT") {
			t.Error("replacement container lost original native history", string(raw))
		}
		response, text := "terminal-original", "ORIGINAL_TERMINAL_RECEIPT"
		if stage == 2 {
			response, text = "terminal-continued", "CONTINUED_ORIGINAL_TERMINAL"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []map[string]any{{"type": "response.created", "response": map[string]any{"id": response}}, {"type": "response.output_item.done", "item": map[string]any{"type": "message", "role": "assistant", "id": "terminal-message", "content": []any{map[string]any{"type": "output_text", "text": text}}}}, {"type": "response.completed", "response": map[string]any{"id": response, "usage": map[string]any{"input_tokens": 11, "output_tokens": 3, "total_tokens": 14}}}} {
			data, _ := json.Marshal(event)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], data)
		}
	})))
	defer gateway.Close()
	defer evidence.finish(gateway.Close)
	t.Setenv("MANAGED_TERMINAL_FIXTURE_KEY", "synthetic-no-provider-key")
	runner := managedContainerFixtureRunner(&Runner{Workspace: root, Config: Config{Agents: map[string]Agent{"empty": {Provider: "codex-app-server", Model: "gpt-5.4", Authentication: Authentication{Mode: "api-key", CredentialEnv: "MANAGED_TERMINAL_FIXTURE_KEY"}}}}})
	pool := &workflows.Capacity{Slots: make(chan struct{}, 1), MaxSuspended: 4}
	fixture := &managedEngineFixture{runner: runner, identity: identity, pool: pool}
	factory := func(context.Context, string, string, []string) (workflows.SessionRunner, []string, map[string]string, error) {
		return fixture, []string{}, nil, nil
	}
	manager := &workflows.WorkerManager{Store: store, Capacity: pool, Factory: factory}
	if err = manager.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	worker, err := manager.Spawn(t.Context(), workflows.WorkerSpec{RunID: run.ID, Role: "empty", Turns: 1 + remaining})
	if err != nil {
		t.Fatal(err)
	}
	message, err := manager.Send(t.Context(), run.ID, worker.ID, "original-terminal", "format only the admitted data")
	if err != nil {
		t.Fatal(err)
	}
	req := workflows.SessionRequest{AgentRequest: workflows.AgentRequest{RunID: run.ID, ParentWorkerID: worker.ID, InvocationID: message.ID, AgentID: "empty"}}
	state, err := providerStateDir(root, "codex", req)
	if err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf("model_provider = \"fixture\"\n[model_providers.fixture]\nname = \"fixture\"\nbase_url = %q\nwire_api = \"responses\"\nrequires_openai_auth = false\n", gateway.URL)
	if err = os.WriteFile(filepath.Join(state, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	diagnostic, err := sql.Open("sqlite", filepath.Join(stateRoot, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer diagnostic.Close()
	trigger := "CREATE TRIGGER owned_managed_completion_cut BEFORE UPDATE OF status ON messages WHEN NEW.id='" + message.ID + "' AND NEW.status='succeeded' BEGIN SELECT RAISE(ABORT,'owned terminal completion cut'); END"
	if _, err = diagnostic.Exec(trigger); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	firstCtx, stopFirst := context.WithCancel(t.Context())
	firstDone := make(chan struct{})
	go func() { manager.Serve(firstCtx); close(firstDone) }()
	defer func() { stopFirst(); awaitManagedServe(t, firstDone) }()
	var before workflows.WorkerMessage
	for ctx.Err() == nil {
		var terminals int
		queryErr := diagnostic.QueryRowContext(ctx, `SELECT count(*) FROM usage_observations WHERE invocation_id=? AND json_extract(CAST(record AS TEXT),'$.managed_codex_recovery.state')='terminal'`, message.ID).Scan(&terminals)
		messages, err := manager.Messages(ctx, run.ID, worker.ID)
		if err != nil {
			t.Fatal(err)
		}
		if queryErr == nil && terminals == 1 && len(pool.Slots) == 0 && store.CheckInvocationCleanup(ctx, run.ID) == nil && len(messages) == 1 && messages[0].Status == workflows.RunStatusRunning {
			before = messages[0]
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if before.ID != message.ID || before.StartedAt.IsZero() || requests.Load() != 1 {
		t.Fatal("cut was not durable terminal before mailbox acknowledgement", before, requests.Load())
	}
	observationErr := ctx.Err()
	cancel()
	stopFirst()
	awaitManagedServe(t, firstDone)
	if observationErr != nil {
		t.Fatal("original terminal observation deadline", observationErr)
	}
	ctx, cancel = context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var finalRows int
	if err = diagnostic.QueryRow(`SELECT count(*) FROM usage_observations WHERE invocation_id=? AND observation_key='final'`, message.ID).Scan(&finalRows); err != nil || finalRows != 0 {
		t.Fatal("failed completion transaction partially committed accounting", finalRows, err)
	}
	if _, err = diagnostic.Exec(`DROP TRIGGER owned_managed_completion_cut`); err != nil {
		t.Fatal(err)
	}
	diagnostic.Close()
	evidence.observe("joined-before-reopen", store, run.ID)
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store = nil
	store, err = workflows.OpenSQLite(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	resumed, err := store.QueueResume(ctx, run.ID, "terminal-recovery", true, 1)
	if err != nil {
		t.Fatal(err)
	}
	resumed.Status = workflows.RunStatusRunning
	if err = store.Claim(ctx, resumed, workflows.RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	pool = &workflows.Capacity{Slots: make(chan struct{}, 1), MaxSuspended: 4}
	fixture = &managedEngineFixture{runner: runner, identity: identity, pool: pool}
	manager = &workflows.WorkerManager{Store: store, Capacity: pool, Factory: factory}
	if err = manager.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if err := ctx.Err(); err != nil {
		t.Fatal("terminal recovery setup deadline", err)
	}
	cancel()
	ctx, cancel = context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	secondCtx, stopSecond := context.WithCancel(t.Context())
	secondDone := make(chan struct{})
	go func() { manager.Serve(secondCtx); close(secondDone) }()
	defer func() { stopSecond(); awaitManagedServe(t, secondDone) }()
	var after workflows.WorkerMessage
	for ctx.Err() == nil {
		messages, err := manager.Messages(ctx, run.ID, worker.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(messages) == 1 && messages[0].Status == workflows.RunStatusSucceeded {
			after = messages[0]
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if after.ID != before.ID || !after.StartedAt.Equal(before.StartedAt) || after.Generation != resumed.Generation || after.Result.Outputs["text"] != "ORIGINAL_TERMINAL_RECEIPT" || requests.Load() != 1 {
		messages, _ := manager.Messages(context.Background(), run.ID, worker.ID)
		t.Fatal("terminal acknowledgement recovery lost original receipt", messages, requests.Load())
	}
	if err := ctx.Err(); err != nil {
		t.Fatal("native-free recovery observation deadline", err)
	}
	// Join the idle scheduler before retaining a stable reconciliation boundary.
	stopSecond()
	awaitManagedServe(t, secondDone)
	evidence.observe("terminal-after-reconcile", store, run.ID)
	cancel()
	ctx, cancel = context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	current, err := manager.Get(ctx, run.ID, worker.ID)
	if err != nil || current.Remaining != remaining {
		t.Fatal("terminal replay changed consumed allowance", current, err)
	}
	runtimeRows, err := store.Invocations(ctx, run.ID, false)
	if err != nil || len(runtimeRows) != 1 || runtimeRows[0].State != "cleaned" {
		t.Fatal("terminal readback launched a provider", runtimeRows, err)
	}
	report, err := store.Usage(ctx, run.ID)
	if err == nil {
		evidence.usage(run.ID, report)
	}
	if err != nil || report.Summary.InputTokens == nil || *report.Summary.InputTokens != 11 || report.Summary.OutputTokens == nil || *report.Summary.OutputTokens != 3 || !report.Summary.Complete {
		t.Fatal(report, err)
	}
	if !strings.Contains(after.Result.ProviderVersion, identity.BuildID) {
		t.Fatal("terminal checkpoint changed original build identity")
	}
	t.Logf("binary=%s original=%s owner=%s/%d→%s/%d original-start=%s Remaining=%d APIs=1 runtime-cleaned=1 usage=11/3 completion-cut=owned-SQLite-abort native-free=true", identity.BinarySHA256, message.ID, run.Owner, run.Generation, resumed.Owner, resumed.Generation, before.StartedAt.Format(time.RFC3339Nano), remaining)

	if continuation {
		cancel()
		ctx, cancel = context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()
		// Restart only the joined scheduler, retaining the same manager/owner/pool.
		secondCtx, stopSecond = context.WithCancel(t.Context())
		secondDone = make(chan struct{})
		go func(ctx context.Context, done chan struct{}) { manager.Serve(ctx); close(done) }(secondCtx, secondDone)
		next, err := manager.Send(ctx, run.ID, worker.ID, "after-native-free-terminal-recovery", "continue the retained native session")
		if err != nil {
			t.Fatal(err)
		}
		var continued workflows.WorkerMessage
		for ctx.Err() == nil {
			messages, err := manager.Messages(ctx, run.ID, worker.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, saved := range messages {
				if saved.ID == next.ID && saved.Status == workflows.RunStatusSucceeded {
					continued = saved
				}
			}
			if continued.ID != "" {
				break
			}
			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Millisecond):
			}
		}
		observationErr := ctx.Err()
		cancel()
		stopSecond()
		awaitManagedServe(t, secondDone)
		evidence.observe("terminal-after-continuation", store, run.ID)
		if observationErr != nil {
			t.Fatal("terminal continuation observation deadline", observationErr)
		}
		ctx, cancel = context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		current, err := manager.Get(ctx, run.ID, worker.ID)
		if err != nil || continued.ID != next.ID || continued.Result.SessionID != after.Result.SessionID || continued.Result.Outputs["text"] != "CONTINUED_ORIGINAL_TERMINAL" || current.Remaining != 0 || requests.Load() != 2 {
			t.Fatal("post-recovery native continuation lost original history/session/allowance", continued, current, requests.Load(), err)
		}
		rows, err := store.Invocations(ctx, run.ID, false)
		if err != nil || len(rows) != 2 || rows[0].State != "cleaned" || rows[1].State != "cleaned" {
			t.Fatal("post-recovery native runtime not cleaned", rows, err)
		}
		report, err := store.Usage(ctx, run.ID)
		if err == nil {
			evidence.usage(run.ID, report)
		}
		if err != nil || !report.Summary.Complete || report.Summary.InputTokens == nil || *report.Summary.InputTokens != 22 || report.Summary.OutputTokens == nil || *report.Summary.OutputTokens != 6 {
			t.Fatal("post-recovery native usage changed", report, err)
		}
		t.Logf("post-known-terminal recovery continuation SAME-SID=%s native-history-verified=true API2/original-allowance0/two distinct runtime invocations cleaned", continued.Result.SessionID)
	}
}
