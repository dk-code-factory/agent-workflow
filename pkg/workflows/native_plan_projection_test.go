package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type planProjectionRunner struct {
	AgentRunner
	calls       []string
	deny        string
	preflights  int
	secretReads int
}

func (r *planProjectionRunner) AdmitNativeTask(d *AgentDefinition) (*AgentDefinition, error) {
	r.calls = append(r.calls, d.Name)
	if r.deny == d.Name {
		return nil, errors.New("PROJECTION_PRIVATE_CANARY")
	}
	copy := *d
	copy.Model = "fixture-model"
	return &copy, nil
}
func (r *planProjectionRunner) AdmitNativeOutput(*AgentOutputContract) error {
	if r.deny == "output" {
		return errors.New("PROJECTION_PRIVATE_CANARY")
	}
	return nil
}
func (r *planProjectionRunner) AdmitSkillTask(s *SkillInvocation) (*SkillInvocation, error) {
	if r.deny == "skill" {
		return nil, errors.New("PROJECTION_PRIVATE_CANARY")
	}
	copy := *s
	copy.Profile, copy.Model = "fixture/skill-v1", "fixture-model"
	if r.deny == "assets" {
		copy.Binding.Assets = nil
	}
	if r.deny == "nil-skill" {
		return nil, nil
	}
	return &copy, nil
}
func (r *planProjectionRunner) SkillTaskPreflight(context.Context, *SkillInvocation, string) error {
	r.preflights++
	if r.deny == "preflight" {
		return errors.New("ordinary preflight refusal")
	}
	return nil
}
func (r *planProjectionRunner) SecretValues() map[string]string {
	r.secretReads++
	return map[string]string{"ambient": "PROJECTION_PRIVATE_SECRET_CANARY"}
}
func (r *planProjectionRunner) controls() NativePlanStructuralControls {
	return NativePlanStructuralControls{Task: r.AdmitNativeTask, Output: r.AdmitNativeOutput, Skill: r.AdmitSkillTask}
}

type planProjectionFixture struct {
	capture                    *NativePlanCapture
	runner                     *planProjectionRunner
	root, child, grandchild    Run
	snap, childSnap, grandSnap Snapshot
	sources                    []NativePlanSource
	selection                  NativePlanSelection
}

func nativeProjectionFixture(t *testing.T) planProjectionFixture {
	t.Helper()
	workspace := t.TempDir()
	directory, inputs := suppliedSkillFixture(t)
	files := map[string]string{
		"workflows/main.yml": `on: {workflow_call: {inputs: {selected: {type: skill, required: true}, count: {type: number, default: 7}, choice: {type: string, default: a}}}}
jobs:
  direct:
    steps:
      - uses: agent/run
        with: {agent: a.yaml, prompt: Review, skill: {input: selected, arguments: 'Count ${{ inputs.count }}', resources: [reference.txt], evidence: {invocation: required}}}
  catalog:
    steps:
      - uses: agent/run
        with: {agent: {definitions: {a: a.yaml, b: b.yaml}, select: '${{ inputs.choice }}'}, prompt: Review, skill: {input: selected, resources: [reference.txt], evidence: {invocation: required}}}
  call:
    uses: workflows/reuse.yml
    with: {selected: '${{ inputs.selected }}', count: '${{ inputs.count }}'}
`,
		"workflows/reuse.yml": `on: {workflow_call: {inputs: {selected: {type: skill, required: true}, count: {type: number, default: 11}}}}
jobs:
  nested:
    uses: workflows/leaf.yml
    with: {count: '${{ inputs.count }}'}
  work:
    steps:
      - uses: agent/run
        with: {agent: {definitions: {a: a.yaml, b: b.yaml}, select: a}, prompt: Review, skill: {input: selected, arguments: 'Child ${{ inputs.count }}', resources: [reference.txt], evidence: {invocation: required}}}
`,
		"workflows/leaf.yml": "on: {workflow_call: {inputs: {count: {type: number, default: 13}}}}\njobs: {work: {steps: [{run: echo dormant, shell: sh}]}}\n",
		"workflows/a.yaml":   "name: alpha\ndescription: Alpha\ninstructions: Review\nmodel: fixture-model\n",
		"workflows/b.yaml":   "name: beta\ndescription: Beta\ninstructions: Review\nmodel: fixture-model\n",
	}
	var sources []NativePlanSource
	for name, data := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(workspace, name)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workspace, name), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
		sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: name, Mode: 0644, Data: []byte(data)}})
	}
	ordinarySources, err := CaptureSkillDirectory(t.Context(), directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, asset := range ordinarySources.Entries {
		asset.Path = "capture/" + strings.TrimPrefix(asset.Path, "skills/probe/")
		sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: asset})
	}
	selection := NativePlanSelection{Classification: "nonsecret", Inputs: inputs, Workspace: workspace, Skills: []NativePlanSkill{{Input: "selected", Prefix: "capture"}}}
	capture, err := CaptureNativePlan(t.Context(), sources, selection)
	if err != nil {
		t.Fatal(err)
	}
	runner := &planProjectionRunner{}
	origin := randomID()
	e := &Executor{WorkspaceDir: workspace, Agents: runner, Store: retainedAssetStore(t), bundleOrigin: origin}
	all, err := e.Load("workflows/main.yml")
	if err != nil {
		t.Fatal(err)
	}
	req := RunRequest{Ref: "workflows/main.yml", Inputs: inputs, Metadata: map[string]any{"origin_run_id": origin}}
	// This is ordinary admission: real capture, durable asset persistence and
	// the ordinary runtime-preflight adapter, with no provider execution.
	if err := e.admitSkills(t.Context(), all, &req); err != nil {
		t.Fatal(err)
	}
	if runner.preflights != 1 {
		t.Fatal("ordinary literal skill preflight changed", runner.preflights)
	}
	// Ordinary host loading records absolute source names. Captured loading
	// records their exact declared workspace-relative names; convert only these
	// known definition Source fields as in the existing loader equivalence test.
	for _, w := range all {
		for id, job := range w.Jobs {
			job.Steps, err = mapSteps(job.Steps, "", func(step Step) (Step, error) {
				definitions := []*AgentDefinition{step.Definition}
				for _, d := range step.Definitions {
					definitions = append(definitions, d)
				}
				for _, d := range definitions {
					if d != nil {
						d.Source, err = filepath.Rel(workspace, d.Source)
						if err != nil {
							return step, err
						}
						d.Source = filepath.ToSlash(d.Source)
					}
				}
				return step, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			w.Jobs[id] = job
		}
	}
	snap, err := snapshotFor(all, req, json.RawMessage(`{"fixture":"runner-owned"}`), 4)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := resolveInputs(all[req.Ref].On.WorkflowCall, req.Inputs, nil)
	if err != nil {
		t.Fatal(err)
	}
	args, err := renderMap(all[req.Ref].Jobs["call"].With, expressionContext{Inputs: resolved})
	if err != nil {
		t.Fatal(err)
	}
	childSnap, err := snapshotFor(all, RunRequest{Inputs: args, Metadata: req.Metadata}, snap.Roles, 4)
	if err != nil {
		t.Fatal(err)
	}
	childSnap.ReusableInvocation = &reusableInvocation{ParentRunID: origin, JobID: "call", Iteration: 1}
	root := Run{ID: origin, WorkflowRef: req.Ref}
	child := Run{ID: reusableChildID(origin, "call", 1), WorkflowRef: "workflows/reuse.yml"}
	childInputs, err := resolveInputs(all[child.WorkflowRef].On.WorkflowCall, args, nil)
	if err != nil {
		t.Fatal(err)
	}
	leafInputs, err := renderMap(all[child.WorkflowRef].Jobs["nested"].With, expressionContext{Inputs: childInputs})
	if err != nil {
		t.Fatal(err)
	}
	grandSnap, err := snapshotFor(all, RunRequest{Inputs: leafInputs, Metadata: req.Metadata}, snap.Roles, 4)
	if err != nil {
		t.Fatal(err)
	}
	grandSnap.ReusableInvocation = &reusableInvocation{ParentRunID: child.ID, JobID: "nested", Iteration: 1}
	grandchild := Run{ID: reusableChildID(child.ID, "nested", 1), WorkflowRef: "workflows/leaf.yml"}
	// Every later verification receives only captured bytes, never these paths.
	for _, name := range []string{workspace, directory} {
		if err := os.RemoveAll(name); err != nil {
			t.Fatal(err)
		}
	}
	return planProjectionFixture{capture, runner, root, child, grandchild, snap, childSnap, grandSnap, sources, selection}
}

func TestNativePlanProjectionMatchesOrdinarySkillAndCallAdmission(t *testing.T) {
	f := nativeProjectionFixture(t)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "PROJECTION_AMBIENT_CANARY")
	f.runner.deny = "preflight" // The ordinary adapter would now refuse it.
	secretReads := f.runner.secretReads
	for _, s := range []struct {
		run  Run
		snap Snapshot
	}{{f.root, f.snap}, {f.child, f.childSnap}, {f.grandchild, f.grandSnap}} {
		if err := f.capture.VerifySnapshot(t.Context(), "workflows/main.yml", s.run, s.snap, f.runner.controls()); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.snap.SkillInputs) != 1 || len(f.childSnap.SkillInputs) != 0 {
		t.Fatal("entry skill identity forwarding changed")
	}
	if f.runner.preflights != 1 || f.runner.secretReads != secretReads {
		t.Fatal("projection invoked runtime preflight or ambient secret lookup", f.runner.preflights, f.runner.secretReads, secretReads)
	}
	if _, err := os.Lstat(f.selection.Workspace); !os.IsNotExist(err) {
		t.Fatal("projection reopened or created original workspace", err)
	}
	before := f.capture.Record()
	mutatedFiles, mutatedDirectories := 0, 0
	for i := range f.sources {
		input := &f.sources[i].Input
		if input.Mode.IsDir() {
			if len(input.Data) != 0 {
				t.Fatal("captured directory unexpectedly has file bytes", input.Path)
			}
			input.Mode ^= 0100
			mutatedDirectories++
		} else {
			if len(input.Data) == 0 {
				t.Fatal("ownership fixture needs nonempty file bytes", input.Path)
			}
			input.Data[0] = '!'
			mutatedFiles++
		}
	}
	if mutatedFiles == 0 || mutatedDirectories == 0 {
		t.Fatal("ownership fixture lost file or directory source coverage", mutatedFiles, mutatedDirectories)
	}
	f.selection.Inputs["selected"] = map[string]any{"directory": "/foreign"}
	view := f.capture.Record()
	view.Sources[0].Input.Data[0] = '!'
	if !reflect.DeepEqual(before, f.capture.Record()) {
		t.Fatal("caller source bytes, directory metadata or record view changed the capture")
	}
	f.snap.Definitions["workflows/main.yml"].Jobs["direct"].Steps[0].Skill.Profile = "mutated-view"
	if err := f.capture.VerifySnapshot(t.Context(), "workflows/main.yml", f.child, f.childSnap, f.runner.controls()); err == nil {
		t.Fatal("shared changed definitions were accepted")
	}
	// Detached snapshots rebuilt from retained original bytes stay equivalent.
	var child Snapshot
	b, err := json.Marshal(f.childSnap)
	if err != nil {
		t.Fatal(err)
	}
	if err := decodeJSONWithNumbers(b, &child); err != nil {
		t.Fatal(err)
	}
	child.Definitions["workflows/main.yml"].Jobs["direct"].Steps[0].Skill.Profile = "fixture/skill-v1"
	if err := f.capture.VerifySnapshot(t.Context(), "workflows/main.yml", f.child, child, f.runner.controls()); err != nil {
		t.Fatal("caller mutation changed capture", err)
	}
}

func TestNativePlanProjectionRejectsCoherentSnapshotAndAncestryChanges(t *testing.T) {
	for _, variant := range []string{"definition-hash", "unselected-member-hash", "raw-default", "child-raw", "root-skill-identity", "child-skill-identity", "skill-profile-hash", "skill-assets-hash", "late-admission-hash", "run-id", "workflow", "origin", "parent", "job", "iteration", "root-edge", "grandparent"} {
		t.Run(variant, func(t *testing.T) {
			f := nativeProjectionFixture(t)
			run, snap := f.root, f.snap
			if strings.HasPrefix(variant, "child-") || variant == "parent" || variant == "job" || variant == "iteration" {
				run, snap = f.child, f.childSnap
			}
			if variant == "grandparent" {
				run, snap = f.grandchild, f.grandSnap
			}
			switch variant {
			case "definition-hash":
				snap.Definitions["workflows/main.yml"].Jobs["direct"].Steps[0].Definition.DeveloperInstructions = "foreign"
			case "unselected-member-hash":
				snap.Definitions["workflows/main.yml"].Jobs["catalog"].Steps[0].Definitions["b"].Model = "foreign"
			case "raw-default":
				snap.Inputs = cloneJSONValue(snap.Inputs).(map[string]any)
				snap.Inputs["count"] = json.Number("7")
			case "child-raw":
				snap.Inputs["count"] = json.Number("8")
			case "root-skill-identity":
				snap.SkillInputs["selected"] = "foreign"
			case "child-skill-identity":
				snap.SkillInputs = f.snap.SkillInputs
			case "skill-profile-hash":
				snap.Definitions["workflows/main.yml"].Jobs["direct"].Steps[0].Skill.Profile = "foreign"
			case "skill-assets-hash":
				snap.Definitions["workflows/main.yml"].Jobs["direct"].Steps[0].Skill.Binding.Assets.OriginID = randomID()
			case "late-admission-hash":
				for _, binding := range snap.Definitions["workflows/main.yml"].Jobs["catalog"].Steps[0].SkillAdmissions {
					binding.SourceDigest = strings.Repeat("b", 64)
				}
			case "run-id":
				run.ID = randomID()
			case "workflow":
				run.WorkflowRef = "workflows/reuse.yml"
			case "origin":
				snap.Metadata["origin_run_id"] = randomID()
			case "parent":
				snap.ReusableInvocation.ParentRunID = randomID()
			case "job":
				snap.ReusableInvocation.JobID = "absent"
			case "iteration":
				snap.ReusableInvocation.Iteration = 0
			case "grandparent":
				snap.ReusableInvocation.ParentRunID = f.root.ID
			case "root-edge":
				snap.ReusableInvocation = &reusableInvocation{ParentRunID: f.root.ID, JobID: "call", Iteration: 1}
			}
			// A matching changed hash is not evidence for changed definitions.
			for ref, w := range snap.Definitions {
				snap.Hashes[ref] = actionHash(w)
			}
			if err := f.capture.VerifySnapshot(t.Context(), "workflows/main.yml", run, snap, f.runner.controls()); err == nil || err.Error() != "invalid_retained_native_plan" {
				t.Fatal("changed projection accepted or leaked", err)
			}
		})
	}
}

func TestNativePlanProjectionDenialsArePureAndFixed(t *testing.T) {
	for _, variant := range []string{"alpha", "beta", "output", "skill", "assets", "nil-skill", "nil-task", "nil-output", "nil-control", "nil-capture", "canceled", "missing-source", "dynamic"} {
		t.Run(variant, func(t *testing.T) {
			f := nativeProjectionFixture(t)
			controls := f.runner.controls()
			capture := f.capture
			ctx := t.Context()
			switch variant {
			case "nil-task":
				controls.Task = nil
			case "nil-output":
				controls.Output = nil
			case "nil-control":
				controls.Skill = nil
			case "nil-capture":
				capture = nil
			case "canceled":
				c, cancel := context.WithCancel(ctx)
				cancel()
				ctx = c
			case "missing-source", "dynamic":
				record := capture.Record()
				for i := range record.Sources {
					if record.Sources[i].Input.Path == "workflows/main.yml" {
						if variant == "missing-source" {
							record.Sources[i].Input.Path = "workflows/missing.yml"
						} else {
							record.Sources[i].Input.Data = []byte(strings.Replace(string(record.Sources[i].Input.Data), "  direct:\n", "  direct:\n    if: '${{ inputs.choice }}'\n", 1))
						}
					}
				}
				var err error
				capture, err = CaptureNativePlan(ctx, record.Sources, record.Selection)
				if err != nil {
					t.Fatal(err)
				}
			default:
				f.runner.deny = variant
			}
			if err := capture.VerifySnapshot(ctx, "workflows/main.yml", f.root, f.snap, controls); (variant == "canceled" && !errors.Is(err, context.Canceled)) || (variant != "canceled" && (err == nil || err.Error() != "invalid_retained_native_plan")) {
				t.Fatal("unsupported projection accepted or leaked", err)
			}
			if f.runner.preflights != 1 {
				t.Fatal("pure denial invoked preflight")
			}
		})
	}
}
