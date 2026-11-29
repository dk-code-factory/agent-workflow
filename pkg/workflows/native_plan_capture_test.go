package workflows

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type captureAdmissionProbe struct {
	AgentRunner
	calls []string
	deny  string
}

func (p *captureAdmissionProbe) AdmitNativeOutput(*AgentOutputContract) error {
	p.calls = append(p.calls, "output")
	return nil
}
func (p *captureAdmissionProbe) AdmitNativeTask(d *AgentDefinition) (*AgentDefinition, error) {
	p.calls = append(p.calls, d.Name)
	if d.Name == p.deny {
		return nil, errors.New("denied member")
	}
	copy := *d
	copy.Model = "selected-model"
	return &copy, nil
}

func capturedClosureFixture() []NativePlanSource {
	var sources []NativePlanSource
	for name, data := range map[string]string{
		"workflows/main.yml":  "jobs: {call: {uses: workflows/reuse.yml}}\n",
		"workflows/reuse.yml": "on: {workflow_call: {}}\njobs: {review: {steps: [{uses: agent/run, with: {agent: {definitions: {a: a.yaml, b: b.yaml}, select: a}, prompt: Review}}]}}\n",
		"workflows/a.yaml":    "name: alpha\ndescription: Alpha\ninstructions: Read\n",
		"workflows/b.yaml":    "name: beta\ndescription: Beta\ninstructions: Read\n",
	} {
		sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: name, Mode: 0644, Data: []byte(data)}})
	}
	return sources
}

func TestCapturedClosureAgreesWithOrdinaryDefinitionAdmission(t *testing.T) {
	root := t.TempDir()
	sources := capturedClosureFixture()
	for _, source := range sources {
		name := filepath.Join(root, source.Input.Path)
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, source.Input.Data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	probe := &captureAdmissionProbe{}
	e := &Executor{WorkspaceDir: root, Agents: probe, Ready: func(context.Context) error { t.Fatal("loader invoked readiness"); return nil }}
	ordinary, err := e.Load("workflows/main.yml")
	if err != nil {
		t.Fatal(err)
	}
	wantCalls := []string{"output", "alpha", "beta"}
	if !reflect.DeepEqual(probe.calls, wantCalls) {
		t.Fatal("ordinary admission order changed", probe.calls)
	}
	for _, d := range ordinary["workflows/reuse.yml"].Jobs["review"].Steps[0].Definitions {
		d.Source, err = filepath.Rel(root, d.Source)
		if err != nil {
			t.Fatal(err)
		}
		d.Source = filepath.ToSlash(d.Source)
	}
	capture, err := CaptureNativePlan(t.Context(), sources)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	} // Owned fixture only.
	probe.calls = nil
	actual, err := e.loadCaptured(t.Context(), capture, "workflows/main.yml", probe.AdmitNativeTask, probe.AdmitNativeOutput)
	if err != nil || !reflect.DeepEqual(actual, ordinary) || !reflect.DeepEqual(probe.calls, wantCalls) {
		t.Fatal("captured loader changed admitted closure", actual, ordinary, probe.calls, err)
	}
	actual["workflows/reuse.yml"].Jobs["review"].Steps[0].Definitions["a"].Model = "mutated"
	probe.deny = "beta" // Unselected members must still be admitted.
	if _, err := e.loadCaptured(t.Context(), capture, "workflows/main.yml", probe.AdmitNativeTask, probe.AdmitNativeOutput); err == nil || !strings.Contains(err.Error(), "denied member") {
		t.Fatal("unselected catalog member bypassed admission", err)
	}
	probe.deny = ""
	again, err := e.loadCaptured(t.Context(), capture, "workflows/main.yml", probe.AdmitNativeTask, probe.AdmitNativeOutput)
	if err != nil || !reflect.DeepEqual(again, ordinary) {
		t.Fatal("returned closure mutated capture", err)
	}
	probe.calls = nil
	outputDenied := errors.New("output denied")
	denyOutput := func(*AgentOutputContract) error { return outputDenied }
	if _, err := e.loadCaptured(t.Context(), capture, "workflows/main.yml", probe.AdmitNativeTask, denyOutput); !errors.Is(err, outputDenied) || err.Error() != "step step_1: output denied" || len(probe.calls) != 0 {
		t.Fatal("definition admission preceded output refusal", probe.calls, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := e.loadCaptured(ctx, capture, "workflows/main.yml", probe.AdmitNativeTask, probe.AdmitNativeOutput); err == nil || len(probe.calls) != 0 {
		t.Fatal("canceled captured loader entered admission", probe.calls, err)
	}
}

func TestCapturedClosureRefusesIncompleteAndMalformedDefinitions(t *testing.T) {
	for _, variant := range []string{"missing-workflow", "invalid-workflow", "missing-definition", "invalid-definition", "missing-call"} {
		t.Run(variant, func(t *testing.T) {
			var sources []NativePlanSource
			for _, source := range capturedClosureFixture() {
				if variant == "missing-workflow" && source.Input.Path == "workflows/reuse.yml" || variant == "missing-definition" && source.Input.Path == "workflows/b.yaml" {
					continue
				}
				if variant == "invalid-workflow" && source.Input.Path == "workflows/reuse.yml" {
					source.Input.Data = []byte("unknown: true")
				}
				if variant == "invalid-definition" && source.Input.Path == "workflows/b.yaml" {
					source.Input.Data = []byte("name: incomplete")
				}
				if variant == "missing-call" {
					source.Input.Data = []byte(strings.Replace(string(source.Input.Data), "on: {workflow_call: {}}\n", "", 1))
				}
				sources = append(sources, source)
			}
			capture, err := CaptureNativePlan(t.Context(), sources)
			if err != nil {
				t.Fatal(err)
			}
			if closure, err := (&Executor{}).loadCaptured(t.Context(), capture, "workflows/main.yml", nil, nil); err == nil || closure != nil {
				t.Fatal("invalid captured closure admitted", variant, closure, err)
			}
		})
	}
}

func TestNativePlanCaptureDetachesInputsSourcesRecordsAndReports(t *testing.T) {
	sources := capturedClosureFixture()
	selection := NativePlanSelection{Classification: "nonsecret", Inputs: map[string]any{"object": map[string]any{"name": "retained"}}, Workspace: "/absent-workspace"}
	capture, err := CaptureNativePlan(t.Context(), sources, selection)
	if err != nil {
		t.Fatal(err)
	}
	before := capture.Record()
	sources[0].Input.Data[0] = '!'
	selection.Inputs["object"].(map[string]any)["name"] = "mutated"
	view := capture.Record()
	view.Sources[0].Input.Data[0] = '!'
	view.Selection.Inputs["object"].(map[string]any)["name"] = "mutated"
	data, ok := capture.ReadFile("workflows/main.yml")
	if !ok {
		t.Fatal("missing captured file")
	}
	data[0] = '!'
	plan, err := capture.Inspect(t.Context(), "workflows/main.yml")
	if err != nil || len(plan.Tasks) != 1 {
		t.Fatal(plan, err)
	}
	plan.Sources.Entries[0].SHA256 = "mutated"
	plan.Tasks[0].Definition.Bytes = "mutated"
	if !reflect.DeepEqual(before, capture.Record()) {
		t.Fatal("caller-owned view changed retained source")
	}
	restored, err := RestoreNativePlan(t.Context(), before)
	if err != nil || !reflect.DeepEqual(before, restored.Record()) {
		t.Fatal("capture did not round trip", err)
	}
}

func TestNativePlanCaptureRestoreRefusesChangedAndUnsafeMaterial(t *testing.T) {
	capture, err := CaptureNativePlan(t.Context(), capturedClosureFixture())
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"version", "identity", "bytes", "mode", "path", "duplicate", "classification", "credential", "inputs", "skills"} {
		t.Run(change, func(t *testing.T) {
			record := capture.Record()
			switch change {
			case "version":
				record.Version++
			case "identity":
				record.Identity = strings.Repeat("0", 64)
			case "bytes":
				record.Sources[0].Input.Data = append(record.Sources[0].Input.Data, '\n')
			case "mode":
				record.Sources[0].Input.Mode = 0755
			case "path":
				record.Sources[0].Input.Path = "../escape"
			case "duplicate":
				record.Sources = append(record.Sources, record.Sources[0])
			case "classification":
				record.Sources[0].Classification = "secret"
			case "credential":
				record.Sources[0].Input.Data = []byte("sk-ant-" + strings.Repeat("x", 24))
			case "inputs":
				record.Selection = NativePlanSelection{Classification: "nonsecret", Inputs: map[string]any{"different": true}}
			case "skills":
				record.Selection = NativePlanSelection{Classification: "nonsecret", Skills: []NativePlanSkill{{Input: "selected", Prefix: "capture"}}}
			}
			if got, err := RestoreNativePlan(t.Context(), record); err == nil || got != nil {
				t.Fatal("changed retained material restored", change, got, err)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := RestoreNativePlan(ctx, capture.Record()); err == nil || got != nil {
		t.Fatal("canceled restore returned capture", got, err)
	}
}

func TestSharedClosureKeepsResolutionOrderErrorsAndInspectionDeterminism(t *testing.T) {
	var trace []string
	resolve := func(ref string) (ResolvedRef, error) {
		trace = append(trace, "resolve:"+ref)
		return ResolvedRef{Canonical: ref}, nil
	}
	read := func(ref ResolvedRef) (*Workflow, error) {
		trace = append(trace, "read:"+ref.Canonical)
		return &Workflow{On: WorkflowTriggers{WorkflowCall: &WorkflowCall{}}, Jobs: map[string]Job{"again": {Uses: ref.Canonical}}}, nil
	}
	_, err := loadWorkflowClosure("workflows/main.yml", resolve, read, nil, nil)
	if err == nil || err.Error() != "reusable workflow cycle at workflows/main.yml" || !reflect.DeepEqual(trace, []string{"resolve:workflows/main.yml", "read:workflows/main.yml", "resolve:workflows/main.yml"}) {
		t.Fatal("ordinary resolution or cycle error changed", trace, err)
	}
	sentinel := errors.New("resolver sentinel")
	_, err = loadWorkflowClosure("workflows/main.yml", func(string) (ResolvedRef, error) { return ResolvedRef{}, sentinel }, read, nil, nil)
	if err != sentinel {
		t.Fatal("resolver error replaced", err)
	}
	trace = nil
	read = func(ref ResolvedRef) (*Workflow, error) {
		trace = append(trace, "read:"+ref.Canonical)
		w := &Workflow{On: WorkflowTriggers{WorkflowCall: &WorkflowCall{}}}
		if ref.Canonical == "workflows/main.yml" {
			w.Jobs = map[string]Job{"first": {Uses: "workflows/child.yml"}, "second": {Uses: "workflows/child.yml"}}
		}
		return w, nil
	}
	if _, err := loadWorkflowClosure("workflows/main.yml", resolve, read, nil, nil); err != nil || !reflect.DeepEqual(trace, []string{"resolve:workflows/main.yml", "read:workflows/main.yml", "resolve:workflows/child.yml", "read:workflows/child.yml", "resolve:workflows/child.yml"}) {
		t.Fatal("cached references bypassed ordinary resolution", trace, err)
	}
	files := map[string][]byte{"workflows/main.yml": []byte("jobs: {a: {uses: workflows/missing.yml}, z: {uses: workflows/invalid.yml}}\n"), "workflows/invalid.yml": []byte("not: a workflow")}
	for i := 0; i < 32; i++ {
		if _, err := nativePlanClosure(t.Context(), files, "workflows/main.yml", newNativePlanValidation(t.Context())); err == nil || err.Error() != "missing_workflow" {
			t.Fatal("inspection denial order changed", err)
		}
	}
}
