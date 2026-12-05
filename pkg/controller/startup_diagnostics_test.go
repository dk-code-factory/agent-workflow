package controller

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

type startupLogCapture struct {
	mu sync.Mutex
	bytes.Buffer
}

func (c *startupLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Buffer.Write(p)
}

func (c *startupLogCapture) records(t *testing.T) []map[string]any {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(c.String()), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		if record["msg"] == "controller startup phase" {
			out = append(out, record)
		}
	}
	return out
}

func startupServer(t *testing.T) (*Server, *startupLogCapture) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, ".agent-workflow")
	store, err := workflows.OpenSQLite(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	capture := &startupLogCapture{}
	server := &Server{Dir: dir, Store: store,
		Executor: &workflows.Executor{WorkspaceDir: root, Store: store, MaxParallel: 1},
		Logger:   slog.New(slog.NewJSONHandler(capture, nil))}
	return server, capture
}

func assertStartupRecords(t *testing.T, records []map[string]any, phases []string, lastOutcome string) {
	t.Helper()
	if len(records) != len(phases)*2 || len(records) > 14 {
		t.Fatalf("startup record count %d, phases %v", len(records), phases)
	}
	for i, phase := range phases {
		start, complete := records[i*2], records[i*2+1]
		if start["phase"] != phase || start["event"] != "start" || complete["phase"] != phase || complete["event"] != "complete" {
			t.Fatalf("startup order differs: %v %v", start, complete)
		}
		outcome := "ok"
		if i == len(phases)-1 {
			outcome = lastOutcome
		}
		elapsed, ok := complete["elapsed_ns"].(float64)
		if !ok || elapsed < 0 || complete["outcome"] != outcome {
			t.Fatalf("startup completion fields differ: %v", complete)
		}
		for j, record := range []map[string]any{start, complete} {
			allowed := map[string]bool{"time": true, "level": true, "msg": true, "phase": true, "event": true}
			if j == 1 {
				allowed["elapsed_ns"], allowed["outcome"] = true, true
			}
			for key := range record {
				if !allowed[key] {
					t.Fatalf("unexpected startup field %q", key)
				}
			}
		}
	}
}

func TestStartupDiagnosticsOrdinaryServe(t *testing.T) {
	for _, withWorkers := range []bool{false, true} {
		t.Run(map[bool]string{false: "nil-workers-default-logger", true: "empty-workers"}[withWorkers], func(t *testing.T) {
			server, capture := startupServer(t)
			phases := []string{"own_workspace", "migrate_state", "configure_native_plan_verification", "validate_dispatcher_admissions", "recover_retained_state"}
			if withWorkers {
				server.Workers = &workflows.WorkerManager{Store: server.Store,
					Factory: func(context.Context, string, string, []string) (workflows.SessionRunner, []string, map[string]string, error) {
						t.Error("ordinary empty startup called provider factory")
						return nil, nil, nil, nil
					}}
				phases = append(phases, "initialize_workers")
			} else {
				previous := slog.Default()
				slog.SetDefault(server.Logger)
				t.Cleanup(func() { slog.SetDefault(previous) })
				server.Logger = nil
			}
			phases = append(phases, "publish_controller_address")
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- server.Serve(ctx) }()
			t.Cleanup(func() {
				cancel()
				select {
				case err := <-done:
					if err != nil {
						t.Error(err)
					}
				case <-time.After(3 * time.Second):
					t.Error("ordinary controller did not stop")
				}
			})
			client := NewClient(server.Dir)
			deadline := time.Now().Add(3 * time.Second)
			for client.Call(ctx, "GET", "/health", nil, nil) != nil {
				if time.Now().After(deadline) {
					t.Fatal("ordinary startup did not become ready")
				}
				time.Sleep(time.Millisecond)
			}
			if _, err := os.Stat(filepath.Join(server.Dir, "controller.address")); err != nil {
				t.Fatal("readiness lost original address", err)
			}
			assertStartupRecords(t, capture.records(t), phases, "ok")
		})
	}
}

func TestStartupDiagnosticsOwnerRefusal(t *testing.T) {
	server, capture := startupServer(t)
	lock, err := Own(server.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err = server.Serve(t.Context()); err == nil {
		t.Fatal("held ownership was bypassed")
	}
	if _, err = os.Stat(filepath.Join(server.Dir, "controller.address")); !os.IsNotExist(err) {
		t.Fatal("owner refusal published an address", err)
	}
	assertStartupRecords(t, capture.records(t), []string{"own_workspace"}, "error")
}

func TestStartupDiagnosticsInvalidNativeCheckpoint(t *testing.T) {
	server, capture := startupServer(t)
	id := strings.Repeat("a", 32)
	run := &workflows.Run{Version: 1, ID: id, OriginID: id, Status: workflows.RunStatusFailed}
	snap := workflows.Snapshot{Version: 1, Metadata: map[string]any{"origin_run_id": id}, SecretRefs: map[string]string{"token": "PRIVATE_UNAVAILABLE_REFERENCE"}}
	if err := server.Store.Admit(t.Context(), run, snap); err != nil {
		t.Fatal(err)
	}
	// Same deliberately invalid checkpoint as the existing startup-recovery
	// negative; this never constructs an accepted native/provider result.
	run.NativePlanSHA = strings.Repeat("b", 64)
	record, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(server.Dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("UPDATE runs SET record=? WHERE id=?", record, id); err != nil {
		t.Fatal(err)
	}
	server.Executor.RoleRunner = func(json.RawMessage) (workflows.AgentRunner, error) {
		t.Fatal("startup invoked role factory before invalid checkpoint refusal")
		return nil, nil
	}
	if err = server.Serve(t.Context()); err == nil {
		t.Fatal("startup accepted invalid native checkpoint")
	}
	var after []byte
	var generation int64
	if err = db.QueryRow("SELECT record,generation FROM runs WHERE id=?", id).Scan(&after, &generation); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, record) || generation != run.Generation {
		t.Fatal("invalid native checkpoint mutated")
	}
	if _, err = os.Stat(filepath.Join(server.Dir, "controller.address")); !os.IsNotExist(err) {
		t.Fatal("invalid native checkpoint published readiness", err)
	}
	assertStartupRecords(t, capture.records(t), []string{"own_workspace", "migrate_state", "configure_native_plan_verification", "validate_dispatcher_admissions"}, "error")
}
