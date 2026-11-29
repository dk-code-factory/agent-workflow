package controller

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

type checkpointStopAgent struct {
	started chan struct{}
	stopped chan struct{}
	calls   atomic.Int32
}

func (a *checkpointStopAgent) RunAgent(ctx context.Context, _ workflows.AgentRequest) (map[string]any, error) {
	a.calls.Add(1)
	select {
	case a.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	select {
	case a.stopped <- struct{}{}:
	default:
	}
	return nil, ctx.Err()
}

func TestNativePlanUnreadableCheckpointStillStopsActiveWork(t *testing.T) {
	for _, operation := range []string{"cancel", "interrupt", "close"} {
		t.Run(operation, func(t *testing.T) {
			agent := &checkpointStopAgent{started: make(chan struct{}, 1), stopped: make(chan struct{}, 1)}
			server, client, _, _ := fixture(t, agent)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var run workflows.Run
			if err := client.Call(ctx, http.MethodPost, "/runs", StartRequest{Ref: "workflows/main.yml"}, &run); err != nil {
				t.Fatal(err)
			}
			select {
			case <-agent.started:
			case <-ctx.Done():
				t.Fatal("fixture worker never reached its active provider boundary", ctx.Err())
			}
			var runCancellations atomic.Int32
			server.mu.Lock()
			originalCancel := server.active[run.ID]
			if originalCancel != nil {
				server.active[run.ID] = func() {
					runCancellations.Add(1)
					originalCancel()
				}
			}
			server.mu.Unlock()
			if originalCancel == nil {
				t.Fatal("fixture has no registered active run context")
			}
			workers, err := server.Workers.List(ctx, run.ID)
			if err != nil || len(workers) != 1 {
				t.Fatal("active worker was not retained", workers, err)
			}
			db, err := sql.Open("sqlite", filepath.Join(server.Dir, "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var before []byte
			if err = db.QueryRow("SELECT snapshot FROM runs WHERE id=?", run.ID).Scan(&before); err != nil {
				t.Fatal(err)
			}
			// Restore this disposable checkpoint before fixture cleanup. The
			// cancellation observation must not depend on that restoration.
			defer func() {
				if _, err := db.Exec("UPDATE runs SET snapshot=? WHERE id=?", before, run.ID); err != nil {
					t.Error(err)
				}
			}()
			if _, err = db.Exec("UPDATE runs SET snapshot=? WHERE id=?", []byte(`{"PRIVATE_CHECKPOINT_CANARY":`), run.ID); err != nil {
				t.Fatal(err)
			}
			server.Executor.RoleRunner = func(json.RawMessage) (workflows.AgentRunner, error) {
				t.Fatal("stop request reached a role factory from an unreadable checkpoint")
				return nil, nil
			}
			path := "/runs/" + run.ID + "/cancel"
			if operation != "cancel" {
				path = "/runs/" + run.ID + "/workers/" + workers[0].ID + "/" + operation
			}
			response := httptest.NewRecorder()
			server.handle(response, httptest.NewRequest(http.MethodPost, path, nil).WithContext(ctx))
			if response.Code != http.StatusConflict || strings.Contains(response.Body.String(), "PRIVATE_CHECKPOINT_CANARY") {
				t.Fatal("unreadable control lost fixed integrity refusal", response.Code, response.Body.String())
			}
			select {
			case <-agent.stopped:
			case <-ctx.Done():
				t.Fatal("unreadable checkpoint prevented active worker cancellation", ctx.Err())
			}
			if operation == "cancel" && runCancellations.Load() != 1 {
				t.Fatal("cancel did not reach the registered active run context", runCancellations.Load())
			}
			if agent.calls.Load() != 1 {
				t.Fatal("stop request started replacement work", agent.calls.Load())
			}
		})
	}
}

func TestNativePlanMissingRunPreservesNotFound(t *testing.T) {
	for _, endpoint := range []string{"get", "resume", "cancel", "interrupt", "close"} {
		t.Run(endpoint, func(t *testing.T) {
			store, err := workflows.OpenSQLite(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			server := &Server{Store: store, Executor: &workflows.Executor{Store: store, RoleRunner: func(json.RawMessage) (workflows.AgentRunner, error) {
				t.Fatal("absent resource reached role factory")
				return nil, nil
			}}}
			path, method := "/runs/"+strings.Repeat("a", 32), http.MethodGet
			if endpoint != "get" {
				method = http.MethodPost
				if endpoint == "interrupt" || endpoint == "close" {
					path += "/workers/missing/" + endpoint
				} else {
					path += "/" + endpoint
				}
			}
			response := httptest.NewRecorder()
			server.handle(response, httptest.NewRequest(method, path, nil))
			if response.Code != http.StatusNotFound || strings.Contains(response.Body.String(), "run verification failed") {
				t.Fatal("missing ordinary run changed into an integrity conflict", response.Code, response.Body.String())
			}
		})
	}
}

func TestNativePlanOwnerVerificationFailureRetainsSafeErrorLog(t *testing.T) {
	store, err := workflows.OpenSQLite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id := strings.Repeat("b", 32)
	run := &workflows.Run{ID: id, OriginID: id, Version: 1, Status: workflows.RunStatusFailed}
	if err := store.Admit(t.Context(), run, workflows.Snapshot{Version: 1}); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(store.Dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	corrupt := []byte(`{"PRIVATE_CHECKPOINT_CANARY":`)
	if _, err = db.Exec("UPDATE runs SET snapshot=? WHERE id=?", corrupt, id); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	server := &Server{Store: store, Executor: &workflows.Executor{Store: store, RoleRunner: func(json.RawMessage) (workflows.AgentRunner, error) {
		t.Fatal("unreadable owner reached role factory")
		return nil, nil
	}}, Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelError})), active: map[string]context.CancelFunc{}, wake: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(t.Context())
	server.wg.Add(1)
	server.executeOwner(ctx, cancel, id, run.Generation)
	server.wg.Wait()
	if ctx.Err() != context.Canceled {
		t.Fatal("rejected owner did not release its owned context")
	}
	var event map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &event); err != nil || event["level"] != "ERROR" || event["msg"] != "execution failed" || event["run_id"] != id || event["generation"] != float64(run.Generation) || event["failure_class"] == nil || event["failure_class"] == "" {
		t.Fatal("verification failure lost the configured ERROR diagnostic", logs.String(), err)
	}
	if strings.Contains(logs.String(), "PRIVATE_CHECKPOINT_CANARY") {
		t.Fatal("failure diagnostic exposed retained checkpoint content")
	}
	var after []byte
	if err := db.QueryRow("SELECT snapshot FROM runs WHERE id=?", id).Scan(&after); err != nil || !bytes.Equal(after, corrupt) {
		t.Fatal("logging rewrote the unverified checkpoint", err)
	}
}
