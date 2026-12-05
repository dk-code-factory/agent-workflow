package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/internal/ownership"
	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestDatabaseMaintenanceCLIRequiresOwnershipAndPreservesBackup(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".agent-workflow")
	store, err := workflows.OpenSQLite(dir)
	if err != nil {
		t.Fatal(err)
	}
	run := &workflows.Run{ID: strings.Repeat("a", 32), Status: workflows.RunStatusQueued}
	if err = store.Admit(context.Background(), run, workflows.Snapshot{Version: 1}); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()
	backup := filepath.Join(t.TempDir(), "state.db")
	lock, err := ownership.Own(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out, diagnostic bytes.Buffer
	if err = command(context.Background(), []string{"backup", "--workspace", root, backup}, &out, &diagnostic); err == nil {
		t.Fatal("backup bypassed execution owner")
	}
	_ = lock.Close()
	out.Reset()
	if err = command(context.Background(), []string{"backup", "--workspace", root, backup}, &out, &diagnostic); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "database-only") {
		t.Fatal(out.String())
	}
	out.Reset()
	if err = command(context.Background(), []string{"restore", "--workspace", root, backup}, &out, &diagnostic); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(backup); err != nil {
		t.Fatal("restore consumed the source backup", err)
	}
	view, err := workflows.OpenSQLiteInspection(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	result, _, err := view.Load(context.Background(), run.ID)
	if err != nil || result.FailureClass != "restore_uncertainty" {
		t.Fatal(result, err)
	}
}

// Runtime prerequisites are replaced by a deterministic boundary; the actual
// recorded engine still captures, admits and verifies every retained control.
type maintenanceFixtureRunner struct{ *clirunner.Runner }

func (r maintenanceFixtureRunner) Preflight(ctx context.Context, _ []string) error { return ctx.Err() }
func (r maintenanceFixtureRunner) RunnerForRoles(raw json.RawMessage) (workflows.AgentRunner, error) {
	actual, err := r.Runner.RunnerForRoles(raw)
	if err != nil {
		return nil, err
	}
	return maintenanceFixtureRunner{actual.(*clirunner.Runner)}, nil
}
func (maintenanceFixtureRunner) RunAgent(context.Context, workflows.AgentRequest) (map[string]any, error) {
	return nil, fmt.Errorf("maintenance fixture must not execute agents")
}

func TestDatabaseMaintenanceNativePlansUseConfiguredPureVerifier(t *testing.T) {
	if !planCLIRecordedEngine() {
		t.Skip("requires actual reviewed clean source metadata in the test build")
	}
	ctx := t.Context()
	root := t.TempDir()
	request := planCLIRequest()
	request.Workspace = root
	for index := range request.Sources {
		source := &request.Sources[index]
		if source.Input.Path == "workflows/reviewer.yaml" {
			source.Input.Data = bytes.ReplaceAll(source.Input.Data, []byte("tool-policy: read-only\n"), nil)
		}
		if source.Input.Path == request.Config {
			// The CLI must honor an explicit alternate configuration path.
			if err := os.WriteFile(filepath.Join(root, "maintenance-agents.yml"), source.Input.Data, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	report := clirunner.InspectPlan(ctx, request)
	if !report.Admitted {
		t.Fatal(report)
	}
	bound, err := clirunner.BindNativePlan(ctx, request, report.Identity)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := clirunner.NativePlanRunner(ctx, bound)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, ".agent-workflow")
	store, err := workflows.OpenSQLite(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = store.Close()
		_ = filepath.WalkDir(filepath.Join(dir, "assets"), func(path string, entry os.DirEntry, err error) error {
			if err == nil && entry.IsDir() {
				return os.Chmod(path, 0700)
			}
			return err
		})
	})
	executor := &workflows.Executor{WorkspaceDir: root, Store: store, Agents: maintenanceFixtureRunner{runner}, Workers: &workflows.WorkerManager{Store: store}, CommandExecution: runner.Config.CommandExecutionPolicy()}
	run, err := executor.Prepare(ctx, workflows.RunRequest{Ref: request.Workflow, NativePlan: bound})
	if err != nil || run == nil || run.Status != workflows.RunStatusQueued {
		t.Fatal("native admission", run, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	// No host workflow, bridge or provider credentials exist. Maintenance must
	// use owned captures and the supplied configuration, without discovery.
	backup := filepath.Join(t.TempDir(), "state.db")
	bundle := filepath.Join(t.TempDir(), "recovery.tar.gz")
	for _, operation := range []struct{ verb, path string }{{"backup", backup}, {"bundle", bundle}, {"restore", backup}} {
		var out, diagnostic bytes.Buffer
		if err := command(ctx, []string{operation.verb, "--workspace", root, "--config", "maintenance-agents.yml", operation.path}, &out, &diagnostic); err != nil {
			t.Fatalf("native %s: %v: %s", operation.verb, err, diagnostic.String())
		}
		if _, err := os.Stat(operation.path); err != nil {
			t.Fatal(err)
		}
	}
	// Make the restored origin terminal using the actual retained verifier.
	store, err = workflows.OpenSQLite(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := configureMaintenanceStore(store, root, "maintenance-agents.yml"); err != nil {
		t.Fatal(err)
	}
	terminal, _, err := store.Load(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	terminal.Status, terminal.FailureClass = workflows.RunStatusCanceled, ""
	if err := store.Save(ctx, terminal); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "maintenance-agents.yml")
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, bytes.ReplaceAll(config, []byte("review-model"), []byte("changed-model")), 0600); err != nil {
		t.Fatal(err)
	}
	invalid := filepath.Join(t.TempDir(), "unverified.db")
	var out, diagnostic bytes.Buffer
	if err := command(ctx, []string{"backup", "--workspace", root, "--config", "maintenance-agents.yml", invalid}, &out, &diagnostic); err == nil {
		t.Fatal("changed engine configuration accepted")
	}
	if _, err := os.Stat(invalid); !os.IsNotExist(err) {
		t.Fatal("unverified backup was created", err)
	}
	if err := command(ctx, []string{"cleanup", "--workspace", root, "--config", "maintenance-agents.yml", run.ID}, &out, &diagnostic); err == nil {
		t.Fatal("cleanup admitted changed engine configuration")
	}
	assets := filepath.Join(dir, "assets", run.ID)
	if _, err := os.Stat(assets); err != nil {
		t.Fatal("failed cleanup removed assets", err)
	}
	if err := os.WriteFile(configPath, config, 0600); err != nil {
		t.Fatal(err)
	}
	for retry := 0; retry < 2; retry++ {
		if err := command(ctx, []string{"cleanup", "--workspace", root, "--config", "maintenance-agents.yml", run.ID}, &out, &diagnostic); err != nil {
			t.Fatal("native cleanup", retry, err, diagnostic.String())
		}
	}
	if _, err := os.Stat(assets); !os.IsNotExist(err) {
		t.Fatal("cleanup retained assets", err)
	}
	view, err := workflows.OpenSQLiteInspection(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	tombstone, err := view.Retention(ctx, run.ID)
	if err != nil || tombstone.State != "complete" {
		t.Fatal("missing completed cleanup", tombstone, err)
	}
	if _, _, err := view.Load(ctx, run.ID); err == nil {
		t.Fatal("cleanup retained origin")
	}
}

func TestDatabaseMaintenanceLegacyStoreDoesNotLoadAgentConfiguration(t *testing.T) {
	root := t.TempDir()
	store, err := workflows.OpenSQLite(filepath.Join(root, ".agent-workflow"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "agents.yml"), []byte("malformed: ["), 0600); err != nil {
		t.Fatal(err)
	}
	var out, diagnostic bytes.Buffer
	if err := command(t.Context(), []string{"backup", "--workspace", root, filepath.Join(t.TempDir(), "backup.db")}, &out, &diagnostic); err != nil {
		t.Fatal(err)
	}
	if _, err := (&maintenancePlanEngine{}).RunAgent(t.Context(), workflows.AgentRequest{}); err == nil {
		t.Fatal("maintenance engine can execute agents")
	}
}
