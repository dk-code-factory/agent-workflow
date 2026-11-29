package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

func boundSelectedTextSnapshotFixture(t *testing.T, count int) (*NativePlanCapture, *planProjectionRunner, Run, Snapshot) {
	t.Helper()
	capture, runner, run, _ := compactSelectedSnapshotFixture(t, count)
	record := capture.Record()
	record.Selection.Inputs["subject"] = strings.Repeat("p", 8<<10)
	for i, source := range record.Sources {
		if source.Input.Path != "workflows/main.yml" {
			continue
		}
		text := strings.Replace(string(source.Input.Data), "selected: {type: skill, required: true}", "selected: {type: skill, required: true}, subject: {type: string, required: true}", 1)
		text = strings.ReplaceAll(text, "skill: {input: selected, resources:", "skill: {input: selected, arguments: 'x${{ inputs.subject }}', resources:")
		text = strings.ReplaceAll(text, "evidence: {invocation: required}", "children: [{name: reader, prompt: 'Read ${{ inputs.subject }}', description: Read retained notes, tools: [Read], resources: [notes/000.txt], model: inherit, max-turns: 2, max-calls: 1, background: false}], evidence: {invocation: required, children: [reader]}")
		record.Sources[i].Input.Data = []byte(text)
	}
	var err error
	capture, err = CaptureNativePlan(t.Context(), record.Sources, record.Selection)
	if err != nil {
		t.Fatal(err)
	}
	all, skills, err := capture.executionProjection(t.Context(), "workflows/main.yml", run.ID, runner.controls())
	if err != nil {
		t.Fatal(err)
	}
	run.NativePlanSHA = capture.Record().Identity
	snap, err := snapshotFor(all, RunRequest{Inputs: record.Selection.Inputs, skillInputs: SkillInputIdentities(skills), Metadata: map[string]any{"origin_run_id": run.ID}, nativePlanBinding: &NativePlanBinding{Version: 1, SHA256: run.NativePlanSHA}}, nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	return capture, runner, run, snap
}

func TestNativeBoundSelectedTextProjectionAndPersistenceRemainCompact(t *testing.T) {
	_, _, _, one := boundSelectedTextSnapshotFixture(t, 1)
	capture, runner, run, snap := boundSelectedTextSnapshotFixture(t, 12)
	small, err := json.Marshal(one)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > len(small)+11*4096 {
		t.Fatal("snapshot expanded repeated selected text", len(raw), len(small))
	}
	var restored Snapshot
	if err = decodeJSONWithNumbers(raw, &restored); err != nil {
		t.Fatal(err)
	}
	steps := restored.Definitions["workflows/main.yml"].Jobs["direct"].Steps
	first, second := steps[0].Skill, steps[1].Skill
	if first.Arguments != "x"+strings.Repeat("p", 8<<10) || len(first.Children) != 1 || first.Children[0].Prompt != "Read "+strings.Repeat("p", 8<<10) || unsafe.StringData(first.Arguments) != unsafe.StringData(second.Arguments) || unsafe.StringData(first.Children[0].Prompt) != unsafe.StringData(second.Children[0].Prompt) {
		t.Fatal("selected text not fully hydrated/shared")
	}
	if first.ID != skillPlanID(first) || !JSONValuesEqual(snap.Definitions, restored.Definitions) {
		t.Fatal("complete selected controls changed")
	}
	if err = capture.VerifySnapshot(t.Context(), "workflows/main.yml", run, restored, runner.controls()); err != nil {
		t.Fatal("actual source comparison failed", err)
	}
	before, err := admittedBoundFingerprint(snap.Definitions, nil, runtimeexec.Policy{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	after, err := admittedBoundFingerprint(restored.Definitions, nil, runtimeexec.Policy{}, nil)
	if err != nil || before != after {
		t.Fatal("compact fingerprint changed", err)
	}
	recorder := &compactAdmissionRecorder{}
	if err = (redactedStore{Journal: recorder, secrets: map[string]string{"unused": "absent credential"}}).Admit(t.Context(), &run, restored); err != nil || recorder.admissions != 1 {
		t.Fatal("compact selected admission failed", err)
	}
	if err = (redactedStore{Journal: recorder, secrets: map[string]string{"literal": first.Arguments}}).Admit(t.Context(), &run, restored); err == nil || recorder.admissions != 1 {
		t.Fatal("selected text table bypassed redaction")
	}
	full, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	var worker SkillInvocation
	if err = decodeJSONWithNumbers(full, &worker); err != nil || worker.ID != skillPlanID(&worker) || worker.Arguments != first.Arguments || worker.Children[0].Prompt != first.Children[0].Prompt {
		t.Fatal("legacy worker JSON changed", err)
	}
	again, err := json.Marshal(worker)
	if err != nil || !bytes.Equal(full, again) {
		t.Fatal("worker manifest/text serialization changed", err)
	}
	first.Children[0].Tools[0] = "changed"
	steps[0].With["workspace"] = "changed"
	if second.Children[0].Tools[0] != "Read" || steps[1].With["workspace"] == "changed" {
		t.Fatal("hydrated mutable controls shared")
	}
	if err = capture.VerifySnapshot(t.Context(), "workflows/main.yml", run, restored, runner.controls()); err == nil {
		t.Fatal("changed hydrated controls passed source comparison")
	}
}

func TestNativeBoundSelectedTextReferencesRejectCorruption(t *testing.T) {
	for _, variant := range []string{"unknown-text", "changed-text", "inline-workspace"} {
		t.Run(variant, func(t *testing.T) {
			_, _, _, snap := boundSelectedTextSnapshotFixture(t, 2)
			defs, err := compactNativeDefinitions(t.Context(), snap.Definitions)
			if err != nil {
				t.Fatal(err)
			}
			job := defs.Workflows["workflows/main.yml"].Jobs["direct"]
			ref := job.Steps[0].Skill.Arguments
			switch variant {
			case "unknown-text":
				job.Steps[0].Skill.Arguments = strings.Repeat("0", 64)
			case "changed-text":
				defs.Text[ref] = "changed"
			case "inline-workspace":
				job.Steps[0].Step.With["workspace"] = "inline"
			}
			defs.Workflows["workflows/main.yml"].Jobs["direct"] = job
			if _, err = defs.hydrate(); err == nil {
				t.Fatal("corrupt selected text reference accepted")
			}
		})
	}
}

type boundTextAdmissionRunner struct {
	planProjectionRunner
	owner *nativeBoundSkillText
	count atomic.Int32
}

func (r *boundTextAdmissionRunner) SecretValues() map[string]string { return nil }
func (r *boundTextAdmissionRunner) SkillTaskPreflight(ctx context.Context, _ *SkillInvocation, _ string) error {
	// A lock held across this callback must fail locally, rather than deadlocking
	// the fixture. Construction by a different admitted job may briefly own it.
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if r.owner.mu.TryLock() {
			r.owner.mu.Unlock()
			r.count.Add(1)
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("bound text lock unavailable during preflight: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}
func TestNativeBoundSelectedTextScopesKeepConcurrentInputsAndPreflights(t *testing.T) {
	const child = "AGENT_WORKFLOW_BOUND_TEXT_CONCURRENCY_TEST"
	if os.Getenv(child) != "1" {
		// Like the existing bounded special-file/output fixtures, isolate a possible
		// locking regression so killing and joining this child also reclaims every
		// blocked fixture goroutine. This child launches no providers or subprocesses.
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestNativeBoundSelectedTextScopesKeepConcurrentInputsAndPreflights$", "-test.timeout=12s")
		command.WaitDelay = time.Second
		for _, value := range os.Environ() {
			if !strings.HasPrefix(value, child+"=") && !strings.HasPrefix(value, "TMPDIR=") {
				command.Env = append(command.Env, value)
			}
		}
		command.Env = append(command.Env, child+"=1", "TMPDIR="+t.TempDir())
		output, err := command.CombinedOutput() // Wait joins the owned child and pipes.
		if ctx.Err() != nil {
			t.Fatalf("bound text concurrency fixture exceeded local deadline: %v\n%s", ctx.Err(), output)
		}
		if err != nil {
			t.Fatalf("bound text concurrency fixture failed: %v\n%s", err, output)
		}
		if command.ProcessState == nil || !command.ProcessState.Exited() {
			t.Fatal("bound text concurrency child was not joined")
		}
		return
	}
	_, _, _, snap := boundSelectedTextSnapshotFixture(t, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	owner := newNativeBoundSkillText(ctx)
	runner := &boundTextAdmissionRunner{owner: owner}
	e := &Executor{Agents: runner, WorkspaceDir: snap.Definitions["workflows/main.yml"].Jobs["direct"].Steps[0].Skill.Workspace, nativePlanText: owner}
	scopes := make([]*nativePlanSkillTextContext, 2)
	for i, subject := range []string{"first", "second"} {
		scope, err := owner.newContext(map[string]any{"subject": subject})
		if err != nil {
			t.Fatal(err)
		}
		scopes[i] = scope
	}
	type result struct {
		index, context int
		plan           *SkillInvocation
		err            error
	}
	results := make(chan result, 6)
	var group sync.WaitGroup
	template := snap.Definitions["workflows/main.yml"].Jobs["direct"].Steps[0]
	for i := 0; i < 6; i++ {
		group.Add(1)
		go func(i int) {
			defer group.Done()
			step := template
			step.With = cloneJSONMap(template.With)
			selection, err := parseSkillSelection(step.With["skill"])
			if err != nil {
				results <- result{index: i, err: err}
				return
			}
			ec := expressionContext{Inputs: map[string]any{"subject": "wrong"}, skillText: scopes[i%2]}
			step, err = e.admitSkillInvocation(ctx, step, nil, &template.Skill.Binding, selection, ec, nil)
			results <- result{index: i, context: i % 2, plan: step.Skill, err: err}
		}(i)
	}
	joined := make(chan struct{})
	go func() { group.Wait(); close(joined) }()
	select {
	case <-joined:
	case <-ctx.Done():
		cancel()
		select {
		case <-joined:
		case <-time.After(time.Second):
			t.Fatal("bound text admissions did not join after cancellation")
		}
		t.Fatal("bound text admissions exceeded local deadline")
	}
	close(results)
	plans := make([]*SkillInvocation, 6)
	for result := range results {
		if result.err != nil || result.plan == nil {
			t.Fatal("bound concurrent admission failed", result.err)
		}
		expected := "first"
		if result.context == 1 {
			expected = "second"
		}
		if result.plan.Arguments != "x"+expected || result.plan.Children[0].Prompt != "Read "+expected {
			t.Fatal("bound invocation borrowed another input scope", result.plan)
		}
		plans[result.index] = result.plan
	}
	if runner.count.Load() != 6 {
		t.Fatal("text reuse skipped runtime preflight", runner.count.Load())
	}
	if plans[0].Binding.Assets == plans[2].Binding.Assets || plans[0] == plans[2] || unsafe.StringData(plans[0].Arguments) != unsafe.StringData(plans[2].Arguments) {
		t.Fatal("bound headers aliased or repeated text rematerialized")
	}
	plans[0].Binding.Assets.OriginID = "changed"
	plans[0].Children[0].Tools[0] = "changed"
	if plans[2].Binding.Assets.OriginID == "changed" || plans[2].Children[0].Tools[0] != "Read" {
		t.Fatal("bound mutable occurrence controls shared")
	}
}

func TestNativeBoundCalledSelectedTextUsesActualInvocationInputs(t *testing.T) {
	step := "{uses: agent/run, with: {agent: reviewer.yaml, prompt: Work, skill: {input: selected, arguments: 'x${{ inputs.subject }}', resources: [reference.txt], evidence: {invocation: required}}}}"
	declaration := "on: {workflow_call: {inputs: {selected: {type: skill, required: true}, subject: {type: string, required: true}}}}\n"
	source := declaration + "jobs: {work: {steps: [" + step + "]}, left: {uses: workflows/child.yml, with: {selected: '${{ inputs.selected }}', subject: left}}, right: {uses: workflows/child.yml, with: {selected: '${{ inputs.selected }}', subject: right}}}"
	child := declaration + "jobs: {work: {steps: [" + step + "]}}"
	e, store, fake := skillExecutorFixture(t, source, false)
	directory, inputs := suppliedSkillFixture(t)
	inputs["subject"] = "root"
	definition, err := os.ReadFile(filepath.Join(e.WorkspaceDir, "workflows/reviewer.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	sources := []NativePlanSource{{Classification: "nonsecret", Input: AssetInput{Path: "workflows/main.yml", Mode: 0644, Data: []byte(source)}}, {Classification: "nonsecret", Input: AssetInput{Path: "workflows/child.yml", Mode: 0644, Data: []byte(child)}}, {Classification: "nonsecret", Input: AssetInput{Path: "workflows/reviewer.yaml", Mode: 0600, Data: definition}}}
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
	original := fake.respond
	fake.respond = func(req SessionRequest) (map[string]any, error) {
		if req.Skill == nil || req.Skill.Arguments != "xroot" && req.Skill.Arguments != "xleft" && req.Skill.Arguments != "xright" {
			return nil, fmt.Errorf("wrong captured invocation text")
		}
		return original(req)
	}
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
	run, err := e.Run(t.Context(), req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded {
		t.Fatal("captured called selected text failed", run, err)
	}
	fake.mu.Lock()
	requests := append([]SessionRequest(nil), fake.requests...)
	fake.mu.Unlock()
	seen := map[string]int{}
	for _, request := range requests {
		if request.Skill == nil {
			t.Fatal("selected invocation lost binding")
		}
		seen[request.Skill.Arguments]++
	}
	if len(requests) != 3 || seen["xroot"] != 1 || seen["xleft"] != 1 || seen["xright"] != 1 {
		t.Fatal("actual calls borrowed another input scope", seen)
	}
	if err = store.verifyAllNativePlans(t.Context()); err != nil {
		t.Fatal("selected root/child source binding failed", err)
	}
	for _, job := range []string{"left", "right"} {
		if _, _, err = store.Load(t.Context(), reusableChildID(run.ID, job, 0)); err != nil {
			t.Fatal("called selected snapshot did not recover", err)
		}
	}
}

func TestNativeBoundWorkspaceUsesSharedAuthoredControlLimits(t *testing.T) {
	_, _, _, snap := compactSelectedSnapshotFixture(t, 1)
	template := snap.Definitions["workflows/main.yml"].Jobs["direct"].Steps[0]
	for _, variant := range []string{"exact", "over", "large-base"} {
		t.Run(variant, func(t *testing.T) {
			base := "/declared"
			authored := strings.Repeat("w", 64<<10)
			if variant == "over" {
				authored += "w"
			}
			if variant == "large-base" {
				base += "/" + strings.Repeat("b", (64<<10)+1)
				authored = ""
			}
			owner := newNativeBoundSkillText(t.Context())
			scope, err := owner.newContext(nil)
			if err != nil {
				t.Fatal(err)
			}
			step := template
			step.With = cloneJSONMap(template.With)
			step.With["workspace"] = authored
			selection, err := parseSkillSelection(step.With["skill"])
			if err != nil {
				t.Fatal(err)
			}
			ec := expressionContext{skillText: scope}
			_, sharedErr := skillInvocationWorkspaceText(step, ec)
			e := &Executor{WorkspaceDir: base, nativePlanText: owner}
			plan, err := e.buildAdmittedSkillInvocation(step, nil, &template.Skill.Binding, selection, ec)
			if variant == "over" {
				if sharedErr == nil || err == nil || plan != nil {
					t.Fatal("bound workspace bypassed shared authored text limit", sharedErr, err)
				}
				return
			}
			if sharedErr != nil || err != nil || plan == nil || plan.Workspace != filepath.Join(base, authored) {
				t.Fatal("valid shared workspace changed", sharedErr, err)
			}
		})
	}
}
