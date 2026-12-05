package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dk-code-factory/agent-workflow/internal/ownership"
	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func databaseMaintenance(ctx context.Context, dir, operation, path string, configPaths ...string) (map[string]any, error) {
	if path == "" {
		return nil, fmt.Errorf("%s requires a database file path", operation)
	}
	owner, err := ownership.Own(dir)
	if err != nil {
		return nil, fmt.Errorf("%s requires a stopped controller and exclusive workspace ownership: %w", operation, err)
	}
	defer owner.Close()
	configure := func(store *workflows.SQLiteStore) error {
		return configureMaintenanceStore(store, filepath.Dir(dir), configPaths...)
	}
	if operation == "restore" {
		if _, statErr := os.Stat(filepath.Join(dir, "state.db")); statErr == nil {
			current, openErr := workflows.OpenSQLite(dir)
			if openErr != nil {
				return nil, openErr
			}
			if err = configure(current); err != nil {
				_ = current.Close()
				return nil, err
			}
			if err = current.Migrate(ctx, owner); err == nil {
				err = current.Recover(ctx)
			}
			if err == nil {
				err = current.ReconcileInvocations(ctx, "")
			}
			if err == nil {
				err = current.CheckInvocationCleanup(ctx, "")
			}
			_ = current.Close()
			if err != nil {
				return nil, err
			}
		} else if !os.IsNotExist(statErr) {
			return nil, statErr
		}
		retained, err := workflows.RestoreDatabase(ctx, dir, path, owner)
		if err != nil {
			return nil, err
		}
		return map[string]any{"restored": path, "retained_database": retained, "recovery": "restored runnable work requires explicit uncertain-retry acknowledgement"}, nil
	}
	if _, err = os.Stat(filepath.Join(dir, "state.db")); err != nil {
		return nil, err
	}
	store, err := workflows.OpenSQLite(dir)
	if err != nil {
		return nil, err
	}
	defer store.Close()
	if err = configure(store); err != nil {
		return nil, err
	}
	if operation == "bundle" {
		if err = store.Migrate(ctx, owner); err != nil {
			return nil, err
		}
		if err = store.RecoveryBundle(ctx, path, owner); err != nil {
			return nil, err
		}
		return map[string]any{"bundle": path, "scope": "engine-owned recovery data; native credential stores excluded"}, nil
	}
	if err = store.Backup(ctx, path, owner); err != nil {
		return nil, err
	}
	return map[string]any{"database": path, "scope": "database-only; managed workspaces and provider state are separate"}, nil
}

func configureMaintenanceStore(store *workflows.SQLiteStore, root string, configPaths ...string) error {
	configPath := "agents.yml"
	if len(configPaths) > 0 && configPaths[0] != "" {
		configPath = configPaths[0]
	}
	if !filepath.IsAbs(configPath) {
		configPath = filepath.Join(root, configPath)
	}
	executor := &workflows.Executor{WorkspaceDir: root, Store: store, Agents: &maintenancePlanEngine{root: root, configPath: configPath}, Workers: &workflows.WorkerManager{Store: store}}
	return executor.ConfigureNativePlanVerification()
}

// Load only the configured pure comparison engine when a native family is
// encountered. Legacy database maintenance remains independent of agents.yml.
// No runtime discovery, credential loading, workers or provider calls occur.
type maintenancePlanEngine struct{ root, configPath string }

func (m *maintenancePlanEngine) runner() (*clirunner.Runner, error) {
	config, err := clirunner.LoadConfig(m.configPath)
	if err != nil {
		return nil, err
	}
	return &clirunner.Runner{Workspace: m.root, Config: config}, nil
}
func (m *maintenancePlanEngine) VerifyNativePlan(ctx context.Context, capture *workflows.NativePlanCapture, raw json.RawMessage, run workflows.Run, snapshot workflows.Snapshot) error {
	runner, err := m.runner()
	if err != nil {
		return err
	}
	return runner.VerifyNativePlan(ctx, capture, raw, run, snapshot)
}
func (m *maintenancePlanEngine) NativePlanControls(ctx context.Context, capture *workflows.NativePlanCapture, raw json.RawMessage) (workflows.NativePlanStructuralControls, json.RawMessage, runtimeexec.Policy, error) {
	runner, err := m.runner()
	if err != nil {
		return workflows.NativePlanStructuralControls{}, nil, runtimeexec.Policy{}, err
	}
	return runner.NativePlanControls(ctx, capture, raw)
}
func (m *maintenancePlanEngine) PrepareNativePlanVerification(ctx context.Context, capture *workflows.NativePlanCapture, raw json.RawMessage, origin string) (workflows.NativePlanVerifier, error) {
	runner, err := m.runner()
	if err != nil {
		return nil, err
	}
	return runner.PrepareNativePlanVerification(ctx, capture, raw, origin)
}

func (*maintenancePlanEngine) RunAgent(context.Context, workflows.AgentRequest) (map[string]any, error) {
	return nil, fmt.Errorf("database maintenance does not execute agents")
}
