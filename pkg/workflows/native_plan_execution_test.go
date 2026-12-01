package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/dk-code-factory/agent-workflow/internal/ownership"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// This fixture exercises real executor/store boundaries with a deterministic
// command boundary. It deliberately does not certify an external runtime.
type boundExecutionEngine struct {
	planProjectionRunner
	source      string
	preflights  atomic.Int32
	nativeCalls atomic.Int32
	secretReads atomic.Int32
	denied      bool
}

func (r *boundExecutionEngine) NativePlanControls(ctx context.Context, c *NativePlanCapture, raw json.RawMessage) (NativePlanStructuralControls, json.RawMessage, runtimeexec.Policy, error) {
	if r.denied || c.Record().Identity != r.source || !bytes.Equal(raw, []byte(`{"fixture":"actual-boundary"}`)) {
		return NativePlanStructuralControls{}, nil, runtimeexec.Policy{}, nativePlanInvalid()
	}
	return NativePlanStructuralControls{Task: r.AdmitNativeTask, Output: r.AdmitNativeOutput, Skill: r.AdmitSkillTask}, nil, runtimeexec.Policy{}, nil
}
func (r *boundExecutionEngine) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	controls, _, _, err := r.NativePlanControls(ctx, c, raw)
	if err != nil || run.NativePlanSHA != r.source || snap.NativePlan == nil || snap.NativePlan.SHA256 != r.source {
		return nativePlanInvalid()
	}
	if snap.Roles != nil || !JSONValuesEqual(snap.Metadata, map[string]any{"origin_run_id": run.OriginID}) || snap.Parallel != 4 || snap.Package != nil || len(snap.Event) != 0 || len(snap.SecretRefs) != 0 || len(snap.ActionContracts) != 0 {
		return nativePlanInvalid()
	}
	return c.VerifySnapshot(ctx, "workflows/main.yml", run, snap, controls)
}
func (r *boundExecutionEngine) AdmitNativeTask(d *AgentDefinition) (*AgentDefinition, error) {
	copy := *d
	copy.Model = "fixture-model"
	return &copy, nil
}
func (r *boundExecutionEngine) SecretValues() map[string]string {
	r.secretReads.Add(1)
	return map[string]string{"ambient": "PROJECTION_PRIVATE_SECRET_CANARY"}
}
func (r *boundExecutionEngine) Preflight(context.Context, []string) error {
	r.preflights.Add(1)
	return nil
}

type boundCommandBoundary struct {
	calls int
	deny  bool
}

func (b *boundCommandBoundary) CheckPolicy(runtimeexec.Policy) error        { return nil }
func (b *boundCommandBoundary) CheckDefinitions(map[string]*Workflow) error { return nil }
func (b *boundCommandBoundary) RunCommand(context.Context, CommandRequest) (map[string]any, error) {
	b.calls++
	if b.deny {
		return nil, errors.New("response lost")
	}
	return map[string]any{"stdout": "captured"}, nil
}

func boundExecutionFixture(t *testing.T) (*Executor, *SQLiteStore, *boundExecutionEngine, *boundCommandBoundary, RunRequest) {
	t.Helper()
	workspace := t.TempDir()
	sources := []NativePlanSource{
		{Classification: "nonsecret", Input: AssetInput{Path: "workflows/main.yml", Mode: 0644, Data: []byte("jobs: {call: {uses: workflows/child.yml}}\n")}},
		{Classification: "nonsecret", Input: AssetInput{Path: "workflows/child.yml", Mode: 0644, Data: []byte("on: {workflow_call: {}}\njobs: {work: {steps: [{id: command, run: forbidden-live-command, shell: sh}]}}\n")}},
	}
	capture, err := CaptureNativePlan(t.Context(), sources, NativePlanSelection{Classification: "nonsecret", Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	engine := &boundExecutionEngine{source: capture.Record().Identity}
	store := retainedAssetStore(t)
	boundary := &boundCommandBoundary{}
	e := &Executor{WorkspaceDir: workspace, Store: store, Agents: engine, Workers: &WorkerManager{}, Boundary: boundary, MaxParallel: 4}
	bound := &NativePlanExecution{ExpectedIdentity: engine.source, Entry: "workflows/main.yml", Capture: capture, Engine: json.RawMessage(`{"fixture":"actual-boundary"}`)}
	return e, store, engine, boundary, RunRequest{Ref: bound.Entry, NativePlan: bound}
}

func TestNativeBoundFreshRunAndPrepareExecuteCapturedSource(t *testing.T) {
	for _, mode := range []string{"run", "prepare-resume"} {
		t.Run(mode, func(t *testing.T) {
			e, store, engine, boundary, req := boundExecutionFixture(t)
			// The supplied workspace has no workflow files; no host fallback is possible.
			var run *Run
			var err error
			if mode == "run" {
				run, err = e.Run(t.Context(), req)
			} else {
				run, err = e.Prepare(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				if boundary.calls != 0 || run.Status != RunStatusQueued {
					t.Fatal("prepare executed commands")
				}
				run, err = e.Resume(t.Context(), run.ID, nil, false)
			}
			if err != nil || run == nil || run.Status != RunStatusSucceeded || boundary.calls != 1 {
				t.Fatal("captured execution failed", run, err, boundary.calls)
			}
			loaded, snap, err := store.Load(t.Context(), run.ID)
			if err != nil || loaded.NativePlanSHA != engine.source || snap.NativePlan == nil || snap.Version != nativePlanSnapshotVersion {
				t.Fatal("trusted binding not retained", err)
			}
			child := reusableChildID(run.ID, "call", 1)
			if _, _, err = store.Load(t.Context(), child); err != nil {
				t.Fatal("child did not inherit root binding", err)
			}
			count := boundary.calls
			// A completed child's cached output remains behind the retained-family gate.
			if err = store.verifyNativePlan(t.Context(), child, store.nativePlanVerifier()); err != nil || boundary.calls != count {
				t.Fatal("cached child verification changed effects", err)
			}
			if _, err = store.checkpointTaskGroup(t.Context(), child); err != nil {
				t.Fatal("verified helper checkpoint blocked", err)
			}
		})
	}
}

func TestNativeBoundMismatchStopsBeforePinPreflightAndEffects(t *testing.T) {
	for _, variant := range []string{"identity", "engine", "source", "workspace", "input", "metadata", "event", "request", "parallel", "limits", "secrets", "actions"} {
		t.Run(variant, func(t *testing.T) {
			e, store, engine, boundary, req := boundExecutionFixture(t)
			switch variant {
			case "identity":
				req.NativePlan.ExpectedIdentity = strings.Repeat("0", 64)
			case "engine":
				req.NativePlan.Engine = json.RawMessage(`{"fixture":"changed"}`)
			case "source":
				engine.source = strings.Repeat("0", 64)
			case "workspace":
				e.WorkspaceDir = filepath.Join(e.WorkspaceDir, "other")
			case "input":
				req.Inputs = map[string]any{"unknown": true}
			case "metadata":
				req.Metadata = map[string]any{"origin_run_id": randomID()}
			case "event":
				req.Event = map[string]any{"kind": "outside"}
			case "request":
				req.RequestID = "outside"
			case "parallel":
				e.MaxParallel = 3
			case "limits":
				e.Workers.Limits.MaxTurns = 33
			case "secrets":
				req.Secrets = map[string]string{"token": "PRIVATE_CANARY"}
			case "actions":
				e.ActionFactory = func(json.RawMessage) (ActionRunner, error) { t.Fatal("factory called"); return nil, nil }
			}
			if _, err := e.Prepare(t.Context(), req); err == nil {
				t.Fatal("mismatched request admitted")
			}
			var runs int
			if err := store.db.QueryRow("SELECT count(*) FROM runs").Scan(&runs); err != nil {
				t.Fatal(err)
			}
			if runs != 0 || engine.preflights.Load() != 0 || engine.secretReads.Load() != 0 || boundary.calls != 0 {
				t.Fatal("mismatch crossed boundary", runs, engine.preflights.Load(), engine.secretReads.Load(), boundary.calls)
			}
		})
	}
}

func TestNativeBoundResumeRejectsCorruptionBeforeFactoriesAndQueue(t *testing.T) {
	for _, variant := range []string{"root-markers", "child-markers", "root-role", "child-control", "origin-column", "generation", "ownership", "source-file", "engine-denial"} {
		t.Run(variant, func(t *testing.T) {
			e, store, engine, boundary, req := boundExecutionFixture(t)
			run, err := e.Run(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			child := reusableChildID(run.ID, "call", 1)
			id := run.ID
			if variant == "child-markers" || variant == "child-control" {
				id = child
			}
			r, snap, _, err := store.loadNativePlanCheckpoint(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			switch variant {
			case "root-markers", "child-markers":
				r.NativePlanSHA = ""
				snap.NativePlan = nil
				snap.Version = 1
			case "root-role":
				snap.Roles = json.RawMessage(`{"changed":true}`)
			case "child-control":
				w := snap.Definitions["workflows/child.yml"]
				job := w.Jobs["work"]
				job.Steps[0].Run = "changed"
				w.Jobs["work"] = job
				snap.Hashes, _ = nativeSnapshotHashes(snap.Definitions)
			case "origin-column":
				_, err = store.db.Exec("UPDATE runs SET origin_id=? WHERE id=?", randomID(), child)
			case "generation":
				_, err = store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", id)
			case "ownership":
				_, err = store.db.Exec("UPDATE runs SET owner=? WHERE id=?", "foreign", id)
			case "source-file":
				path, pathErr := store.AssetBundlePath(snap.NativePlan.Source)
				if pathErr != nil {
					t.Fatal(pathErr)
				}
				name := filepath.Join(path, "workflows/main.yml")
				err = os.Chmod(name, 0600)
				if err == nil {
					err = os.WriteFile(name, []byte("changed"), 0600)
				}
			case "engine-denial":
				engine.denied = true
			}
			if err != nil {
				t.Fatal(err)
			}
			if variant != "origin-column" && variant != "generation" && variant != "ownership" && variant != "source-file" && variant != "engine-denial" {
				record, _ := marshalRunRecord(r)
				data, _ := json.Marshal(snap)
				_, err = store.db.Exec("UPDATE runs SET record=?,snapshot=? WHERE id=?", record, data, id)
				if err != nil {
					t.Fatal(err)
				}
			}
			before := boundary.calls
			engine.preflights.Store(0)
			engine.secretReads.Store(0)
			e.RoleRunner = func(json.RawMessage) (AgentRunner, error) { t.Fatal("role factory called"); return nil, nil }
			if _, err = e.Resume(t.Context(), run.ID, nil, false); err == nil {
				t.Fatal("corrupt family resumed")
			}
			if boundary.calls != before || engine.preflights.Load() != 0 || engine.secretReads.Load() != 0 {
				t.Fatal("corrupt resume crossed effect gate")
			}
		})
	}
}

func (r *boundExecutionEngine) Capabilities(id string) (ProviderCapabilities, error) {
	return nativeFixtureRunner{}.Capabilities(id)
}
func (r *boundExecutionEngine) RunAgent(context.Context, AgentRequest) (map[string]any, error) {
	r.nativeCalls.Add(1)
	return map[string]any{"text": "retained definition"}, nil
}
func (r *boundExecutionEngine) RunTurn(ctx context.Context, q SessionRequest, emit func(ProviderEvent)) (SessionResult, error) {
	return (nativeFixtureRunner{AgentRunner: r}).RunTurn(ctx, q, emit)
}

// Keep near-limit persistence coverage separate from the repeated worker and
// recovery lifecycle. Both use the same four-occurrence captured definition.
func repeatedDefinitionPlan(t *testing.T, e *Executor, engine *boundExecutionEngine, padding int) (*NativePlanExecution, int) {
	t.Helper()
	root := []byte("jobs: {call: {uses: workflows/child.yml}, tail: {needs: call, steps: [{run: never-live, shell: sh}]}}\n")
	child := []byte("on: {workflow_call: {}}\njobs: {review: {steps: [" + strings.TrimSuffix(strings.Repeat("{uses: agent/run, with: {agent: review.yaml, prompt: Review}},", 4), ",") + "]}}\n")
	definition := []byte("name: review\ndescription: Large retained definition\ninstructions: " + strings.Repeat("x", padding) + "\n")
	capture, err := CaptureNativePlan(t.Context(), []NativePlanSource{
		{Classification: "nonsecret", Input: AssetInput{Path: "workflows/main.yml", Mode: 0644, Data: root}},
		{Classification: "nonsecret", Input: AssetInput{Path: "workflows/child.yml", Mode: 0644, Data: child}},
		{Classification: "nonsecret", Input: AssetInput{Path: "workflows/review.yaml", Mode: 0644, Data: definition}},
	}, NativePlanSelection{Classification: "nonsecret", Workspace: e.WorkspaceDir})
	if err != nil {
		t.Fatal(err)
	}
	engine.source = capture.Record().Identity
	bound := &NativePlanExecution{ExpectedIdentity: engine.source, Entry: "workflows/main.yml", Capture: capture, Engine: json.RawMessage(`{"fixture":"actual-boundary"}`)}
	return bound, len(definition)
}

func TestNativeBoundLargeRepeatedDefinitionCheckpoint(t *testing.T) {
	e, store, engine, boundary, _ := boundExecutionFixture(t)
	bound, definitionBytes := repeatedDefinitionPlan(t, e, engine, 900<<10)
	run, err := e.Prepare(t.Context(), RunRequest{Ref: bound.Entry, NativePlan: bound})
	if err != nil {
		t.Fatal(err)
	}
	_, snap, err := store.Load(t.Context(), run.ID)
	if err != nil {
		t.Fatal("large captured checkpoint did not restore and verify", err)
	}
	var raw []byte
	if err := store.db.QueryRow("SELECT snapshot FROM runs WHERE id=?", run.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if len(raw) > 4*definitionBytes {
		t.Fatal("retention expanded repeated large definition", len(raw), definitionBytes)
	}
	steps := snap.Definitions["workflows/child.yml"].Jobs["review"].Steps
	if len(steps) != 4 {
		t.Fatal("lost repeated large definitions", len(steps))
	}
	for _, step := range steps {
		if step.Definition.Model != "fixture-model" || step.Definition.DeveloperInstructions != strings.Repeat("x", 900<<10) || len(step.Definition.Bytes) != definitionBytes {
			t.Fatal("large captured definition changed on restoration")
		}
	}
	steps[0].Definition.Model = "changed"
	if steps[1].Definition.Model != "fixture-model" {
		t.Fatal("large occurrence controls aliased")
	}
	if engine.nativeCalls.Load() != 0 || boundary.calls != 0 {
		t.Fatal("checkpoint preparation dispatched work")
	}
}

func TestNativeBoundRepeatedDefinitionChildRecoveryAndCachedOutput(t *testing.T) {
	e, store, engine, boundary, _ := boundExecutionFixture(t)
	bound, definitionBytes := repeatedDefinitionPlan(t, e, engine, 32<<10)
	slots := make(chan struct{}, 4)
	capacity := &Capacity{Slots: slots}
	workers := &WorkerManager{Store: store, Slots: slots, Capacity: capacity, Factory: func(context.Context, string, string, []string) (SessionRunner, []string, map[string]string, error) {
		return engine, nil, nil, nil
	}}
	if err := workers.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	serveWorkers(t, workers)
	e.Workers = workers
	e.Slots = slots
	e.Capacity = capacity
	e.BeforeFinalize = workers.StopRun
	boundary.deny = true
	run, err := e.Run(t.Context(), RunRequest{Ref: bound.Entry, NativePlan: bound})
	if err == nil || run == nil || engine.nativeCalls.Load() != 4 {
		t.Fatal("response-loss fixture did not complete child first", run, err, engine.nativeCalls.Load())
	}
	childID := reusableChildID(run.ID, "call", 1)
	_, snap, err := store.Load(t.Context(), childID)
	if err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err = store.db.QueryRow("SELECT snapshot FROM runs WHERE id=?", childID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if len(raw) > 4*definitionBytes {
		t.Fatal("retention expanded repeated definition", len(raw), definitionBytes)
	}
	steps := snap.Definitions["workflows/child.yml"].Jobs["review"].Steps
	if steps[0].Definition == steps[1].Definition || steps[0].Definition.Model != "fixture-model" {
		t.Fatal("admitted controls not independently hydrated")
	}
	boundary.deny = false
	recovered, err := e.Resume(t.Context(), run.ID, nil, true)
	if err != nil || recovered.Status != RunStatusSucceeded || engine.nativeCalls.Load() != 4 {
		t.Fatal("cached child was replayed or recovery failed", recovered, err, engine.nativeCalls.Load())
	}
	if err = store.verifyAllNativePlans(t.Context()); err != nil {
		t.Fatal("recovered family did not verify", err)
	}
}

func TestNativeBoundRecoveryAndExportRejectStrippedFamilyMarkers(t *testing.T) {
	for _, variant := range []string{"root-only", "child-only", "whole-family", "origin-column"} {
		t.Run(variant, func(t *testing.T) {
			f := nativeRetentionFixture(t)
			f.store.configureNativePlanVerifier(f.engine)
			ids := []string{f.root.ID}
			if variant == "child-only" {
				ids = []string{f.child.ID}
			}
			if variant == "whole-family" {
				ids = append(ids, f.child.ID)
			}
			if variant == "origin-column" {
				if _, err := f.store.db.Exec("UPDATE runs SET origin_id='' WHERE id=?", f.root.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				for _, id := range ids {
					rewriteNativeCheckpoint(t, f, id, func(r *Run, snap *Snapshot) { r.NativePlanSHA = ""; snap.NativePlan = nil; snap.Version = 1 })
				}
			}
			before := 0
			if err := f.store.db.QueryRow("SELECT total_changes()").Scan(&before); err != nil {
				t.Fatal(err)
			}
			if err := f.store.Recover(t.Context()); err == nil {
				t.Fatal("corrupt family entered recovery")
			}
			owner, err := ownership.Own(f.store.Dir)
			if err != nil {
				t.Fatal(err)
			}
			defer owner.Close()
			destination := filepath.Join(t.TempDir(), "recovery.tar.gz")
			if err = f.store.RecoveryBundle(t.Context(), destination, owner); err == nil {
				t.Fatal("corrupt family exported")
			}
			if _, err = os.Stat(destination); !os.IsNotExist(err) {
				t.Fatal("rejected export created destination", err)
			}
			after := 0
			if err = f.store.db.QueryRow("SELECT total_changes()").Scan(&after); err != nil || before != after {
				t.Fatal("corrupt recovery/export mutated state", before, after, err)
			}
		})
	}
}

func TestNativeBoundVerifiedFamilyExportAndLegacyFilenameRemainSupported(t *testing.T) {
	f := nativeRetentionFixture(t)
	f.store.configureNativePlanVerifier(f.engine)
	owner, err := ownership.Own(f.store.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	destination := filepath.Join(t.TempDir(), "recovery.tar.gz")
	if err = f.store.RecoveryBundle(t.Context(), destination, owner); err != nil {
		t.Fatal("verified retained family export refused", err)
	}
	legacy := &Run{Version: 1, ID: randomID(), Status: RunStatusSucceeded}
	snap := Snapshot{Version: 1, Metadata: map[string]any{"origin_run_id": legacy.ID}}
	if err = f.store.Admit(t.Context(), legacy, snap); err != nil {
		t.Fatal(err)
	}
	bundle, err := f.store.CaptureAssetBundle(t.Context(), legacy.ID, []AssetInput{{Path: "native-plan.json", Mode: 0600, Data: []byte(`{"ordinary":"historical helper"}`)}})
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.db.Exec("INSERT INTO helper_assets(origin_id,id,manifest) VALUES(?,?,?)", legacy.ID, bundle.ID, manifest); err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.db.Exec("INSERT INTO run_helper_assets(run_id,asset_origin,asset_id) VALUES(?,?,?)", legacy.ID, legacy.ID, bundle.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.store.Load(t.Context(), legacy.ID); err != nil {
		t.Fatal("ordinary historical helper filename rejected", err)
	}
}
