package clirunner

import (
	"context"
	"database/sql"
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

// Abort only the owned disposable fixture's final mailbox transaction. The
// source terminal and private engine checkpoint have already completed; this
// exercises native-free reconciliation of a lost completion acknowledgement.
func TestSDKManagedTerminalCheckpointReconcilesWithoutProvider(t *testing.T) {
	testSDKManagedTerminal(t, false)
}
func TestSDKManagedKnownTerminalCostSurvivesCancelledCleanup(t *testing.T) {
	testSDKManagedTerminal(t, true)
}
func TestSDKManagedTerminalRecoveryRetainsContinuationHistory(t *testing.T) {
	testSDKManagedTerminal(t, false, true)
}
func testSDKManagedTerminal(t *testing.T, cancelCleanup bool, continueOriginal ...bool) {
	continuation := len(continueOriginal) == 1 && continueOriginal[0]
	remaining := 0
	if continuation {
		remaining = 1
	}
	if os.Getenv("AGENT_WORKFLOW_SDK_TEST") != "1" {
		t.Skip("locked SDK/local fake gateway only")
	}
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
	run := &workflows.Run{ID: "sdk-managed-terminal-checkpoint", Status: workflows.RunStatusQueued, Version: 1, Jobs: map[string]workflows.JobExecution{}}
	if err = store.Admit(t.Context(), run, workflows.Snapshot{Version: 1}); err != nil {
		t.Fatal(err)
	}
	run.Status = workflows.RunStatusRunning
	if err = store.Claim(t.Context(), run, workflows.RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	gateway := httptest.NewServer(evidence.handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/messages") {
			fmt.Fprint(w, `{"input_tokens":16,"data":[],"has_more":false}`)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		if tools, _ := body["tools"].([]any); len(tools) != 0 {
			t.Errorf("empty SDK catalog exposed tools %+v", tools)
		}
		stage := requests.Add(1)
		if stage != 1 && (!continuation || stage != 2) {
			t.Error("SDK terminal recovery made another provider request")
		}
		if stage == 2 {
			original, _ := json.Marshal(body["messages"])
			if !strings.Contains(string(original), "ORIGINAL_TERMINAL_RECEIPT") {
				t.Error("replacement container lost original native conversation history", string(original))
			}
		}
		model, _ := body["model"].(string)
		text := "ORIGINAL_TERMINAL_RECEIPT"
		if stage == 2 {
			text = "CONTINUED_ORIGINAL_TERMINAL"
		}
		writeSDKMessage(skillChildSDKWriter{ResponseWriter: w, id: fmt.Sprint("terminal-history-", stage)}, model, []map[string]any{{"type": "text", "text": text}}, "end_turn")
	})))
	defer gateway.Close()
	defer evidence.finish(gateway.Close)
	bridge, err := filepath.Abs("../../bridge/claude/bridge.mjs")
	if err != nil {
		t.Fatal(err)
	}
	if cancelCleanup {
		// Test-only outer Node wrapper: the production bridge and exact native
		// SDK still produce the original terminal. Retain only the owned wrapper
		// after forwarding that terminal to cut cancellation while awaiting EOF.
		// The guardian waits for its wrapper leader and signals the owned group.
		wrapper := filepath.Join(root, "terminal-wait.mjs")
		source := fmt.Sprintf(`const write = process.stdout.write.bind(process.stdout);
process.stdout.write = (chunk, ...args) => {
  const terminal = String(chunk).includes('"type":"result"') && String(chunk).includes('"status":"succeeded"');
  if (terminal) setInterval(() => {}, 1000);
  return write(chunk, ...args);
};
await import(%q);
`, "file://"+bridge)
		if err = os.WriteFile(wrapper, []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
		bridge = wrapper
	}
	t.Setenv("SDK_TERMINAL_FIXTURE_KEY", "fake-only")
	runner := managedContainerFixtureRunner(&Runner{Workspace: root, Config: Config{Agents: map[string]Agent{"empty": {Provider: "claude-sdk", Bridge: bridge, Model: "claude-sonnet-4-6", Authentication: Authentication{Mode: "gateway", Endpoint: gateway.URL, CredentialEnv: "SDK_TERMINAL_FIXTURE_KEY"}}}}})
	pool := &workflows.Capacity{Slots: make(chan struct{}, 1), MaxSuspended: 4}
	fixture := &sdkManagedEngineFixture{runner: runner, pool: pool}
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
	diagnostic, err := sql.Open("sqlite", filepath.Join(stateRoot, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer diagnostic.Close()
	trigger := "CREATE TRIGGER owned_managed_completion_cut BEFORE UPDATE OF status ON messages WHEN NEW.id='" + message.ID + "' AND NEW.status='succeeded' BEGIN SELECT RAISE(ABORT,'owned terminal completion cut'); END"
	if !cancelCleanup {
		if _, err = diagnostic.Exec(trigger); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	firstCtx, stopFirst := context.WithCancel(t.Context())
	firstDone := make(chan struct{})
	go func() { manager.Serve(firstCtx); close(firstDone) }()
	defer func() { stopFirst(); awaitManagedServe(t, firstDone) }()
	if cancelCleanup {
		for ctx.Err() == nil {
			var known int
			if err = diagnostic.QueryRowContext(ctx, `SELECT count(*) FROM usage_observations WHERE invocation_id=? AND observation_key='final' AND json_extract(CAST(record AS TEXT),'$.complete')=0 AND json_extract(CAST(record AS TEXT),'$.cost_incomplete')=1`, message.ID).Scan(&known); err != nil {
				t.Fatal(err)
			}
			if known == 1 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if ctx.Err() != nil {
			t.Fatal("real native terminal cost not captured before owned wrapper wait", ctx.Err())
		}
		stopFirst()
		awaitManagedServe(t, firstDone)
		cancel()
		ctx, cancel = context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		messages, e := manager.Messages(ctx, run.ID, worker.ID)
		report, usageErr := store.Usage(ctx, run.ID)
		if usageErr == nil {
			evidence.usage(run.ID, report)
		}
		current, workerErr := manager.Get(ctx, run.ID, worker.ID)
		if e != nil || usageErr != nil || workerErr != nil || len(messages) != 1 || messages[0].Status == workflows.RunStatusSucceeded || current.Remaining != remaining || report.Summary.Complete || report.Summary.KnownCostUSD == nil || *report.Summary.KnownCostUSD != 0.000123 || requests.Load() != 1 {
			t.Fatal("cancelled native terminal lost known cost/original hold", messages, current, report, requests.Load(), e, usageErr, workerErr)
		}
		var settled, baselines int
		if err = diagnostic.QueryRow(`SELECT count(*) FROM usage_session_counters WHERE origin_id=?`, run.ID).Scan(&baselines); err != nil {
			t.Fatal(err)
		}
		if err = diagnostic.QueryRow(`SELECT count(*) FROM usage_observations WHERE invocation_id=? AND observation_key='managed-sdk-attempt' AND json_extract(CAST(record AS TEXT),'$.managed_sdk_attempt.state')='settled'`, message.ID).Scan(&settled); err != nil || settled != 0 || baselines != 0 {
			t.Fatal("known charge settled failed native attempt", settled, baselines, err)
		}
		if err = manager.Resume(ctx, run.ID, worker.ID); err == nil {
			t.Fatal("known charge authorized failed native resume")
		}
		evidence.observe("terminal-cancelled-cleanup-held", store, run.ID)
		t.Logf("actual SDK terminal cost .000123 preserved before cancelled owned wrapper cleanup; API1/Remaining0/incomplete/no baseline/no settled marker; test-only stdout forwarding wrapper")
		return
	}
	var before workflows.WorkerMessage
	for ctx.Err() == nil {
		var terminals int
		queryErr := diagnostic.QueryRowContext(ctx, `SELECT count(*) FROM usage_observations WHERE invocation_id=? AND json_extract(CAST(record AS TEXT),'$.managed_sdk_attempt.state')='terminal'`, message.ID).Scan(&terminals)
		messages, err := manager.Messages(ctx, run.ID, worker.ID)
		if err != nil {
			t.Fatal(err)
		}
		// The terminal and runtime cleanup precede the mailbox transaction.
		// Wait for this empty-catalog turn to release its lease, proving that the
		// injected completion transaction has returned before cancelling Serve.
		if queryErr == nil && terminals == 1 && store.CheckInvocationCleanup(ctx, run.ID) == nil && len(pool.Slots) == 0 && len(messages) == 1 && messages[0].Status == workflows.RunStatusRunning {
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
	if err = diagnostic.QueryRow(`SELECT count(*) FROM usage_observations WHERE invocation_id=? AND observation_key='final' AND (json_extract(CAST(record AS TEXT),'$.complete')=1 OR json_extract(CAST(record AS TEXT),'$.cost_incomplete')!=1)`, message.ID).Scan(&finalRows); err != nil || finalRows != 0 {
		t.Fatal("failed completion transaction committed settled accounting", finalRows, err)
	}
	var known, baselines, finished int
	if err = diagnostic.QueryRow(`SELECT count(*) FROM usage_observations WHERE invocation_id=? AND observation_key='final' AND json_extract(CAST(record AS TEXT),'$.complete')=0 AND json_extract(CAST(record AS TEXT),'$.cost_incomplete')=1 AND json_extract(CAST(record AS TEXT),'$.delta_cost_usd')=0.000123`, message.ID).Scan(&known); err != nil || known != 1 {
		t.Fatal("failed mailbox transaction lost original incomplete known cost", known, err)
	}
	if err = diagnostic.QueryRow(`SELECT count(*) FROM usage_session_counters WHERE origin_id=?`, run.ID).Scan(&baselines); err != nil {
		t.Fatal(err)
	}
	if err = diagnostic.QueryRow(`SELECT count(*) FROM usage_invocations WHERE id=? AND json_extract(CAST(record AS TEXT),'$.finished')=1`, message.ID).Scan(&finished); err != nil || baselines != 0 || finished != 0 {
		t.Fatal("failed mailbox transaction advanced accounting settlement", baselines, finished, err)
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
	fixture = &sdkManagedEngineFixture{runner: runner, pool: pool}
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
	if err != nil || report.Summary.InputTokens == nil || *report.Summary.InputTokens != 16 || report.Summary.OutputTokens == nil || *report.Summary.OutputTokens != 5 || !report.Summary.Complete {
		t.Fatal(report, err)
	}
	if after.Result.ProviderVersion != "claude-agent-sdk@0.3.322" {
		t.Fatal("SDK original provider identity changed")
	}
	t.Logf("SDK .322 original=%s owner=%s/%d->%s/%d sameStartedAt/Remaining%d/API1/runtimecleaned1/usage16-5/completiontxabort/native-free", message.ID, run.Owner, run.Generation, resumed.Owner, resumed.Generation, remaining)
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
			t.Fatal("post-recovery continuation lost original session/history/allowance", continued, current, requests.Load(), err)
		}
		rows, err := store.Invocations(ctx, run.ID, false)
		if err != nil || len(rows) != 2 || rows[0].State != "cleaned" || rows[1].State != "cleaned" {
			t.Fatal("post-recovery native container not cleaned", rows, err)
		}
		t.Logf("post-known-terminal recovery continuation SAME-SID=%s native-history-verified=true API2/original-allowance0/two distinct runtime invocations cleaned", continued.Result.SessionID)
	}

}

// Overdue shutdown fails immediately but retains fixture ownership until the
// actual join. The outer package/stage fail-stop is failed evidence, not join.
func awaitManagedServe(t *testing.T, done <-chan struct{}) {
	t.Helper()
	if err := managedFixtureJoin(done, managedFixtureJoinBudget(), func(err error) { t.Error(err) }); err != nil {
		// Explicit pre-reopen callers must not dispatch more work after an
		// overdue shutdown. Fatal is safe only after the primitive joined.
		t.Fatal(err)
	}
}
