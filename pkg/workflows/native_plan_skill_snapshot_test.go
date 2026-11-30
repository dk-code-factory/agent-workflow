package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Small actual captured selections exercise the complete bound representation;
// repeated source bytes and ordinary per-worker JSON are separate contracts.
func compactSelectedSnapshotFixture(t *testing.T, count int) (*NativePlanCapture, *planProjectionRunner, Run, Snapshot) {
	t.Helper()
	step := `{uses: agent/run, with: {agent: reviewer, prompt: Review, skill: {input: selected, resources: [notes], evidence: {invocation: required}}}}`
	workflow := `on: {workflow_call: {inputs: {selected: {type: skill, required: true}}}}
jobs:
  direct:
    steps: [` + strings.TrimSuffix(strings.Repeat(step+",", count), ",") + `]
  catalog:
    steps: [{uses: agent/run, with: {agent: {definitions: {review: reviewer}, select: review}, prompt: Review, skill: {input: selected, resources: [notes], evidence: {invocation: required}}}}]
`
	sources := nativePlanCapturedSources(workflow, "name: reviewer\ndescription: Review\ninstructions: Review\nmodel: fixture-model\n")
	sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "capture/SKILL.md", Mode: 0644, Data: []byte("---\nname: review\ndescription: Review\n---\nReview\n")}})
	for i := 0; i < 128; i++ {
		sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: fmt.Sprintf("capture/notes/%03d.txt", i), Mode: 0644, Data: []byte("retained note")}})
	}
	selection := NativePlanSelection{Classification: "nonsecret", Workspace: t.TempDir(), Inputs: map[string]any{"selected": map[string]any{"directory": "/declared/review"}}, Skills: []NativePlanSkill{{Input: "selected", Prefix: "capture"}}}
	capture, err := CaptureNativePlan(t.Context(), sources, selection)
	if err != nil {
		t.Fatal(err)
	}
	runner := &planProjectionRunner{}
	origin := randomID()
	all, skills, err := capture.executionProjection(t.Context(), "workflows/main.yml", origin, runner.controls())
	if err != nil {
		t.Fatal(err)
	}
	snap, err := snapshotFor(all, RunRequest{Inputs: selection.Inputs, skillInputs: SkillInputIdentities(skills), Metadata: map[string]any{"origin_run_id": origin}, nativePlanBinding: &NativePlanBinding{Version: 1, SHA256: capture.Record().Identity}}, nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	return capture, runner, Run{ID: origin, OriginID: origin, WorkflowRef: "workflows/main.yml", NativePlanSHA: capture.Record().Identity}, snap
}

func TestNativeBoundSnapshotSelectedAssetsRemainCompact(t *testing.T) {
	_, _, _, one := compactSelectedSnapshotFixture(t, 1)
	capture, runner, run, snap := compactSelectedSnapshotFixture(t, 12)
	small, err := json.Marshal(one)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > len(small)+11*4096 {
		t.Fatal("bound evidence repeats full asset manifests", len(raw), len(small))
	}
	defs, err := compactNativeDefinitions(t.Context(), snap.Definitions)
	if err != nil {
		t.Fatal(err)
	}
	if defs.Skills == nil || len(defs.Skills.Bindings) != 1 || len(defs.Skills.Assets) != 130 {
		t.Fatal("shared entry/catalog manifests not interned")
	}
	var restored Snapshot
	if err = decodeJSONWithNumbers(raw, &restored); err != nil {
		t.Fatal(err)
	}
	first := restored.Definitions["workflows/main.yml"].Jobs["direct"].Steps[0].Skill
	second := restored.Definitions["workflows/main.yml"].Jobs["direct"].Steps[1].Skill
	for _, w := range restored.Definitions {
		for _, job := range w.Jobs {
			for _, step := range job.Steps {
				bindings := []*SkillBinding{}
				if step.Skill != nil {
					bindings = append(bindings, &step.Skill.Binding)
				}
				for _, binding := range step.SkillAdmissions {
					bindings = append(bindings, binding)
				}
				for _, binding := range bindings {
					entries, err := binding.Assets.ManifestEntries()
					if err != nil || len(entries) != 130 || len(binding.Assets.Entries) != 0 || binding.Assets.nativePlanAssets == nil {
						t.Fatal("retained expanded manifest or lost hydration", err)
					}
				}
			}
		}
	}
	if first.ID != skillPlanID(first) || second.ID != skillPlanID(second) {
		t.Fatal("full control identity changed")
	}
	if err = capture.VerifySnapshot(t.Context(), "workflows/main.yml", run, restored, runner.controls()); err != nil {
		t.Fatal("actual source projection no longer verifies", err)
	}
	before, err := admittedBoundFingerprint(snap.Definitions, nil, runtimeexec.Policy{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	after, err := admittedBoundFingerprint(restored.Definitions, nil, runtimeexec.Policy{}, nil)
	if err != nil || before != after {
		t.Fatal("roundtrip changed compact fingerprint", err)
	}
	recorder := &compactAdmissionRecorder{}
	if err = (redactedStore{Journal: recorder, secrets: map[string]string{"unused": "absent credential"}}).Admit(t.Context(), &run, restored); err != nil || recorder.admissions != 1 {
		t.Fatal("compact skill redaction changed admitted values", err)
	}
	if err = (redactedStore{Journal: recorder, secrets: map[string]string{"literal": "notes/000.txt"}}).Admit(t.Context(), &run, restored); err == nil || recorder.admissions != 1 {
		t.Fatal("asset table bypassed credential scan")
	}
	// Worker JSON intentionally retains the pre-existing full manifest format.
	worker, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	var ordinary SkillInvocation
	if err = decodeJSONWithNumbers(worker, &ordinary); err != nil || len(ordinary.Binding.Assets.Entries) != 130 || ordinary.Binding.Assets.nativePlanAssets != nil || ordinary.ID != skillPlanID(&ordinary) {
		t.Fatal("worker JSON contract changed", err)
	}
	legacy, err := json.Marshal(ordinary)
	if err != nil || !bytes.Equal(worker, legacy) {
		t.Fatal("ordinary manifest serialization changed", err)
	}
	entries, err := first.Binding.Assets.ManifestEntries()
	if err != nil {
		t.Fatal(err)
	}
	entries[0].Mode = 0
	other, err := second.Binding.Assets.ManifestEntries()
	if err != nil || other[0].Mode == 0 {
		t.Fatal("hydration shared mutable entries", err)
	}
	first.Resources[0] = "changed"
	first.Binding.Assets.OriginID = "changed"
	if second.Resources[0] != "notes" || second.Binding.Assets.OriginID != run.ID {
		t.Fatal("mutable occurrence controls shared")
	}
	after, err = admittedBoundFingerprint(restored.Definitions, nil, runtimeexec.Policy{}, nil)
	if err != nil || before == after {
		t.Fatal("mutated occurrence omitted from fingerprint", err)
	}
	if runner.preflights != 0 || runner.secretReads != 0 {
		t.Fatal("pure snapshot fixture invoked runtime")
	}
}

func TestNativeBoundSnapshotSelectedReferencesRejectCorruption(t *testing.T) {
	for _, variant := range []string{"missing-table", "missing-binding", "changed-entry", "unknown-reference", "inline-binding", "unused-binding"} {
		t.Run(variant, func(t *testing.T) {
			_, _, _, snap := compactSelectedSnapshotFixture(t, 2)
			defs, err := compactNativeDefinitions(t.Context(), snap.Definitions)
			if err != nil {
				t.Fatal(err)
			}
			job := defs.Workflows["workflows/main.yml"].Jobs["direct"]
			ref := job.Steps[0].Skill.BindingReference
			switch variant {
			case "missing-table":
				defs.Skills = nil
			case "missing-binding":
				delete(defs.Skills.Bindings, ref)
			case "changed-entry":
				defs.Skills.Assets[0].Mode = 0
			case "unknown-reference":
				job.Steps[0].Skill.BindingReference = strings.Repeat("0", 64)
			case "inline-binding":
				job.Steps[0].Skill.SkillInvocation.Binding = SkillBinding{Name: "hidden"}
			case "unused-binding":
				binding, err := defs.Skills.Binding(ref)
				if err != nil {
					t.Fatal(err)
				}
				binding.Assets.OriginID = randomID()
				defs.Skills.Add(*binding)
			}
			defs.Workflows["workflows/main.yml"].Jobs["direct"] = job
			if _, err = defs.hydrate(); err == nil {
				t.Fatal("corrupt skill reference accepted")
			}
		})
	}
}

func TestNativeBoundSkillAdmissionSharesCaptureWithoutSkippingPersistOrPreflight(t *testing.T) {
	capture, runner, run, snap := compactSelectedSnapshotFixture(t, 12)
	all, err := (&Executor{}).loadCaptured(t.Context(), capture, "workflows/main.yml", runner.AdmitNativeTask, runner.AdmitNativeOutput)
	if err != nil {
		t.Fatal(err)
	}
	skills, err := capturedOwnedPlanSkills(t.Context(), all["workflows/main.yml"], snap.Inputs, capture.sources, capture.selection)
	if err != nil {
		t.Fatal(err)
	}
	store := retainedAssetStore(t)
	e := &Executor{Store: store, Agents: runner, WorkspaceDir: capture.selection.Workspace, bundleOrigin: run.ID, nativePlan: &NativePlanExecution{Capture: capture}}
	req := RunRequest{Ref: "workflows/main.yml", Inputs: snap.Inputs, SkillSources: skills}
	if err = e.admitSkills(t.Context(), all, &req); err != nil {
		t.Fatal(err)
	}
	if runner.preflights != 12 {
		t.Fatal("cached capture skipped occurrence preflight", runner.preflights)
	}
	steps := all["workflows/main.yml"].Jobs["direct"].Steps
	first := steps[0].Skill.Binding.Assets
	for _, step := range steps {
		bundle := step.Skill.Binding.Assets
		if bundle.nativePlanAssets == nil || len(bundle.Entries) != 0 || bundle == first && step.Skill != steps[0].Skill || bundle.nativePlanAssets.table != first.nativePlanAssets.table {
			t.Fatal("bound executor retained copies or shared mutable headers")
		}
		if err = store.VerifyAssetBundle(bundle); err != nil {
			t.Fatal("persisted projection missing", err)
		}
	}
	if !JSONValuesEqual(all, snap.Definitions) {
		t.Fatal("bound cache changed complete ordinary admission values")
	}
	// Warm this exact source/selection/persistence key and prove that the
	// identical uncanceled request is a hit before probing hit cancellation.
	cache := &nativeBoundSkillBindings{table: &NativePlanSkillBindings{}, keys: map[string]string{}}
	selection := &SkillSelection{Resources: append([]string(nil), steps[0].Skill.Resources...)}
	persisted := 0
	warm, err := cache.capture(t.Context(), skills["selected"], selection, true, func() (*SkillBinding, error) {
		persisted++
		binding := steps[0].Skill.Binding
		return &binding, nil
	})
	if err != nil || warm == nil || persisted != 1 || len(cache.keys) != 1 || len(cache.table.Bindings) != 1 {
		t.Fatal("failed to warm actual selected binding", err, persisted)
	}
	hit, err := cache.capture(t.Context(), skills["selected"], selection, true, func() (*SkillBinding, error) {
		t.Fatal("identical warmed binding called persistence")
		return nil, nil
	})
	if err != nil || hit == nil || !JSONValuesEqual(warm, hit) || persisted != 1 {
		t.Fatal("identical selected binding was not a cache hit", err, persisted)
	}
	beforeTable, err := json.Marshal(cache.table)
	if err != nil {
		t.Fatal(err)
	}
	beforeKeys := map[string]string{}
	for key, value := range cache.keys {
		beforeKeys[key] = value
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if binding, err := cache.capture(ctx, skills["selected"], selection, true, func() (*SkillBinding, error) {
		t.Fatal("cancelled cache hit called persistence")
		return nil, nil
	}); err != context.Canceled || binding != nil {
		t.Fatal("cancelled cache hit admitted", binding, err)
	}
	afterTable, err := json.Marshal(cache.table)
	if err != nil || !bytes.Equal(beforeTable, afterTable) || !reflect.DeepEqual(beforeKeys, cache.keys) || persisted != 1 {
		t.Fatal("cancelled cache hit mutated bindings or persisted", err, persisted)
	}
	ordinary := *first
	entries, err := first.ManifestEntries()
	if err != nil {
		t.Fatal(err)
	}
	ordinary.Entries, ordinary.nativePlanAssets = entries, nil
	full, err := json.Marshal(ordinary)
	if err != nil {
		t.Fatal(err)
	}
	view, err := json.Marshal(first)
	if err != nil || !bytes.Equal(full, view) {
		t.Fatal("ordinary asset contract changed", err)
	}
	if reflect.DeepEqual(first, &ordinary) {
		t.Fatal("fixture failed to exercise compact view")
	}
}

// Use the ordinary durable supplied-skill fake; no external provider/runtime is
// started. The bound engine checks exact capture and envelope before admission.
type boundSelectedEngine struct {
	*suppliedSession
	source string
}

func (r *boundSelectedEngine) AdmitNativeOutput(*AgentOutputContract) error { return nil }
func (r *boundSelectedEngine) NativePlanControls(ctx context.Context, c *NativePlanCapture, raw json.RawMessage) (NativePlanStructuralControls, json.RawMessage, runtimeexec.Policy, error) {
	if ctx.Err() != nil || c.Record().Identity != r.source || string(raw) != `{"fixture":"selected-boundary"}` {
		return NativePlanStructuralControls{}, nil, runtimeexec.Policy{}, nativePlanInvalid()
	}
	return NativePlanStructuralControls{Task: r.AdmitNativeTask, Output: r.AdmitNativeOutput, Skill: r.AdmitSkillTask}, nil, runtimeexec.Policy{}, nil
}
func (r *boundSelectedEngine) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	controls, _, _, err := r.NativePlanControls(ctx, c, raw)
	if err != nil || run.NativePlanSHA != r.source || snap.NativePlan == nil || snap.NativePlan.SHA256 != r.source || snap.Roles != nil || snap.Parallel != 4 || snap.Package != nil || len(snap.Event) != 0 || len(snap.SecretRefs) != 0 || len(snap.ActionContracts) != 0 || !JSONValuesEqual(snap.Metadata, map[string]any{"origin_run_id": run.OriginID}) {
		return nativePlanInvalid()
	}
	return c.VerifySnapshot(ctx, "workflows/main.yml", run, snap, controls)
}
func TestNativeBoundSelectedSkillRunsAndResumesRetainedAssets(t *testing.T) {
	for _, mode := range []string{"run", "prepare-resume"} {
		t.Run(mode, func(t *testing.T) {
			e, store, fake := skillExecutorFixture(t, skillWorkflow, false)
			directory, inputs := suppliedSkillFixture(t)
			data, err := os.ReadFile(filepath.Join(e.WorkspaceDir, "workflows/reviewer.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			sources := []NativePlanSource{{Classification: "nonsecret", Input: AssetInput{Path: "workflows/main.yml", Mode: 0644, Data: []byte(skillWorkflow)}}, {Classification: "nonsecret", Input: AssetInput{Path: "workflows/reviewer.yaml", Mode: 0600, Data: data}}}
			for _, name := range []string{"SKILL.md", "reference.txt", "unselected.txt"} {
				data, err := os.ReadFile(filepath.Join(directory, name))
				if err != nil {
					t.Fatal(err)
				}
				sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "capture/" + name, Mode: 0640, Data: data}})
			}
			capture, err := CaptureNativePlan(t.Context(), sources, NativePlanSelection{Classification: "nonsecret", Workspace: e.WorkspaceDir, Inputs: inputs, Skills: []NativePlanSkill{{Input: "selected", Prefix: "capture"}}})
			if err != nil {
				t.Fatal(err)
			}
			engine := &boundSelectedEngine{suppliedSession: fake, source: capture.Record().Identity}
			e.Agents = engine
			// A separate ordinary supervisor uses the actual bound capacity; never
			// mutate the fixture's already-running manager or its existing worker JSON.
			slots := make(chan struct{}, 4)
			capacity := &Capacity{Slots: slots}
			workers := &WorkerManager{Store: store, Slots: slots, Capacity: capacity, Factory: func(context.Context, string, string, []string) (SessionRunner, []string, map[string]string, error) {
				return fake, nil, nil, nil
			}}
			if err = workers.Init(t.Context()); err != nil {
				t.Fatal(err)
			}
			serveWorkers(t, workers)
			e.Workers = workers
			e.Slots = slots
			e.Capacity = capacity
			e.BeforeFinalize = workers.StopRun
			e.MaxParallel = 4
			if err = os.RemoveAll(directory); err != nil {
				t.Fatal(err)
			}
			if err = os.RemoveAll(filepath.Join(e.WorkspaceDir, "workflows")); err != nil {
				t.Fatal(err)
			}
			req := RunRequest{Ref: "workflows/main.yml", Inputs: inputs, NativePlan: &NativePlanExecution{ExpectedIdentity: engine.source, Entry: "workflows/main.yml", Capture: capture, Engine: json.RawMessage(`{"fixture":"selected-boundary"}`)}}
			var run *Run
			var preparedSkills map[string]string
			if mode == "run" {
				run, err = e.Run(t.Context(), req)
			} else {
				run, err = e.Prepare(t.Context(), req)
				if err == nil {
					_, prepared, loadErr := store.Load(t.Context(), run.ID)
					if loadErr != nil || len(prepared.SkillInputs) != 1 {
						t.Fatal("prepare lost captured skill identities", prepared.SkillInputs, loadErr)
					}
					preparedSkills = prepared.SkillInputs
					run, err = e.Resume(t.Context(), run.ID, nil, false)
				}
			}
			if err != nil || run == nil || run.Status != RunStatusSucceeded {
				t.Fatal("captured selected skill failed", run, err)
			}
			_, snap, err := store.Load(t.Context(), run.ID)
			if err != nil {
				t.Fatal(err)
			}
			if preparedSkills != nil && !reflect.DeepEqual(preparedSkills, snap.SkillInputs) {
				t.Fatal("resume changed the trusted entry skill identities", preparedSkills, snap.SkillInputs)
			}
			plan := snap.Definitions["workflows/main.yml"].Jobs["work"].Steps[0].Skill
			if plan == nil || len(plan.Binding.Assets.Entries) != 0 || plan.Binding.Assets.nativePlanAssets == nil || plan.ID != skillPlanID(plan) {
				t.Fatal("store lost compact complete skill identity")
			}
			if _, err = store.SkillAssets(t.Context(), run.ID, plan); err != nil {
				t.Fatal("actual retained skill verification failed", err)
			}
			fake.mu.Lock()
			count := len(fake.requests)
			fake.mu.Unlock()
			if count != 1 {
				t.Fatal("selected task not executed exactly once", count)
			}
			if err = store.verifyAllNativePlans(t.Context()); err != nil {
				t.Fatal("completed selected family did not verify", err)
			}
		})
	}
}
