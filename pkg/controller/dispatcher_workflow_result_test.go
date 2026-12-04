package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// Prepare only: no controller Serve, workflow start, command, helper or native
// task executes. Final output is deliberately persisted as test-owned evidence.
func workflowResultController(t *testing.T) (*Server, plugins.DispatchWorkflowRead) {
	t.Helper()
	requirePureTestIdentity(t)
	workspace := sessionWorkspace(t)
	installed := installedSessionPackage(t, "", `on:
  workflow_call:
    outputs:
      complete: {value: '${{ false }}'}
      provisional: {value: '${{ true }}'}
      exact: {value: '${{ 9007199254740993 }}'}
jobs:
  forbidden:
    steps:
    - argv: [forbidden-command-must-never-run]
`)
	i := pureSession(t, installed, workspace)
	i.Intent.Inputs = nil
	workflow := plugins.DispatchWorkflowIntent{Intent: i.Intent}
	pure, err := plugins.InspectDispatchPlanPure(t.Context(), workflow.BoundIntent())
	if err != nil || !pure.Bound {
		t.Fatal("pure fixture not bound", pure, err)
	}
	workflow.ExpectedPureIdentity = pure.Identity
	config, err := clirunner.LoadConfig(filepath.Join(workspace, "agents.yml"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := workflows.OpenSQLite(filepath.Join(workspace, ".agent-workflow"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	runner := &clirunner.Runner{Config: config, Workspace: workspace}
	server := &Server{Dir: store.Dir, Store: store, Executor: &workflows.Executor{Store: store, WorkspaceDir: workspace, Agents: runner, MaxParallel: 4, Workers: &workflows.WorkerManager{Store: store}, CommandExecution: config.CommandExecutionPolicy()}}
	evidence, bound, source, err := server.captureDispatcherPlan(t.Context(), workflow.BoundIntent())
	if err != nil || evidence == nil || !evidence.Bound {
		t.Fatal("configured fixture not bound", evidence, err)
	}
	workflow.ExpectedIdentity = evidence.Identity
	run, err := server.Executor.Prepare(t.Context(), workflows.RunRequest{NativePlan: bound, Package: source, Ref: bound.Entry, RequestID: workflow.Intent.Scope.RequestID, Inputs: workflow.Intent.Inputs, SecretRefs: workflow.Intent.SecretRefs})
	if err != nil {
		t.Fatal(err)
	}
	run.Status = workflows.RunStatusSucceeded
	run.FinishedAt = time.Now().UTC()
	run.Outputs = map[string]any{"complete": false, "provisional": true, "exact": json.Number("9007199254740993"), "private-extra": "never-return"}
	if err := store.Save(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	return server, plugins.DispatchWorkflowRead{Workflow: workflow, RunID: run.ID}
}

func workflowResultHTTP(t *testing.T, server *Server, read any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(read)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	if !server.dispatcherSessionAPI(response, httptest.NewRequest("POST", "/dispatcher/read-workflow-result", bytes.NewReader(raw))) {
		t.Fatal("result endpoint not handled")
	}
	return response
}

func TestDispatcherWorkflowResultOriginalCaptureLocalAndHTTPWithoutExecution(t *testing.T) {
	server, read := workflowResultController(t)
	ensures := 0
	operations := DispatcherSessionOperations(server.Dir, read.Workflow.Intent.Scope.Workspace, func(context.Context) error { ensures++; t.Fatal("read bootstrapped controller"); return nil })
	var first []byte
	for _, phase := range []string{"installed", "removed", "replaced"} {
		if phase == "removed" {
			if err := os.RemoveAll(read.Workflow.Intent.Scope.OriginalRoot); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(read.Workflow.Intent.Scope.Workspace, "agents.yml")); err != nil {
				t.Fatal(err)
			}
		}
		if phase == "replaced" {
			if err := os.MkdirAll(read.Workflow.Intent.Scope.OriginalRoot, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(read.Workflow.Intent.Scope.OriginalRoot, "plugin.yaml"), []byte("replaced-invalid-installation"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			result, err := operations.WorkflowResult(t.Context(), plugins.DispatchSessionRead{Session: read.Workflow.BoundIntent(), RunID: read.RunID})
			if err != nil {
				t.Fatal(phase, err)
			}
			if !result.Ready || !result.Succeeded || result.Outputs["complete"] != false || result.Outputs["provisional"] != true || result.Outputs["exact"] != json.Number("9007199254740993") || len(result.Outputs) != 3 {
				t.Fatal("retained application truth differs", phase, result)
			}
			raw, _ := json.Marshal(result)
			if first != nil && !bytes.Equal(first, raw) {
				t.Fatal("original result changed", phase)
			}
			first = raw
			response := workflowResultHTTP(t, server, read)
			if response.Code != 200 || !bytes.Equal(bytes.TrimSpace(response.Body.Bytes()), raw) {
				t.Fatal("local/HTTP result differs", phase, response.Code, response.Body.String())
			}
		}
	}
	if ensures != 0 {
		t.Fatal("result read ensured controller", ensures)
	}
	attempts, err := server.Store.Attempts(t.Context(), read.RunID)
	if err != nil || len(attempts) != 0 {
		t.Fatal("result read executed tasks", attempts, err)
	}
	endpoint, payload, err := dispatcherBoundReadPayload("read-workflow-result", plugins.DispatchSessionRead{Session: read.Workflow.BoundIntent(), RunID: read.RunID})
	encoded, _ := json.Marshal(payload)
	expected, _ := json.Marshal(read)
	if err != nil || endpoint != "/dispatcher/read-workflow-result" || !bytes.Equal(encoded, expected) {
		t.Fatal("typed HTTP transport differs", endpoint, err)
	}
}

func TestDispatcherWorkflowResultRejectsChangedOriginalScopeAndSelectors(t *testing.T) {
	server, read := workflowResultController(t)
	starts := 0
	operations := DispatcherSessionOperations(server.Dir, read.Workflow.Intent.Scope.Workspace, func(context.Context) error { starts++; return nil })
	mutations := map[string]func(*plugins.DispatchWorkflowRead){
		"foreign-root":   func(r *plugins.DispatchWorkflowRead) { r.RunID = strings.Repeat("b", 32) },
		"child-id":       func(r *plugins.DispatchWorkflowRead) { r.RunID = strings.Repeat("c", 32) },
		"request":        func(r *plugins.DispatchWorkflowRead) { r.Workflow.Intent.Scope.RequestID = "foreign" },
		"request-digest": func(r *plugins.DispatchWorkflowRead) { r.Workflow.Intent.Scope.RequestDigest = strings.Repeat("d", 64) },
		"skill":          func(r *plugins.DispatchWorkflowRead) { r.Workflow.Intent.Scope.Skill = "foreign" },
		"workspace":      func(r *plugins.DispatchWorkflowRead) { r.Workflow.Intent.Scope.Workspace = t.TempDir() },
		"package":        func(r *plugins.DispatchWorkflowRead) { r.Workflow.Intent.DerivedDigest = strings.Repeat("d", 64) },
		"source": func(r *plugins.DispatchWorkflowRead) {
			r.Workflow.Intent.Scope.OriginalDigest = strings.Repeat("d", 64)
		},
		"host":        func(r *plugins.DispatchWorkflowRead) { r.Workflow.Intent.Scope.HostDigest = strings.Repeat("d", 64) },
		"configured":  func(r *plugins.DispatchWorkflowRead) { r.Workflow.ExpectedIdentity = strings.Repeat("d", 64) },
		"pure":        func(r *plugins.DispatchWorkflowRead) { r.Workflow.ExpectedPureIdentity = strings.Repeat("d", 64) },
		"native-role": func(r *plugins.DispatchWorkflowRead) { r.Workflow.NativeRole = "other" },
		"inputs":      func(r *plugins.DispatchWorkflowRead) { r.Workflow.Intent.Inputs = map[string]any{"forged": true} },
		"secrets": func(r *plugins.DispatchWorkflowRead) {
			r.Workflow.Intent.SecretRefs = map[string]string{"token": "OTHER_REFERENCE"}
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			changed := read
			mutate(&changed)
			if result, err := operations.WorkflowResult(t.Context(), plugins.DispatchSessionRead{Session: changed.Workflow.BoundIntent(), RunID: changed.RunID}); err == nil {
				t.Fatal("local foreign result accepted", result)
			}
			if response := workflowResultHTTP(t, server, changed); response.Code == 200 {
				t.Fatal("HTTP foreign result accepted", response.Body.String())
			}
		})
	}
	for _, selector := range []string{"job", "step", "output", "path", "session"} {
		raw, _ := json.Marshal(read)
		var fields map[string]any
		_ = json.Unmarshal(raw, &fields)
		fields[selector] = "forged"
		if response := workflowResultHTTP(t, server, fields); response.Code == 200 {
			t.Fatal("HTTP arbitrary selector accepted", selector)
		}
	}
	if starts != 0 {
		t.Fatal("invalid result ensured controller", starts)
	}
	attempts, err := server.Store.Attempts(t.Context(), read.RunID)
	if err != nil || len(attempts) != 0 {
		t.Fatal("invalid read executed work", attempts, err)
	}
}
