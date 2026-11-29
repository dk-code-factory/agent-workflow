package controller

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativePlanControllerRejectsUnverifiedBindingBeforeResumeAndOwnerEffects(t *testing.T) {
	for _, phase := range []string{"resume-route", "execute-owner", "startup-recovery"} {
		t.Run(phase, func(t *testing.T) {
			dir := t.TempDir()
			store, err := workflows.OpenSQLite(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			id := strings.Repeat("a", 32)
			run := &workflows.Run{Version: 1, ID: id, OriginID: id, Status: workflows.RunStatusFailed}
			snap := workflows.Snapshot{Version: 1, Metadata: map[string]any{"origin_run_id": id}, SecretRefs: map[string]string{"token": "PRIVATE_UNAVAILABLE_REFERENCE"}}
			if err = store.Admit(t.Context(), run, snap); err != nil {
				t.Fatal(err)
			}
			run.NativePlanSHA = strings.Repeat("b", 64)
			record, err := json.Marshal(run)
			if err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open("sqlite", filepath.Join(dir, "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err = db.Exec("UPDATE runs SET record=? WHERE id=?", record, id); err != nil {
				t.Fatal(err)
			}
			executor := &workflows.Executor{Store: store, RoleRunner: func(json.RawMessage) (workflows.AgentRunner, error) {
				t.Fatal("role factory called before binding verification")
				return nil, nil
			}}
			server := &Server{Dir: dir, Store: store, Executor: executor, active: map[string]context.CancelFunc{}, wake: make(chan struct{}, 1)}
			switch phase {
			case "resume-route":
				request := httptest.NewRequest(http.MethodPost, "/runs/"+id+"/resume?request_id=bound", nil)
				response := httptest.NewRecorder()
				server.handle(response, request)
				if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "run verification failed") {
					t.Fatal("resume reached credentials or queue", response.Code, response.Body.String())
				}
			case "execute-owner":
				ctx, cancel := context.WithCancel(t.Context())
				server.wg.Add(1)
				server.executeOwner(ctx, cancel, id, run.Generation)
				server.wg.Wait()
			case "startup-recovery":
				if err = server.Serve(t.Context()); err == nil {
					t.Fatal("startup recovered an unverified bound row")
				}
			}
			var after []byte
			var generation int64
			if err = db.QueryRow("SELECT record,generation FROM runs WHERE id=?", id).Scan(&after, &generation); err != nil {
				t.Fatal(err)
			}
			if string(after) != string(record) || generation != run.Generation {
				t.Fatal("unverified checkpoint mutated")
			}
		})
	}
}
