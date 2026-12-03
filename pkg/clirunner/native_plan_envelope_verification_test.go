package clirunner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

type actualEnvelopeMember struct {
	run  workflows.Run
	snap workflows.Snapshot
}

type actualEnvelopeFamily struct {
	runner   *Runner
	bound    *workflows.NativePlanExecution
	store    *workflows.SQLiteStore
	executor *workflows.Executor
	members  []actualEnvelopeMember
}

// Construct real owned root/child snapshots using actual captured admission,
// role controls, engine verification records and SQLite asset linkage. Only
// runtime availability is replaced: no worker/provider turn is dispatched.
func actualEnvelopeFamilyFixture(t testing.TB, children, sourceBytes int, edits ...func(*PlanAdmissionRequest)) actualEnvelopeFamily {
	t.Helper()
	requireRecordedBoundEngine(t)
	request := nativePlanFixture()
	request.Workspace = filepath.Join(t.TempDir(), "absent")
	request.InputsClassification = "nonsecret"
	request.Envelope = &workflows.NativePlanEnvelope{Version: 1}
	replacePlanSource(&request, "workflows/reviewer.yaml", func(s string) string {
		return strings.Replace(s, "tool-policy: read-only\n", "", 1)
	})
	var root strings.Builder
	root.WriteString("jobs:\n")
	for i := 0; i < children; i++ {
		fmt.Fprintf(&root, "  call%d: {uses: workflows/child.yml}\n", i)
	}
	replacePlanSource(&request, request.Workflow, func(string) string { return root.String() })
	addPlanSource(&request, "workflows/child.yml", "on: {workflow_call: {}}\njobs: {work: {steps: [{id: inspect, uses: agent/run, with: {agent: reviewer.yaml, prompt: Inspect}}]}}\n")
	addPlanSource(&request, "captured-resource.txt", strings.Repeat("x", sourceBytes))
	for _, edit := range edits {
		edit(&request)
	}
	report := InspectPlan(t.Context(), request)
	if !report.Bound || !report.Admitted || len(report.Occurrences) != children {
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
	if err != nil || run == nil || preflights != 1 {
		t.Fatal(run, err, preflights)
	}
	_, rootSnap, err := store.Load(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	rootBytes, _ := json.Marshal(rootSnap)
	family := actualEnvelopeFamily{runner: runner, bound: bound, store: store, executor: executor, members: []actualEnvelopeMember{{run: *run, snap: rootSnap}}}
	for i := 0; i < children; i++ {
		job := fmt.Sprintf("call%d", i)
		sum := sha256.Sum256([]byte(run.ID + "/" + job + "1"))
		child := workflows.Run{Version: 1, ID: hex.EncodeToString(sum[:16]), OriginID: run.ID, WorkflowRef: "workflows/child.yml", Status: workflows.RunStatusQueued, NativePlanSHA: run.NativePlanSHA}
		var wire map[string]json.RawMessage
		if err := json.Unmarshal(rootBytes, &wire); err != nil {
			t.Fatal(err)
		}
		wire["reusable_invocation"], _ = json.Marshal(map[string]any{"parent_run_id": run.ID, "job_id": job, "iteration": 1})
		raw, _ := json.Marshal(wire)
		var snap workflows.Snapshot
		if err := json.Unmarshal(raw, &snap); err != nil {
			t.Fatal(err)
		}
		stageActualEnvelopeWitness(t, store, child, &snap)
		if err := store.Admit(t.Context(), &child, snap); err != nil {
			t.Fatal(err)
		}
		family.members = append(family.members, actualEnvelopeMember{run: child, snap: snap})
	}
	if _, _, err := store.Load(t.Context(), run.ID); err != nil {
		t.Fatal("actual engine rejected the independently linked physical family", err)
	}
	return family
}

func stageActualEnvelopeWitness(t testing.TB, store *workflows.SQLiteStore, run workflows.Run, snap *workflows.Snapshot) {
	t.Helper()
	binding := *snap.NativePlan
	snap.NativePlan = nil
	snap.RequiredSecrets = append([]string(nil), snap.RequiredSecrets...)
	sort.Strings(snap.RequiredSecrets)
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	raw, err = json.Marshal(struct {
		RunID          string `json:"run_id"`
		OriginID       string `json:"origin_id"`
		Workflow       string `json:"workflow"`
		SnapshotSHA256 string `json:"snapshot_sha256"`
	}{run.ID, run.OriginID, run.WorkflowRef, hex.EncodeToString(sum[:])})
	if err != nil {
		t.Fatal(err)
	}
	binding.Occurrence, err = store.CaptureAssetBundle(t.Context(), run.OriginID, []workflows.AssetInput{{Path: "native-occurrence.json", Mode: 0600, Data: raw}})
	if err != nil {
		t.Fatal(err)
	}
	snap.NativePlan = &binding
}

func TestNativeExecutionActualEnvelopePreparedProjectionDoesNotCopySourcesPerMember(t *testing.T) {
	const sourceBytes = 4 << 20
	family := actualEnvelopeFamilyFixture(t, 8, sourceBytes)
	for pass := 0; pass < 2; pass++ {
		verifier, err := family.runner.PrepareNativePlanVerification(t.Context(), family.bound.Capture, family.bound.Engine, family.members[0].run.ID)
		if err != nil {
			t.Fatal(err)
		}
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for _, member := range family.members {
			if err := verifier.VerifyNativePlan(t.Context(), family.bound.Capture, family.bound.Engine, member.run, member.snap); err != nil {
				t.Fatal(err)
			}
		}
		runtime.ReadMemStats(&after)
		allocated := after.TotalAlloc - before.TotalAlloc
		// Before preparation, every member copied the full sources at least
		// twice. This generous bound permits almost one source copy per member,
		// far above independent small graph/snapshot/witness comparison work.
		limit := uint64(len(family.members) * sourceBytes)
		if allocated >= limit {
			t.Fatal("actual prepared envelope verifier copied shared source per member", allocated, limit)
		}
		t.Logf("pass %d: %d actual physical members with 4 MiB shared sources allocated %d bytes during independent comparisons (bound %d)", pass+1, len(family.members), allocated, limit)
	}
}

func TestNativeExecutionActualEnvelopePreparedProjectionPreservesIndependentChecks(t *testing.T) {
	family := actualEnvelopeFamilyFixture(t, 2, 1024)
	verifier, err := family.runner.PrepareNativePlanVerification(t.Context(), family.bound.Capture, family.bound.Engine, family.members[0].run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"roles", "definition", "hash", "event", "witness"} {
		t.Run(change, func(t *testing.T) {
			member := family.members[2]
			raw, _ := json.Marshal(member.snap)
			if err := json.Unmarshal(raw, &member.snap); err != nil {
				t.Fatal(err)
			}
			switch change {
			case "roles":
				member.snap.Roles = json.RawMessage(`{"changed":true}`)
			case "definition":
				member.snap.Definitions["workflows/child.yml"].Jobs["work"].Steps[0].Definition.Model = "changed"
			case "hash":
				member.snap.Hashes["workflows/child.yml"] = strings.Repeat("0", 64)
			case "event":
				member.snap.Event = map[string]any{"foreign": true}
			}
			stageActualEnvelopeWitness(t, family.store, member.run, &member.snap)
			if change == "witness" {
				member.snap.NativePlan.Occurrence.Entries[0].SHA256 = strings.Repeat("0", 64)
			}
			if err := verifier.VerifyNativePlan(t.Context(), family.bound.Capture, family.bound.Engine, member.run, member.snap); err == nil {
				t.Fatal("prepared projection trusted a changed member", change)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := verifier.VerifyNativePlan(ctx, family.bound.Capture, family.bound.Engine, family.members[1].run, family.members[1].snap); err == nil {
		t.Fatal("prepared projection ignored cancellation")
	}
	if _, err := family.runner.PrepareNativePlanVerification(ctx, family.bound.Capture, family.bound.Engine, family.members[0].run.ID); err == nil {
		t.Fatal("fresh projection ignored cancellation")
	}
	before := family.runner.Workspace
	family.runner.Workspace = filepath.Join(before, "changed")
	if _, err := family.runner.PrepareNativePlanVerification(t.Context(), family.bound.Capture, family.bound.Engine, family.members[0].run.ID); err == nil {
		t.Fatal("fresh pass reused an earlier configured workspace comparison")
	}
	family.runner.Workspace = before
	if _, _, err := family.store.Load(t.Context(), family.members[0].run.ID); err != nil {
		t.Fatal("original physical family was changed by rejected comparisons", err)
	}
	record := family.bound.Capture.Record()
	for i := range record.Sources {
		if record.Sources[i].Input.Path == "captured-resource.txt" {
			record.Sources[i].Input.Data[0] ^= 1
		}
	}
	changed, err := workflows.CaptureNativePlan(t.Context(), record.Sources, record.Selection)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := family.runner.PrepareNativePlanVerification(t.Context(), changed, family.bound.Engine, family.members[0].run.ID); err == nil {
		t.Fatal("fresh pass reused earlier source identity")
	}
	files, err := family.store.AssetBundlePath(family.members[0].snap.NativePlan.Source)
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(files, "captured-resource.txt")
	raw, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	raw[0] ^= 1
	if err := os.Chmod(name, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(name, 0444); err != nil {
		t.Fatal(err)
	}
	if _, _, err := family.store.Load(t.Context(), family.members[0].run.ID); err == nil {
		t.Fatal("later actual-engine family Load trusted an earlier source verification")
	}
}

func TestNativeExecutionActualEnvelopeRejectsChangedExecutorWorkspaceBeforeFactory(t *testing.T) {
	family := actualEnvelopeFamilyFixture(t, 1, 1024)
	root := family.members[0]
	factories := 0
	family.executor.RoleRunner = func(json.RawMessage) (workflows.AgentRunner, error) {
		factories++
		return nil, fmt.Errorf("forbidden role factory")
	}
	workspace := family.executor.WorkspaceDir
	family.executor.WorkspaceDir = filepath.Join(workspace, "changed")
	for _, retry := range []bool{false, true} {
		if run, err := family.executor.Resume(t.Context(), root.run.ID, nil, retry); err == nil || run != nil || factories != 0 || family.runner.Workspace != workspace {
			t.Fatal("executor change bypassed the independent actual runner workspace", run, err, factories)
		}
	}
	family.executor.WorkspaceDir = workspace
	retained, snap, err := family.store.Load(t.Context(), root.run.ID)
	if err != nil || retained.Generation != root.run.Generation || retained.Status != root.run.Status || !workflows.JSONValuesEqual(snap.NativePlan, root.snap.NativePlan) {
		t.Fatal("workspace rejection changed original admission", retained, err)
	}
}
