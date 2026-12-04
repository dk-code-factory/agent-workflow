package engine

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestWorkerFactoryPreservesCollidingWorkflowCredential(t *testing.T) {
	root := t.TempDir()
	cfg, _ := nativeRuntimeFixture(t, root, "codex-app-server")
	t.Setenv("WORKFLOW_COLLISION_TOKEN", "workflow-collision-token")
	t.Setenv("GH_TOKEN", "ambient-collision-token")
	roles, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	store, err := workflows.OpenSQLite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	run := &workflows.Run{ID: "worker-redaction", Version: 1, WorkflowRef: "main.yml", Status: workflows.RunStatusQueued, StartedAt: time.Now().UTC(), Jobs: map[string]workflows.JobExecution{}}
	if err = store.Admit(t.Context(), run, workflows.Snapshot{Version: 1, Roles: roles, SecretRefs: map[string]string{"GH_TOKEN": "WORKFLOW_COLLISION_TOKEN"}}); err != nil {
		t.Fatal(err)
	}
	manager := WorkerManager(store, root)
	_, _, secrets, err := manager.Factory(t.Context(), run.ID, "native", nil)
	if err != nil {
		t.Fatal(err)
	}
	safe := workflows.Redact("workflow-collision-token ambient-collision-token", secrets)
	if strings.Contains(safe, "collision-token") {
		t.Fatal("workflow or provider credential disappeared from screening", safe)
	}
}
