package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

type statusFixtureBoundary struct{}

func (statusFixtureBoundary) NativePlanBoundaryIdentity() string                    { return "status-fixture-only-v1" }
func (statusFixtureBoundary) CheckPolicy(runtimeexec.Policy) error                  { return nil }
func (statusFixtureBoundary) CheckDefinitions(map[string]*workflows.Workflow) error { return nil }
func (statusFixtureBoundary) RunCommand(context.Context, workflows.CommandRequest) (map[string]any, error) {
	return nil, fmt.Errorf("status fixture must never execute commands")
}

func nativeStatusState(t *testing.T, customBoundary bool, requestIDs ...string) (string, *workflows.Run) {
	t.Helper()
	if !planCLIRecordedEngine() {
		t.Skip("requires a test build carrying reviewed clean source metadata")
	}
	root := t.TempDir()
	request := planCLIRequest()
	request.Workspace = root
	for i := range request.Sources {
		source := &request.Sources[i]
		if source.Input.Path == "workflows/reviewer.yaml" {
			source.Input.Data = bytes.ReplaceAll(source.Input.Data, []byte("tool-policy: read-only\n"), nil)
		}
		if source.Input.Path == request.Config {
			if err := os.WriteFile(filepath.Join(root, "status-agents.yml"), source.Input.Data, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if customBoundary {
		request.InputsClassification = "nonsecret"
		request.Envelope = &workflows.NativePlanEnvelope{Version: 1, BoundaryIdentity: (statusFixtureBoundary{}).NativePlanBoundaryIdentity()}
	}
	requestID := ""
	if len(requestIDs) != 0 {
		requestID = requestIDs[0]
		request.InputsClassification = "nonsecret"
		request.Envelope = &workflows.NativePlanEnvelope{Version: 1, RequestID: requestID}
	}
	report := clirunner.InspectPlan(t.Context(), request)
	if !report.Bound {
		t.Fatal(report)
	}
	bound, err := clirunner.BindNativePlan(t.Context(), request, report.Identity)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := clirunner.NativePlanRunner(t.Context(), bound)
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
	if customBoundary {
		executor.Boundary = statusFixtureBoundary{}
	}
	run, err := executor.Prepare(t.Context(), workflows.RunRequest{Ref: request.Workflow, NativePlan: bound, RequestID: requestID})
	if err != nil || run == nil || run.Status != workflows.RunStatusQueued {
		t.Fatal("actual native admission", run, err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	return root, run
}

func TestNativeStatusCLIRequestLookupUsesOriginalAdmission(t *testing.T) {
	root, original := nativeStatusState(t, false, "native-status-original")
	before := statusDatabaseHash(t, root)
	var out, diagnostic bytes.Buffer
	if err := command(t.Context(), []string{"status", "--workspace", root, "--config", "status-agents.yml", "--request-id", "native-status-original"}, &out, &diagnostic); err != nil {
		t.Fatal(err, diagnostic.String())
	}
	var run workflows.Run
	if json.Unmarshal(out.Bytes(), &run) != nil || run.ID != original.ID || run.NativePlanSHA != original.NativePlanSHA || statusDatabaseHash(t, root) != before {
		t.Fatal("request lookup changed or lost original native admission", out.String())
	}
}

func statusDatabaseHash(t *testing.T, root string) [32]byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, ".agent-workflow", "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(raw)
}

func TestNativeStatusCLIUsesConfiguredPureVerifierWithoutExecution(t *testing.T) {
	root, original := nativeStatusState(t, false)
	before := statusDatabaseHash(t, root)
	var out, diagnostic bytes.Buffer
	for i := 0; i < 2; i++ {
		out.Reset()
		if err := command(t.Context(), []string{"status", "--workspace", root, "--config", "status-agents.yml", original.ID}, &out, &diagnostic); err != nil {
			t.Fatal(err, diagnostic.String())
		}
		var run workflows.Run
		if json.Unmarshal(out.Bytes(), &run) != nil || run.ID != original.ID || run.Status != workflows.RunStatusQueued || run.NativePlanSHA != original.NativePlanSHA || run.Generation != original.Generation {
			t.Fatal("native status lost original evidence", out.String())
		}
		if statusDatabaseHash(t, root) != before {
			t.Fatal("status mutated engine database")
		}
	}
	if _, err := os.Stat(filepath.Join(root, ".agent-workflow", "controller.address")); !os.IsNotExist(err) {
		t.Fatal("status bootstrapped controller", err)
	}
}

func TestNativeStatusCLIReadsRestoredOriginalAdmission(t *testing.T) {
	root, original := nativeStatusState(t, false)
	backup := filepath.Join(t.TempDir(), "original.db")
	for _, verb := range []string{"backup", "restore"} {
		var out, diagnostic bytes.Buffer
		if err := command(t.Context(), []string{verb, "--workspace", root, "--config", "status-agents.yml", backup}, &out, &diagnostic); err != nil {
			t.Fatal(verb, err, diagnostic.String())
		}
	}
	before := statusDatabaseHash(t, root)
	var out, diagnostic bytes.Buffer
	if err := command(t.Context(), []string{"status", "--workspace", root, "--config", "status-agents.yml", original.ID}, &out, &diagnostic); err != nil {
		t.Fatal(err)
	}
	var run workflows.Run
	if json.Unmarshal(out.Bytes(), &run) != nil || run.ID != original.ID || run.NativePlanSHA != original.NativePlanSHA || run.FailureClass != "restore_uncertainty" {
		t.Fatal("restore evidence lost", out.String())
	}
	if statusDatabaseHash(t, root) != before {
		t.Fatal("restored status mutated database")
	}
}

func TestNativeStatusCLIRejectsUnverifiedAuthority(t *testing.T) {
	for _, injury := range []string{"configuration", "custom-boundary", "source", "database", "cancel"} {
		t.Run(injury, func(t *testing.T) {
			root, run := nativeStatusState(t, injury == "custom-boundary")
			ctx := t.Context()
			// A legacy artifact cannot replace a refused actual native row.
			legacyDir := filepath.Join(root, ".agent-workflow", "runs")
			if err := os.MkdirAll(legacyDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(legacyDir, run.ID+".json"), []byte(`{"status":"succeeded","legacy":"not-authority"}`), 0600); err != nil {
				t.Fatal(err)
			}
			if injury == "configuration" {
				p := filepath.Join(root, "status-agents.yml")
				raw, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(p, bytes.ReplaceAll(raw, []byte("review-model"), []byte("changed-model")), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if injury == "cancel" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			if injury == "source" {
				store, err := workflows.OpenSQLiteInspection(filepath.Join(root, ".agent-workflow"))
				if err != nil {
					t.Fatal(err)
				}
				if err = configureMaintenanceStore(store, root, "status-agents.yml"); err != nil {
					t.Fatal(err)
				}
				_, snapshot, err := store.Load(ctx, run.ID)
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := store.AssetBundlePath(snapshot.NativePlan.Source)
				if err != nil {
					t.Fatal(err)
				}
				if err = store.Close(); err != nil {
					t.Fatal(err)
				}
				p := filepath.Join(bundle, "workflows/main.yml")
				if err = os.Chmod(p, 0600); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(p, []byte("foreign source"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if injury == "database" {
				if err := os.WriteFile(filepath.Join(root, ".agent-workflow", "state.db"), []byte("corrupt native database"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			before := statusDatabaseHash(t, root)
			var out, diagnostic bytes.Buffer
			if err := command(ctx, []string{"status", "--workspace", root, "--config", "status-agents.yml", run.ID}, &out, &diagnostic); err == nil || out.Len() != 0 {
				t.Fatal("status accepted unverified authority", err, out.String())
			}
			if statusDatabaseHash(t, root) != before {
				t.Fatal("refusal mutated database")
			}
		})
	}
}

func TestNativeStatusCLILegacyReadDoesNotLoadConfiguration(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".agent-workflow")
	store, err := workflows.OpenSQLite(dir)
	if err != nil {
		t.Fatal(err)
	}
	run := &workflows.Run{ID: strings.Repeat("a", 32), Status: workflows.RunStatusQueued}
	if err = store.Admit(t.Context(), run, workflows.Snapshot{Version: 1}); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "agents.yml"), []byte("malformed: ["), 0600); err != nil {
		t.Fatal(err)
	}
	var out, diagnostic bytes.Buffer
	if err = command(t.Context(), []string{"status", "--workspace", root, run.ID}, &out, &diagnostic); err != nil {
		t.Fatal(err)
	}
	legacyID := strings.Repeat("b", 32)
	legacyDir := filepath.Join(dir, "runs")
	if err = os.MkdirAll(legacyDir, 0700); err != nil {
		t.Fatal(err)
	}
	legacy := []byte(`{"id":"` + legacyID + `","status":"succeeded"}`)
	if err = os.WriteFile(filepath.Join(legacyDir, legacyID+".json"), legacy, 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err = command(t.Context(), []string{"status", "--workspace", root, legacyID}, &out, &diagnostic); err != nil || !bytes.Equal(out.Bytes(), legacy) {
		t.Fatal("missing SQL row lost historical JSON inspection", err, out.String())
	}
	if err = os.Remove(filepath.Join(dir, "state.db")); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err = command(t.Context(), []string{"status", "--workspace", root, legacyID}, &out, &diagnostic); err != nil || !bytes.Equal(out.Bytes(), legacy) {
		t.Fatal("JSON-only state lost historical inspection", err, out.String())
	}
}
