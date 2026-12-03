package clirunner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func requireRecordedBoundEngine(t testing.TB) {
	t.Helper()
	if !recordedPlanEngine() {
		t.Skip("requires the actual reviewed recorded clean engine")
	}
}

func TestNativeExecutionExpectedIdentityRejectsChangedCapture(t *testing.T) {
	requireRecordedBoundEngine(t)
	for _, variant := range []string{"instructions", "default-model", "role-tools", "selected-skill", "catalog", "call-input"} {
		t.Run(variant, func(t *testing.T) {
			request := reusableCatalogPlanFixture()
			request.Workspace = filepath.Join(t.TempDir(), "absent")
			before := InspectPlan(t.Context(), request)
			if !before.Admitted {
				t.Fatal(before)
			}
			switch variant {
			case "instructions":
				replacePlanSource(&request, "role.md", func(s string) string { return s + "changed" })
			case "default-model":
				replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, "reader-model", "other-model", 1) })
			case "role-tools":
				replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, "tools: [Read]", "tools: [Read, Glob]", 1) })
			case "selected-skill":
				replacePlanSource(&request, "captures/review/SKILL.md", func(s string) string { return s + "changed" })
			case "catalog":
				replacePlanSource(&request, "workflows/sub/alternate.yaml", func(s string) string { return strings.Replace(s, "alternate-model", "other-model", 1) })
			case "call-input":
				request.Inputs["subject"] = "Changed proposal"
			}
			if bound, err := BindNativePlan(t.Context(), request, before.Identity); err == nil || bound != nil {
				t.Fatal("stale report rebound to supported replacement", variant, err)
			}
		})
	}
}

func nativeActualSnapshotFixture(t *testing.T) (*Runner, *workflows.NativePlanExecution, workflows.Run, workflows.Snapshot) {
	t.Helper()
	request := nativePlanFixture()
	request.Workspace = filepath.Join(t.TempDir(), "absent")
	report := InspectPlan(t.Context(), request)
	if !report.Admitted {
		t.Fatal(report)
	}
	bound, err := BindNativePlan(t.Context(), request, report.Identity)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NativePlanRunner(t.Context(), bound)
	if err != nil {
		t.Fatal(err)
	}
	controls, roles, policy, err := runner.NativePlanControls(t.Context(), bound.Capture, bound.Engine)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := bound.Capture.Inspect(t.Context(), bound.Entry)
	if err != nil || len(plan.Tasks) != 1 {
		t.Fatal(err)
	}
	definition, err := controls.Task(plan.Tasks[0].Definition)
	if err != nil {
		t.Fatal(err)
	}
	data, ok := bound.Capture.ReadFile(bound.Entry)
	if !ok {
		t.Fatal("missing captured workflow")
	}
	workflow, err := workflows.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	job := workflow.Jobs["review"]
	job.Steps[0].Definition = definition
	workflow.Jobs["review"] = job
	origin := strings.Repeat("a", 32)
	run := workflows.Run{Version: 1, ID: origin, OriginID: origin, WorkflowRef: bound.Entry, NativePlanSHA: bound.ExpectedIdentity}
	snap := workflows.Snapshot{Version: 2, NativePlan: &workflows.NativePlanBinding{Version: 1, SHA256: bound.ExpectedIdentity}, Definitions: map[string]*workflows.Workflow{bound.Entry: workflow}, Metadata: map[string]any{"origin_run_id": origin}, Roles: roles, Execution: policy, Parallel: 4}
	setActualSnapshotHash(t, &snap, bound.Entry)
	return runner, bound, run, snap
}
func setActualSnapshotHash(t *testing.T, snap *workflows.Snapshot, entry string) {
	t.Helper()
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]json.RawMessage
	if err = json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(wire["definitions"])
	snap.Hashes = map[string]string{entry: hex.EncodeToString(sum[:])}
}

func TestNativeExecutionActualVerifierChecksHydratedControlsAndEnvelope(t *testing.T) {
	requireRecordedBoundEngine(t)
	for _, variant := range []string{"captured-positive", "model-and-hash", "native-grant-and-hash", "definition-bytes-and-hash", "roles", "parallel", "event", "metadata", "secret-refs", "request-id", "package", "required-secrets", "action-contract"} {
		t.Run(variant, func(t *testing.T) {
			runner, bound, run, snap := nativeActualSnapshotFixture(t)
			if _, err := os.Stat(runner.Workspace); !os.IsNotExist(err) {
				t.Fatal("fixture unexpectedly has host sources", err)
			}
			job := snap.Definitions[bound.Entry].Jobs["review"]
			switch variant {
			case "model-and-hash":
				job.Steps[0].Definition.Model = "unauthorized"
			case "native-grant-and-hash":
				job.Steps[0].Definition.NativePolicy.NativeTools = []string{"Write"}
			case "definition-bytes-and-hash":
				job.Steps[0].Definition.Bytes += "changed"
			case "roles":
				snap.Roles = json.RawMessage(`{"foreign":true}`)
			case "parallel":
				snap.Parallel = 3
			case "event":
				snap.Event = map[string]any{"kind": "outside"}
			case "metadata":
				snap.Metadata["outside"] = true
			case "secret-refs":
				snap.SecretRefs = map[string]string{"token": "outside"}
			case "request-id":
				snap.RequestID = "outside"
			case "package":
				snap.Package = &workflows.PackageBinding{}
			case "required-secrets":
				snap.RequiredSecrets = []string{"outside"}
			case "action-contract":
				snap.ActionContracts = map[string]workflows.ActionContract{"outside": {}}
			}
			snap.Definitions[bound.Entry].Jobs["review"] = job
			setActualSnapshotHash(t, &snap, bound.Entry)
			err := runner.VerifyNativePlan(t.Context(), bound.Capture, bound.Engine, run, snap)
			if variant == "captured-positive" {
				if err != nil {
					t.Fatal("actual captured comparison failed", err)
				}
			} else if err == nil {
				t.Fatal("coherent mutation accepted", variant)
			}
		})
	}
}

// Only runtime availability is replaced in this storage integration fixture.
// Capture, controls, role projection, engine codec and verifier remain actual.
// Prepare never executes an agent turn or probes an SDK/provider boundary.
type nativeStoragePrerequisiteBoundary struct {
	*Runner
	preflights *int
}

func (r nativeStoragePrerequisiteBoundary) Preflight(ctx context.Context, ids []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(ids) != 1 || ids[0] != r.NativeTaskRole() {
		return invalidPlanVerification()
	}
	*r.preflights++
	return nil
}

func (r nativeStoragePrerequisiteBoundary) RunnerForRoles(raw json.RawMessage) (workflows.AgentRunner, error) {
	actual, err := r.Runner.RunnerForRoles(raw)
	if err != nil {
		return nil, err
	}
	return nativeStoragePrerequisiteBoundary{Runner: actual.(*Runner), preflights: r.preflights}, nil
}

func TestNativeExecutionActualEngineRecordSurvivesOwnedStorage(t *testing.T) {
	requireRecordedBoundEngine(t)
	request := nativePlanFixture()
	request.Workspace = filepath.Join(t.TempDir(), "absent")
	replacePlanSource(&request, "workflows/reviewer.yaml", func(s string) string {
		return strings.Replace(s, "tool-policy: read-only\n", "", 1)
	})
	report := InspectPlan(t.Context(), request)
	if !report.Admitted || len(report.Occurrences) != 1 {
		t.Fatal(report)
	}
	bound, err := BindNativePlan(t.Context(), request, report.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodePlanVerificationRecord(bound.Engine); err != nil {
		t.Fatal("actual engine did not produce its typed canonical protocol", err)
	}
	runner, err := NativePlanRunner(t.Context(), bound)
	if err != nil {
		t.Fatal(err)
	}
	store, err := workflows.OpenSQLite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = store.Close()
		_ = filepath.WalkDir(filepath.Join(store.Dir, "assets"), func(name string, entry os.DirEntry, err error) error {
			if err == nil && entry.IsDir() {
				return os.Chmod(name, 0700)
			}
			return err
		})
	})
	preflights := 0
	executor := &workflows.Executor{Store: store, Agents: nativeStoragePrerequisiteBoundary{Runner: runner, preflights: &preflights}, Workers: &workflows.WorkerManager{}, WorkspaceDir: request.Workspace, MaxParallel: 4}
	run, err := executor.Prepare(t.Context(), workflows.RunRequest{Ref: bound.Entry, NativePlan: bound})
	if err != nil || run == nil || run.Status != workflows.RunStatusQueued {
		t.Fatal("actual engine capture failed durable admission", run, err)
	}
	if preflights != 1 {
		t.Fatal("native occurrence did not reach the deterministic prerequisite boundary", preflights)
	}
	if _, _, err := store.Load(t.Context(), run.ID); err != nil {
		t.Fatal("actual typed engine rejected its retained record", err)
	}
	restored, err := store.ReadNativePlanExecution(t.Context(), run.ID, bound.ExpectedIdentity)
	if err != nil || restored == nil || !bytes.Equal(restored.Engine, bound.Engine) {
		t.Fatal("storage changed actual engine canonical bytes", err)
	}
	if _, err := decodePlanVerificationRecord(restored.Engine); err != nil {
		t.Fatal("retained engine record lost its actual typed canonical form", err)
	}
	if _, err := os.Stat(request.Workspace); !os.IsNotExist(err) {
		t.Fatal("durable captured admission consulted or created host sources", err)
	}
}
